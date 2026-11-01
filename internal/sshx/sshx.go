// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package sshx 封装 SSH / SFTP 会话管理。
// 支持密码与私钥认证、SOCKS5/HTTP/HTTPS 代理拨号（见 internal/proxy），
// 供桌面 UI（WebSocket 终端、SFTP 面板）与 AI 安全接口共用。
package sshx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"open123go/internal/proxy"
)

// ConnSpec 建立连接所需的全部参数。
type ConnSpec struct {
	Host       string     `json:"host"`
	Port       int        `json:"port"`
	User       string     `json:"user"`
	Password   string     `json:"password,omitempty"`
	PrivateKey string     `json:"private_key,omitempty"` // PEM 文本
	Proxy      proxy.Spec `json:"proxy,omitempty"`
}

// WindowSize 终端窗口尺寸。
type WindowSize struct {
	Cols int
	Rows int
}

// Session 一条已建立的 SSH+SFTP 会话。
type Session struct {
	ID         string
	Spec       ConnSpec
	HostKeyNew bool   // 本次连接时主机密钥为首次信任（未知→已追加 known_hosts）
	SftpErr    string `json:"sftp_error,omitempty"` // SFTP 子系统不可用原因；空表示可用
	// Env 由 AI 接口标注的目标环境（prod/staging/dev），供安全护栏做风险加权。
	Env string
	// ReadOnly 由 AI 接口设定的只读模式：安全护栏将禁止一切写/破坏操作（最小权限临时凭证的简化形态）。
	ReadOnly bool
	m          *Manager
	client     *ssh.Client
	sftp       *sftp.Client // 服务器不支持 SFTP 子系统时为 nil（SSH 终端仍可用）
	mu         sync.Mutex   // 保护 client/sftp 并发调用与重连
	closed     bool
	dead       bool // 底层连接已断开，下次操作将触发重连
	closeCh    chan struct{}
	closeOnce  sync.Once

	// 连接状态机：供前端轮询展示「已连接 / 重连中 / 已断开」并感知状态变化事件。
	// state 用 atomic 存 ConnState；eventSeq 每次发生状态变化（含文案）自增，
	// 前端据此判断是否需要弹 toast，避免轮询空转刷屏。
	state    int32 // atomic：ConnState 当前值
	eventSeq uint64
	eventMsg string
	eventMu  sync.Mutex
	attempt  int // 连续重连失败次数（成功清零）；达阈值才显示「已断开」。受 eventMu 保护

	probing atomic.Bool // 保活探测在飞标记，防止重叠探测导致重复 SendRequest

	// UID/GID → 名称映射缓存（首次使用时从 /etc/passwd、/etc/group 惰性加载）
	nameMu    sync.Mutex
	nameReady bool
	userNames map[uint32]string
	grpNames  map[uint32]string
}

// OwnerInfo 远端对象的所属用户与用户组。
// User/Group 为解析出的名称；无法解析（如 Windows SFTP 服务端或已删除的账号）时回退为数字字符串。
type OwnerInfo struct {
	UID   uint32 `json:"uid"`
	GID   uint32 `json:"gid"`
	User  string `json:"owner"`
	Group string `json:"group"`
}

// Manager 会话集合。
type Manager struct {
	mu             sync.Mutex
	sessions       map[string]*Session
	knownHostsPath string
	khMu           sync.Mutex // 串行化 known_hosts 读取/追加
}

// NewManager 创建管理器。khPath 为 known_hosts 文件路径（可为空，表示跳过校验）。
func NewManager(khPath string) *Manager {
	return &Manager{sessions: map[string]*Session{}, knownHostsPath: khPath}
}

// Connect 建立新的 SSH 会话（含 SFTP 子通道）。
func (m *Manager) Connect(ctx context.Context, spec ConnSpec) (*Session, error) {
	if spec.Host == "" {
		return nil, fmt.Errorf("sshx: 主机地址不能为空")
	}
	if spec.Port <= 0 {
		spec.Port = 22
	}
	if spec.User == "" {
		spec.User = "root"
	}

	// 认证方式：优先私钥，其次密码
	auths, err := buildAuth(spec)
	if err != nil {
		return nil, err
	}

	// 主机密钥校验：未知→追加放行（accept-new），已知变更→拒绝（防 MITM）
	hostKeyNew := false
	cfg := &ssh.ClientConfig{
		User: spec.User,
		Auth: auths,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			added, kerr := m.checkHostKey(hostname, remote, key)
			if added {
				hostKeyNew = true
			}
			return kerr
		},
		Timeout: 15 * time.Second,
	}
	addr := net.JoinHostPort(spec.Host, fmt.Sprint(spec.Port))

	// 通过代理（或直连）获取底层连接，再交给 ssh 握手
	conn, err := proxy.Dial(ctx, spec.Proxy, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("sshx: 建立底层连接失败: %w", err)
	}
	sconn, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("sshx: SSH 握手失败: %w", err)
	}
	client := ssh.NewClient(sconn, chans, reqs)

	// SFTP 子系统不可用时不让整个连接失败：保留 SSH 会话（终端可用），
	// SFTP 置为 nil 并记录原因，后续 SFTP 操作返回明确错误。
	sftpClient, serr := sftp.NewClient(client)
	if serr != nil {
		sftpClient = nil
	}

	id := newID()
	s := &Session{ID: id, Spec: spec, HostKeyNew: hostKeyNew, SftpErr: sftpErrMsg(serr), m: m,
		client: client, sftp: sftpClient, closeCh: make(chan struct{})}
	s.setEvent(StateConnected, "")
	go s.monitorLoop()
	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()
	return s, nil
}

// Get 按 ID 取会话。
func (m *Manager) Get(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("sshx: 会话 %s 不存在", id)
	}
	return s, nil
}

// Remove 关闭并移除会话。
func (m *Manager) Remove(id string) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if ok {
		s.Close()
	}
}

// List 返回所有会话 ID。
func (m *Manager) List() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	return ids
}

// buildAuth 构造认证方式列表。
func buildAuth(spec ConnSpec) ([]ssh.AuthMethod, error) {
	var auths []ssh.AuthMethod
	if spec.PrivateKey != "" {
		signer, err := ssh.ParsePrivateKey([]byte(spec.PrivateKey))
		if err != nil {
			return nil, fmt.Errorf("sshx: 解析私钥失败: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if spec.Password != "" {
		auths = append(auths, ssh.Password(spec.Password))
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("sshx: 必须提供密码或私钥")
	}
	return auths, nil
}

// newID 生成会话 ID。
func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Close 关闭会话。
func (s *Session) Close() {
	s.closeOnce.Do(func() { close(s.closeCh) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	// 先断开底层 SSH 连接：这会强制所有 SSH 通道的读取立即返回 EOF，
	// 从而解除 sftp 客户端 recv 协程的阻塞，避免 sftp.Client.Close() 内部
	// wg.Wait 死锁（其 defer 先 Wait 再 Close 的已知缺陷）。
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.sftp != nil {
		_ = s.sftp.Close()
	}
}

// Reconnect 主动重连（外部可调用，如终端 ws 重建前）。
func (s *Session) Reconnect() error {
	return s.reconnect()
}

// Dead 报告底层连接是否已断开（下次 SFTP 操作将触发重连）。
func (s *Session) Dead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dead
}

// ConnState 连接状态（供前端展示）。
type ConnState int32

const (
	StateConnected    ConnState = iota // 已连接（含重连成功后）
	StateReconnecting                  // 链路已失效，正在尝试重连
	StateDisconnected                  // 重连失败，彻底断开
)

// State 返回当前连接状态（无锁读取）。
func (s *Session) State() ConnState { return ConnState(atomic.LoadInt32(&s.state)) }

// StateString 返回状态的可读字符串（connected / reconnecting / disconnected）。
func (s *Session) StateString() string {
	switch s.State() {
	case StateReconnecting:
		return "reconnecting"
	case StateDisconnected:
		return "disconnected"
	default:
		return "connected"
	}
}

// 断链自愈参数。
const (
	reconnectProbeInterval = 5 * time.Second // 保活探测周期
	reconnectProbeTimeout  = 8 * time.Second // 单次保活请求超时（防止半开连接永久阻塞）
	reconnectMaxAttempts   = 5               // 连续失败达到此数才显示「已断开」；之后仍持续重试（窗口未关）
)

// setEvent 原子切换连接状态；event 非空时自增事件序号并记录文案（供前端 toast）。
func (s *Session) setEvent(state ConnState, event string) {
	atomic.StoreInt32(&s.state, int32(state))
	if event != "" {
		s.eventMu.Lock()
		s.eventSeq++
		s.eventMsg = event
		s.eventMu.Unlock()
	}
}

// StateInfo 返回前端轮询所需的聚合状态信息。
func (s *Session) StateInfo() map[string]any {
	s.eventMu.Lock()
	seq, ev, att := s.eventSeq, s.eventMsg, s.attempt
	s.eventMu.Unlock()
	return map[string]any{
		"state":        s.StateString(),
		"seq":          seq,
		"event":        ev,
		"attempt":      att,
		"max_attempts": reconnectMaxAttempts,
		"host":         s.Spec.Host,
		"user":         s.Spec.User,
	}
}

// isTransportErr 判断错误是否为底层传输中断（应触发重连）。
func isTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	msg := err.Error()
	for _, k := range []string{"EOF", "connection", "broken pipe", "reset by peer", "use of closed", "i/o timeout"} {
		if strings.Contains(strings.ToLower(msg), k) {
			return true
		}
	}
	return false
}

// withSFTP 在锁保护下执行 SFTP 操作，遇传输错误时自动重连一次后重试。
func (s *Session) withSFTP(fn func(c *sftp.Client) error) error {
	s.mu.Lock()
	if s.dead || s.client == nil {
		s.mu.Unlock()
		if err := s.reconnect(); err != nil {
			return err
		}
		s.mu.Lock()
	}
	if s.sftp == nil {
		// 服务器不支持 SFTP 子系统（SSH 终端仍可用），返回明确错误而非 panic。
		msg := s.SftpErr
		s.mu.Unlock()
		if msg == "" {
			msg = "服务器未启用 SFTP 子系统"
		}
		return fmt.Errorf("sshx: SFTP 不可用: %s", msg)
	}
	err := fn(s.sftp)
	if isTransportErr(err) {
		s.dead = true
		s.mu.Unlock()
		if rerr := s.reconnect(); rerr != nil {
			return err // 重连失败，返回原始错误
		}
		s.setEvent(StateConnected, "") // 操作触发重连成功后静默回到已连接
		s.mu.Lock()
		if s.sftp != nil {
			err = fn(s.sftp) // 重连成功后重试一次
		} else {
			msg := s.SftpErr
			if msg == "" {
				msg = "服务器未启用 SFTP 子系统"
			}
			err = fmt.Errorf("sshx: SFTP 不可用: %s", msg)
		}
	}
	s.mu.Unlock()
	return err
}

// reconnect 在锁内重建底层 SSH+SFTP 连接（重连时重新校验主机密钥，变更则失败）。
// 本函数只负责「重建连接」本身，不维护状态机：状态切换（reconnecting/disconnected/connected）
// 由调用方 handleDeadLink / withSFTP 等负责，避免与探测逻辑重复广播。
// 若当前仍可用且未标记断开（并发重连或探测偶发失败时），直接返回并保持 connected，
// 避免把偶发失败误判为断线。
func (s *Session) reconnect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("sshx: 会话已关闭")
	}
	// 仍可用且未标记断开：无需重连（并发重连或 keepalive 偶发失败时快速返回）
	if !s.dead && s.client != nil {
		s.setEvent(StateConnected, "")
		return nil
	}
	// 先断底层连接，解除 sftp recv 协程阻塞（避免 sftp.Close 死锁）
	if s.client != nil {
		_ = s.client.Close()
	}
	if s.sftp != nil {
		_ = s.sftp.Close()
	}
	s.client, s.sftp = nil, nil
	client, sc, err := s.dialAndAuth(context.Background())
	if err != nil {
		s.dead = true
		return err
	}
	s.client, s.sftp, s.dead = client, sc, false
	return nil
}

// dialAndAuth 依据 Spec 重建连接（供 Connect 与 reconnect 复用）。
func (s *Session) dialAndAuth(ctx context.Context) (*ssh.Client, *sftp.Client, error) {
	spec := s.Spec
	auths, err := buildAuth(spec)
	if err != nil {
		return nil, nil, err
	}
	hostKeyNew := false
	cfg := &ssh.ClientConfig{
		User: spec.User,
		Auth: auths,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			added, kerr := s.m.checkHostKey(hostname, remote, key)
			if added {
				hostKeyNew = true
			}
			return kerr
		},
		Timeout: 15 * time.Second,
	}
	addr := net.JoinHostPort(spec.Host, fmt.Sprint(spec.Port))
	conn, err := proxy.Dial(ctx, spec.Proxy, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("sshx: 重连建立底层连接失败: %w", err)
	}
	// 启用 TCP 保活：对端消失（无 FIN/RST 的半开连接）时让操作系统尽快拆链，
	// 使后续 SSH 读写快速报错，配合上层探测及时感知断链。
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(10 * time.Second)
	}
	sconn, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("sshx: 重连 SSH 握手失败: %w", err)
	}
	client := ssh.NewClient(sconn, chans, reqs)
	sc, serr := sftp.NewClient(client)
	if serr != nil {
		// SFTP 子系统不可用：保留 SSH 连接（终端可用），SFTP 置为 nil 并记录原因。
		s.SftpErr = serr.Error()
		s.HostKeyNew = hostKeyNew
		return client, nil, nil
	}
	s.SftpErr = ""
	s.HostKeyNew = hostKeyNew
	return client, sc, nil
}

// sftpErrMsg 把 SFTP 初始化错误转为存储消息（nil → 空串表示可用）。
func sftpErrMsg(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// monitorLoop 后台断链自愈：周期性发送 OpenSSH keepalive 探测链路，
// 失败即标记断开并触发重连，按「连续失败次数」切换状态机：
//
//	connected → reconnecting（前 reconnectMaxAttempts 次）
//	          → disconnected（达到阈值，仅用于界面提示）
//
// 无论是否达到阈值，只要会话未关闭（窗口未关），都会持续重试重连，
// 直到链路恢复（→ connected）或用户主动关闭会话（→ closeCh 退出）。
// 这样远端掉线后前端能看到「重连中 / 已重连」状态，而不是一直无反应或永久卡死。
func (s *Session) monitorLoop() {
	t := time.NewTicker(reconnectProbeInterval)
	defer t.Stop()
	for {
		select {
		case <-s.closeCh:
			return
		case <-t.C:
		}
		if s.closed {
			return
		}
		if !s.probe() {
			s.handleDeadLink()
		}
	}
}

// probe 发送一次 keepalive 探测，返回 true 表示链路存活。
// 半开连接（对端消失但无 FIN/RST）下 SendRequest 可能永久阻塞，
// 故用独立 goroutine + 超时兜底；超时或返回传输错误均判为链路已死。
// 服务端不支持该探测但正常回复时（ok=false、err=nil）视为存活，避免误判断线。
// 已有探测在飞时直接返回 true，防止重叠。
func (s *Session) probe() bool {
	if !s.probing.CompareAndSwap(false, true) {
		return true
	}
	defer s.probing.Store(false)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return true
	}
	if s.client == nil {
		s.mu.Unlock()
		return false // 无可用连接，交给 handleDeadLink 重连
	}
	cli := s.client
	s.mu.Unlock()

	type probeRes struct {
		ok  bool
		err error
	}
	ch := make(chan probeRes, 1)
	go func() {
		ok, _, err := cli.SendRequest("keepalive@openssh.com", true, nil)
		ch <- probeRes{ok, err}
	}()
	select {
	case r := <-ch:
		// err==nil（含 ok==false 的服务端不支持情形）视为存活；仅传输错误判死
		return r.err == nil
	case <-time.After(reconnectProbeTimeout):
		return false // 探测超时：链路疑似死亡
	}
}

// handleDeadLink 在探测失败（或外部操作发现传输错误）后执行一次重连，
// 并依据连续失败次数维护状态机与前端提示。
func (s *Session) handleDeadLink() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.dead = true
	s.eventMu.Lock()
	s.attempt++
	att := s.attempt
	s.eventMu.Unlock()
	s.mu.Unlock()

	// 在锁外实际重连，避免与在途 SFTP/Exec 操作死锁（reconnect 内部会再次取锁）
	rerr := s.reconnect()

	s.eventMu.Lock()
	if rerr == nil {
		s.attempt = 0
		s.eventMu.Unlock()
		s.setEvent(StateConnected, "已重连")
		return
	}
	if att >= reconnectMaxAttempts {
		s.eventMu.Unlock()
		s.setEvent(StateDisconnected, fmt.Sprintf("连接已断开（已重试 %d 次）：%s", att, rerr.Error()))
		return
	}
	s.eventMu.Unlock()
	s.setEvent(StateReconnecting, fmt.Sprintf("连接心跳丢失，正在重连（第 %d/%d 次）…", att, reconnectMaxAttempts))
}

// Exec 执行一次性命令，返回 stdout/stderr 与退出码。
func (s *Session) Exec(cmd string) (string, string, int, error) {
	// 已标记断开则先尝试重连，再开新会话（避免用已失效的 client 直接失败）
	if s.Dead() {
		if err := s.reconnect(); err != nil {
			return "", "", -1, err
		}
	}
	sess, err := s.client.NewSession()
	if err != nil {
		return "", "", -1, fmt.Errorf("sshx: 创建执行会话失败: %w", err)
	}
	defer sess.Close()
	var outBuf, errBuf syncBuffer
	sess.Stdout = &outBuf
	sess.Stderr = &errBuf
	code := 0
	if err := sess.Run(cmd); err != nil {
		if ee, ok := err.(*ssh.ExitError); ok {
			code = ee.ExitStatus()
		} else {
			return outBuf.String(), errBuf.String(), -1, err
		}
	}
	return outBuf.String(), errBuf.String(), code, nil
}

// Shell 启动交互式终端，桥接 stdin/stdout，并处理窗口尺寸变化。
// winCh 为 nil 时使用初始尺寸 120x32。
func (s *Session) Shell(winCh <-chan WindowSize, stdin io.Reader, stdout io.Writer) error {
	// 已标记断开则先尝试重连，再开终端会话（避免用已失效的 client 直接失败）
	if s.Dead() {
		if err := s.reconnect(); err != nil {
			return err
		}
	}
	sess, err := s.client.NewSession()
	if err != nil {
		return fmt.Errorf("sshx: 创建终端会话失败: %w", err)
	}
	sess.Stdout = stdout
	sess.Stderr = stdout // 交互终端合并 stderr
	sess.Stdin = stdin

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 144000,
	}
	cols, rows := 120, 32
	if winCh != nil {
		select {
		case ws := <-winCh:
			if ws.Cols > 0 {
				cols = ws.Cols
			}
			if ws.Rows > 0 {
				rows = ws.Rows
			}
		default:
		}
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		sess.Close()
		return fmt.Errorf("sshx: 申请 PTY 失败: %w", err)
	}
	if err := sess.Shell(); err != nil {
		sess.Close()
		return fmt.Errorf("sshx: 启动 Shell 失败: %w", err)
	}

	// 窗口尺寸变化监听
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case ws, ok := <-winCh:
				if !ok {
					return
				}
				_ = sess.WindowChange(ws.Rows, ws.Cols)
			case <-done:
				return
			}
		}
	}()

	err = sess.Wait()
	// 会话正常结束时 Wait 返回 ExitError 也属于正常关闭
	if ee, ok := err.(*ssh.ExitError); ok {
		_ = ee
		err = nil
	}
	if err == io.EOF {
		err = nil
	}
	return err
}

// ---- SFTP 操作（经 withSFTP，自动重连） ----

// List 读取目录条目。
func (s *Session) List(path string) ([]os.FileInfo, error) {
	if path == "" {
		path = "."
	}
	var infos []os.FileInfo
	err := s.withSFTP(func(c *sftp.Client) error {
		var e error
		infos, e = c.ReadDir(path)
		return e
	})
	return infos, err
}

// Open 打开远程文件供下载。
func (s *Session) Open(path string) (*sftp.File, error) {
	var f *sftp.File
	err := s.withSFTP(func(c *sftp.Client) error {
		var e error
		f, e = c.Open(path)
		return e
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Create 创建/覆盖远程文件供写入。
func (s *Session) Create(path string) (*sftp.File, error) {
	var f *sftp.File
	err := s.withSFTP(func(c *sftp.Client) error {
		var e error
		f, e = c.Create(path)
		return e
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// OpenFile 以指定标志打开远程文件（如 os.O_WRONLY|os.O_CREATE 用于断点续传的追加写入）。
// 与 Create 的区别：不截断文件，配合 File.Seek 可从断点偏移继续写入。
func (s *Session) OpenFile(path string, flags int) (*sftp.File, error) {
	var f *sftp.File
	err := s.withSFTP(func(c *sftp.Client) error {
		var e error
		f, e = c.OpenFile(path, flags)
		return e
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Mkdir 创建远程目录。
func (s *Session) Mkdir(path string) error {
	return s.withSFTP(func(c *sftp.Client) error { return c.MkdirAll(path) })
}

// Remove 删除远程文件。
func (s *Session) Remove(path string) error {
	return s.withSFTP(func(c *sftp.Client) error { return c.Remove(path) })
}

// RemoveDir 删除远程目录（递归）。
func (s *Session) RemoveDir(path string) error {
	return s.withSFTP(func(c *sftp.Client) error { return c.RemoveAll(path) })
}

// Stat 查询远程文件信息。
func (s *Session) Stat(path string) (os.FileInfo, error) {
	var fi os.FileInfo
	err := s.withSFTP(func(c *sftp.Client) error {
		var e error
		fi, e = c.Stat(path)
		return e
	})
	if err != nil {
		return nil, err
	}
	return fi, nil
}

// Rename 重命名/移动远程文件或目录。
func (s *Session) Rename(oldPath, newPath string) error {
	return s.withSFTP(func(c *sftp.Client) error { return c.Rename(oldPath, newPath) })
}

// Chmod 修改远程文件或目录权限（低 9 位权限位）。
func (s *Session) Chmod(path string, mode os.FileMode) error {
	return s.withSFTP(func(c *sftp.Client) error { return c.Chmod(path, mode) })
}

// Owner 解析远端文件信息中的 UID/GID 并映射为用户名 / 组名。
// 非 Unix SFTP 服务端（或缺失 UID/GID 属性）时返回零值，由调用方决定是否展示。
func (s *Session) Owner(fi os.FileInfo) OwnerInfo {
	uid, gid, ok := statUIDGID(fi)
	if !ok {
		return OwnerInfo{}
	}
	oi := OwnerInfo{UID: uid, GID: gid}
	oi.User, oi.Group = s.ownerNames(uid, gid)
	return oi
}

// RemoteMode 从远端 os.FileInfo 提取 POSIX 权限位（含 setuid/setgid/sticky），
// 供「拷贝时保留权限」使用（pkg/sftp 通过 Sys() 暴露 *sftp.FileStat 的原始 Mode）。
//
// ok=false 的两种情形：服务端未上报权限属性（非 Unix 服务端，原始 Mode 为 0），
// 或 FileInfo 不来自 SFTP。调用方应退回目标端默认权限而不是套用空权限。
func RemoteMode(fi os.FileInfo) (os.FileMode, bool) {
	if fi == nil {
		return 0, false
	}
	st, isStat := fi.Sys().(*sftp.FileStat)
	if !isStat || st == nil {
		// 非 SFTP 来源：退回 FileInfo 自带权限位（低位为 0 时视为未知）
		if m := fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky); m != 0 {
			return m, true
		}
		return 0, false
	}
	raw := st.Mode
	if raw == 0 {
		return 0, false // 服务端未上报权限（Unix 权限位全 0 的极端情形一并按未知处理）
	}
	// 原始 Mode 是 Unix 位布局（S_ISUID=0o4000），需转成 os.FileMode 的对应位，
	// 否则 setuid/setgid/sticky 会在后续 Chmod 往返中丢失。
	m := os.FileMode(raw & 0o777)
	if raw&0o4000 != 0 {
		m |= os.ModeSetuid
	}
	if raw&0o2000 != 0 {
		m |= os.ModeSetgid
	}
	if raw&0o1000 != 0 {
		m |= os.ModeSticky
	}
	return m, true
}

// statUIDGID 从 os.FileInfo 提取 SFTP 原始 UID/GID（pkg/sftp 通过 Sys() 暴露 *sftp.FileStat）。
func statUIDGID(fi os.FileInfo) (uid, gid uint32, ok bool) {
	if fi == nil {
		return 0, 0, false
	}
	if st, isStat := fi.Sys().(*sftp.FileStat); isStat && st != nil {
		return st.UID, st.GID, true
	}
	return 0, 0, false
}

// ownerNames 返回 uid/gid 对应的用户名与组名；解析不到时回退为数字字符串。
// 名称映射表惰性加载并缓存于会话（每会话最多读取一次 /etc/passwd 与 /etc/group）。
func (s *Session) ownerNames(uid, gid uint32) (string, string) {
	s.nameMu.Lock()
	if !s.nameReady {
		s.nameReady = true
		s.userNames = s.loadIDNameMap("/etc/passwd")
		s.grpNames = s.loadIDNameMap("/etc/group")
	}
	users, groups := s.userNames, s.grpNames
	s.nameMu.Unlock()
	u, ok := users[uid]
	if !ok || u == "" {
		u = strconv.FormatUint(uint64(uid), 10)
	}
	g, ok := groups[gid]
	if !ok || g == "" {
		g = strconv.FormatUint(uint64(gid), 10)
	}
	return u, g
}

// loadIDNameMap 读取远端账号文件并把「第 3 列为数字 ID」的行解析为 id→名称映射。
// /etc/passwd 与 /etc/group 的格式在此点一致（name:passwd:id:...），故可共用。
// 读取失败（如 Windows 服务端、权限不足）返回空 map，调用方回退数字字符串。
func (s *Session) loadIDNameMap(file string) map[uint32]string {
	out := map[uint32]string{}
	var data []byte
	err := s.withSFTP(func(c *sftp.Client) error {
		f, e := c.Open(file)
		if e != nil {
			return e
		}
		defer f.Close()
		b, e := io.ReadAll(io.LimitReader(f, 4<<20)) // 上限 4MB，避免异常文件拖垮内存
		if e != nil {
			return e
		}
		data = b
		return nil
	})
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 || parts[0] == "" {
			continue
		}
		id, e := strconv.ParseUint(parts[2], 10, 32)
		if e != nil {
			continue
		}
		if _, dup := out[uint32(id)]; !dup { // 同名 ID 只取首个
			out[uint32(id)] = parts[0]
		}
	}
	return out
}

// syncBuffer 简单并发安全的字节缓冲。
type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
