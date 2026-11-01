// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package relay 实现 RustDesk hbbr 风格的中继服务器：按 token 把两端配对并双向转发字节。
//
// 设计要点：
//   - 中继只看字节、不解密：两端用 crypto.Session 把 Envelope 密文整体 Seal 后发出，
//     hbbr 完全无法看到明文。
//   - 握手：客户端连上后先发一行文本 “RDRT <token> [<auth>]\n”，中继据此配对；
//     服务端配置了 AuthSecret 时第二个字段为必填。被拒绝时服务端回一行
//     “RDRT-ERR <原因>\n” 再关闭，便于客户端与服务端日志定位。
//   - 同一 token 的前两个连接互为对端；长时间无配对自动清理。
package relay

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"open123go/internal/rdcli/transport"
)

// ErrRelayRejected 中继明确拒绝连接（令牌无效 / 鉴权失败 / 握手应答异常）。
// 属于硬失败，重连重试无意义，调用方应直接放弃而不是反复重拨。
var ErrRelayRejected = errors.New("relay rejected connection")

const (
	// handshakePrefix 老握手：`RDRT <token> [<auth>]\n`，服务端不回任何应答。
	handshakePrefix = "RDRT "
	// handshakePrefixAck 新握手：`RDRT2 <token> [<auth>]\n`，服务端**必定**回一行
	// 应答（`RDRT-OK` 或 `RDRT-ERR <原因>`），客户端据此把“口令不对”与“网络断了”
	// 分开——两者排查方向完全不同。
	//
	// 之所以另起一个前缀而不是给老握手加应答：老客户端不会去读应答，那行文本会被它
	// 当成第一个密文帧，直接解析失败。用新前缀做版本协商，老客户端行为完全不变。
	handshakePrefixAck = "RDRT2 "
	// okLine 接受应答。
	okLine = "RDRT-OK"
	// errPrefix 是拒绝应答的前缀，也是服务端回写诊断文本的前缀。
	errPrefix = "RDRT-ERR "
	// maxHandshake 握手行长度上限，防止对端死写不换行把内存撑爆。
	maxHandshake = 512
	// handshakeTimeout 等待服务端握手应答的时间上限。
	//
	// 新服务端会立刻回一行（约 1 个 RTT），只有对端是旧版本（不认 RDRT2、
	// 直接断开）时才会耗满这个时间，属过渡期的一次性成本。
	handshakeTimeout = 2 * time.Second
)

// readHandshakeLine 逐字节读取一行握手（返回内容不含 '\n'）。
//
// 刻意**不用 bufio.Reader**：它会预读一大块，把对端紧随握手之后的第一个密文帧
// 吞进缓冲区；而握手完成后这条连接会直接交给 pump 从裸连接拷贝，那些字节就永久
// 丢失了——表现为“配对成功了，但首帧丢失 / 解密失败”，且极难定位。
// 握手行只有几十字节，逐字节读的代价可忽略。
func readHandshakeLine(c io.Reader) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for b.Len() < maxHandshake {
		n, err := c.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
	return "", errors.New("握手行超长")
}

// writeAck 回写一行握手应答（或拒绝原因）。
func writeAck(c net.Conn, line string) error {
	_ = c.SetWriteDeadline(time.Now().Add(time.Second))
	// 必须清掉写超时：接受路径写完之后这条连接还要长期收发帧，
	// 留着 1 秒的写期限会让后续所有写全部失败。
	defer func() { _ = c.SetWriteDeadline(time.Time{}) }()
	_, err := io.WriteString(c, line+"\n")
	return err
}

// reject 回写一行诊断原因后关闭连接，并记服务端日志。
//
// 以前这里是静默 Close：客户端只看到一个光秃秃的连接断开，完全不知道是口令不对，
// 只能去查网络和防火墙。现在服务端侧有日志可查、客户端侧能拿到可读的原因。
//
// wantAck=false 时不写回原因：那是老客户端或根本不是本协议的连接，
// 回写反而会被它当成数据。此时只记日志。
func reject(c net.Conn, reason string, wantAck bool) {
	if wantAck {
		_ = writeAck(c, errPrefix+reason)
	}
	remote := "?"
	if a := c.RemoteAddr(); a != nil {
		remote = a.String()
	}
	log.Printf("[relay] 拒绝连接 %s: %s", remote, reason)
	_ = c.Close()
}

// splitFields 按空白切割（最多 2 段，保留第二段内的内容）。
func splitFields(s string) []string {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return []string{s[:i], s[i+1:]}
		}
	}
	return []string{s}
}

// pending 等待对端到达的第一个连接。finish 通过 Once 保证 done 只关闭一次
// （配对到达、超时、函数返回三处都可能触发）。
type pending struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (p *pending) finish() { p.once.Do(func() { close(p.done) }) }

// Server hbbr 风格中继。
type Server struct {
	ln         transport.Listener // 主监听（New/NewAuth/NewWithListener 设置）
	listeners  []transport.Listener
	mu         sync.Mutex
	waiting    map[string]*pending // token -> 已到达、等待对端的第一个连接
	AuthSecret string              // 非空时要求握手携带匹配口令，否则拒绝

	// AuthFunc 非 nil 时**接管全部鉴权**（含是否要求鉴权、以及口令回退）。
	//
	// 为什么放在这里而不是把凭据表塞进本包：中继只该关心"这一行握手该不该放行"，
	// 凭据/口令的具体形态属于信令服务的领域。装配方（cmd/123go-relay）注入一个
	// 同时接受「设备凭据」与「老共享口令」的校验函数即可。
	//
	// 参数为握手行里的第二个字段（没带则为空串）。返回 nil 放行。
	AuthFunc func(credential string) error
}

// New 在 addr 上启动 TCP 中继（addr 形如 ":0" 让系统分配端口）。
func New(addr string) (*Server, error) {
	return NewAuth(addr, "")
}

// NewAuth 同 New，但启用共享口令认证（AuthSecret 非空时强制校验）。
func NewAuth(addr, authSecret string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{ln: transport.NewTCPListener(ln), waiting: map[string]*pending{}, AuthSecret: authSecret}, nil
}

// NewWithListener 用任意 transport.Listener（TCP/QUIC/KCP）启动中继，便于 P2P 直连场景。
func NewWithListener(ln transport.Listener, authSecret string) *Server {
	return &Server{ln: ln, waiting: map[string]*pending{}, AuthSecret: authSecret}
}

// AddListener 追加一个传输监听器（TCP/QUIC/KCP 皆可）。所有监听器共享同一配对命名空间，
// 故 host 与 viewer 必须走同一传输才能配对（跨传输配对暂不支持）。
func (s *Server) AddListener(ln transport.Listener) {
	s.listeners = append(s.listeners, ln)
}

// Addrs 返回所有监听地址（主 + 追加）。
func (s *Server) Addrs() []string {
	out := []string{s.ln.Addr().String()}
	for _, l := range s.listeners {
		out = append(out, l.Addr().String())
	}
	return out
}

// Addr 返回实际监听地址（New 用 :0 时用于取系统分配端口）。
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Serve 阻塞接受连接（所有监听器并行）；ctx 取消时关闭全部。
func (s *Server) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = s.ln.Close()
		for _, l := range s.listeners {
			_ = l.Close()
		}
	}()
	all := append([]transport.Listener{s.ln}, s.listeners...)
	var wg sync.WaitGroup
	for _, l := range all {
		wg.Add(1)
		go func(ln transport.Listener) {
			defer wg.Done()
			for {
				c, err := ln.Accept(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					// 单监听器出错即退出该循环（其余监听器不受影响）
					return
				}
				go s.handle(c)
			}
		}(l)
	}
	wg.Wait()
	return nil
}

// authorize 决定这一条握手该不该放行。
//
// AuthFunc 非 nil 时完全由它决定（包括"服务端到底要不要求鉴权"这件事）。
// 否则退回老行为：未设口令即放行，设了口令则常数时间比对第二个字段。
//
// 比较一律用常数时间：逐字节提前返回会把口令/凭据的前缀长度泄漏成时序信号。
func (s *Server) authorize(cred string) error {
	if s.AuthFunc != nil {
		if err := s.AuthFunc(cred); err != nil {
			return fmt.Errorf("鉴权失败：%w", err)
		}
		return nil
	}
	if s.AuthSecret == "" {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(cred), []byte(s.AuthSecret)) != 1 {
		// 措辞保持与历史一致：排错文档与 UI 提示都按这一点名配置项。
		return errors.New("共享口令不匹配（服务端 -auth 与客户端 rdcli.auth 必须一致）")
	}
	return nil
}

func (s *Server) handle(c transport.Link) {
	line, err := readHandshakeLine(c)
	if err != nil {
		_ = c.Close()
		return
	}
	var rest string
	var wantAck bool
	switch {
	case strings.HasPrefix(line, handshakePrefixAck):
		rest, wantAck = line[len(handshakePrefixAck):], true
	case strings.HasPrefix(line, handshakePrefix):
		rest = line[len(handshakePrefix):]
	default:
		// 前缀不对说明对端不是 123go 客户端（多半是把 relay_addr 指到了别的服务，
		// 或者把中继端口和信令/HTTP 端口搞混了）。不回写，避免污染未知对端的数据。
		reject(c, "握手前缀非法（请确认 relay_addr 指向 123go-relay 的中继端口而非信令/HTTP 端口）", false)
		return
	}
	fields := splitFields(rest)
	token := fields[0]
	if token == "" {
		reject(c, "会话码为空", wantAck)
		return
	}
	// 认证：AuthFunc 优先（可同时接受设备凭据与共享口令）；
	// 否则退回单纯的口令比对。
	var cred string
	if len(fields) >= 2 {
		cred = fields[1]
	}
	if err := s.authorize(cred); err != nil {
		reject(c, err.Error(), wantAck)
		return
	}
	if wantAck {
		if err := writeAck(c, okLine); err != nil {
			_ = c.Close()
			return
		}
	}

	s.mu.Lock()
	if first, ok := s.waiting[token]; ok {
		delete(s.waiting, token)
		s.mu.Unlock()
		// 注意：第一个连接（first.conn）在自己的 handle 流程里、配对前已经走过
		// 上方的 `if wantAck { writeAck(c, okLine) }` 拿到了它的握手应答（RDRT-OK），
		// 这里**不能再补发一次**——否则 first.conn 的隧道首部会被多塞进一行
		// "RDRT-OK\n"，排在配对对端（发送端）真正的数据之前，污染文件传输等子协议
		// 的解析（表现为接收端读到的首字节是 "RDRT" 而非协议首帧）。
		first.finish() // 唤醒第一个连接的等待（其 handle 随后退出，连接交给 pump 持有）
		go pump(first.conn, c)
		return
	}
	pend := &pending{conn: c, done: make(chan struct{})}
	s.waiting[token] = pend
	s.mu.Unlock()

	// 仅配对失败时（超时）关闭连接；配对成功后连接交给 pump 持有，handle 不得关闭。
	timer := time.AfterFunc(30*time.Second, func() {
		s.mu.Lock()
		if s.waiting[token] == pend {
			delete(s.waiting, token)
			s.mu.Unlock()
			_ = c.Close()
		} else {
			s.mu.Unlock()
		}
		pend.finish()
	})
	defer timer.Stop()
	defer pend.finish()

	<-pend.done // 等待配对（第二个连接到达 finish）或超时
}

// pump 双向拷贝，任一方结束即关闭双方。
//
// 关键修正（半关闭死锁）：当某一方向 io.Copy 因对端关闭而返回时，必须**半关闭另一端的
// 读侧**，否则另一端会永久阻塞在“读”上导致整个 pump 卡死——它既不写也不读，自然收不到
// 任何 EOF/RST，于是这条连接和对端的接收端（如文件接收端 HostFile）都被拖死。
//
// 典型死锁场景：文件通道里操作员断开后，泵里“读受助机→写操作员”的 io.Copy 阻塞在“读受助机”
// （受助机此刻正等着下一批帧，没有数据可写），永远不尝试写，也就永远收不到对端 RST，
// pump 不结束 → 受助机接收端连接不被关闭 → 不再重拨中继 → 操作员下一次上传配对不上 →
// 前端“一直正在上传、对方收不到”。CloseRead 触发对端读端 EOF，打破该死锁。
func pump(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b) // b → a
		closeRead(a)         // b 已结束：让“读 a 写 b”那一侧立即 EOF 返回
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a) // a → b
		closeRead(b)
	}()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// closeRead 半关闭连接的读取侧（仅 TCP 等支持的连接；不支持时整体关闭兜底）。
func closeRead(c net.Conn) {
	if cr, ok := c.(interface{ CloseRead() error }); ok {
		_ = cr.CloseRead()
		return
	}
	_ = c.Close()
}

// Dial 作为客户端连到 TCP 中继并完成握手，返回可用连接。auth 为空时不携带口令。
func Dial(ctx context.Context, relayAddr, token, auth string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", relayAddr)
	if err != nil {
		return nil, err
	}
	if err := Connect(c, token, auth); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// Connect 在任意已建立的 Link（TCP/QUIC/KCP）上完成中继握手。供非 TCP 传输复用。
//
// 走带应答的 RDRT2：服务端必定回一行 RDRT-OK 或 RDRT-ERR <原因>，于是“口令不对”
// 会得到一个明确的错误，而不是一个光秃秃的连接断开——后者会让用户去排查网络和
// 防火墙，而真正的问题在配置里。
func Connect(c net.Conn, token, auth string) error {
	line := handshakePrefixAck + token
	if auth != "" {
		line += " " + auth
	}
	line += "\n"
	if _, err := c.Write([]byte(line)); err != nil {
		return err
	}
	return readAck(c, handshakeTimeout)
}

// readAck 读取服务端对 RDRT2 握手的一行应答。
func readAck(c net.Conn, timeout time.Duration) error {
	// 注意：这里用逐字节的 readHandshakeLine（不预读）。若用 bufio 会把对端紧随
	// 握手之后的第一个密文帧吞进缓冲区，而调用方随后是直接从 c 读帧的，那些字节
	// 就永久丢失了，表现为“配对成功但首帧解密失败”。
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	// 必须清掉读超时，否则握手成功之后所有读都会立刻超时。
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()

	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		l, err := readHandshakeLine(c)
		ch <- res{l, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return fmt.Errorf("未收到中继握手应答（对端可能是旧版本 123go-relay，请与服务端同步升级）: %w", r.err)
		}
		return classifyAck(r.line)
	case <-time.After(timeout + time.Second):
		// 兜底：万一某个传输层无视读超时，调用方随后会关闭连接解开上面阻塞的读，
		// 不会泄漏 goroutine。
		return errors.New("等待中继握手应答超时")
	}
}

// classifyAck 解析握手应答行。
func classifyAck(line string) error {
	switch {
	case line == okLine:
		return nil
	case strings.HasPrefix(line, errPrefix):
		return fmt.Errorf("%w: %s", ErrRelayRejected, strings.TrimSpace(strings.TrimPrefix(line, errPrefix)))
	default:
		return fmt.Errorf("%w: 中继握手应答异常: %q", ErrRelayRejected, line)
	}
}
