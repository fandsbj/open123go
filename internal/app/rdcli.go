// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"open123go/internal/netx"
	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/identity"
	"open123go/internal/rdcli/inject"
	"open123go/internal/rdcli/p2p"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/session"
	"open123go/internal/rdcli/signal"

	"github.com/gorilla/websocket"
)

// ---- 屏幕协助（rdcli）：受助机采集屏幕，操作员看画面并操作 ----

// 屏幕帧下发格式（本机 app → 浏览器，单条二进制 WebSocket 消息）：
//
//	[0]     magic  0x31 ('1')
//	[1]     format codec.Format：1=JPEG 2=raw-deflate 3=H.264 4=H.265 5=VP9
//	[2:4]   flags  [2]=帧类型 0=关键帧 1=增量（视频解码器据此构造 EncodedVideoChunk）
//	[4:8]   seq    u32 递增帧序号
//	[8:10]  x      u16 脏矩形左上 X（整屏坐标）
//	[10:12] y      u16
//	[12:14] w      u16 脏矩形宽
//	[14:16] h      u16
//	[16:18] fullW  u16 整屏宽（画布尺寸）
//	[18:20] fullH  u16
//	[20:24] dataLen u32
//	[24:]   payload 编码后的像素数据（解码后按 w×h 拉伸绘制到 (x,y)）
//
// flags[0] 之所以要单独把"是否关键帧"送出来：视频编码的解码器必须知道
// 每个 chunk 是 key 还是 delta，否则 EncodedVideoChunk 类型填错，
// 解出来就是绿屏/马赛克，而且是那种重启会话才会恢复的错。
//
// 用二进制而非 base64 JSON：base64 会平白多 33% 带宽，在“流畅优先”下不可接受。
const (
	frameMagic     = byte(0x31)
	frameHeaderLen = 24
)

// sessionKey 把「机器码 + 会话 ID」拼成 RdcliManager 的内部键。
//
// 受助机（本机共享自身屏幕）每机只有一个共享会话，故主机侧按机器码单键即可；
// 操作员侧可同时遥控多台主机，必须用「机器码/会话 ID」复合键区分不同受控机，
// 否则多个受控机会因共享同一键而互相覆盖（旧版「会话码恒定不变」正是这个坑）。
func sessionKey(machineCode, sessionID string) string {
	return machineCode + "/" + sessionID
}

func encodeFrameHeader(f *proto.Frame) []byte {
	h := make([]byte, frameHeaderLen, frameHeaderLen+len(f.Data))
	h[0] = frameMagic
	h[1] = byte(f.Format)
	h[2] = byte(f.Kind) // 0=关键帧 1=增量；视频解码器据此判断 chunk 类型
	binary.BigEndian.PutUint32(h[4:], uint32(f.Seq))
	x, y, w, hh := f.Rect()
	binary.BigEndian.PutUint16(h[8:], uint16(x))
	binary.BigEndian.PutUint16(h[10:], uint16(y))
	binary.BigEndian.PutUint16(h[12:], uint16(w))
	binary.BigEndian.PutUint16(h[14:], uint16(hh))
	binary.BigEndian.PutUint16(h[16:], uint16(f.Width))
	binary.BigEndian.PutUint16(h[18:], uint16(f.Height))
	binary.BigEndian.PutUint32(h[20:], uint32(len(f.Data)))
	return h
}

// wsSink 串行化对同一 WebSocket 的写入。
// 屏幕帧（二进制）与对话/状态（JSON）共用一条连接，两个方向各有一个协程在推，
// 不加锁会出现并发写导致的分片交错，浏览器侧解析直接崩。
type wsSink struct {
	mu sync.Mutex
	c  *websocket.Conn
}

func newWSSink(c *websocket.Conn) *wsSink { return &wsSink{c: c} }

func (s *wsSink) json(v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c.WriteJSON(v)
}

func (s *wsSink) binary(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c.WriteMessage(websocket.BinaryMessage, b)
}

// RdcliManager 管理本机发起/参与的屏幕协助会话（受助机与操作员两侧）。
type RdcliManager struct {
	mu        sync.Mutex
	hosts     map[string]*session.HostSession
	viewers   map[string]*session.ViewerSession
	injectors map[string]*inject.Injector
	hostSink  map[string]*wsSink     // code → 受助机端事件 WS（收操作员对话、推码率档位）
	errs      map[string]string      // 致命错误（如启动失败）：会终止会话，UI 据此复位按钮
	notices   map[string]string      // 瞬态提示（如链路断开等待重连）：不终止会话，UI 保持共享态并提示
	rateUntil map[string]int64       // 机器码 → 配对频控解除的 unix 秒（>0 表示「开始共享」被 429 阻断中）
	channels  map[string]channelInfo // code → 当前通道（UI 要显示"为什么走中继"）
}

// channelInfo 一条会话当前使用的通道。
type channelInfo struct {
	Kind   string `json:"kind"`   // p2p | relay
	Label  string `json:"label"`  // P2P 直连 / 服务器中继
	Reason string `json:"reason"` // 为什么是它
}

// noteChannel 记录/更新某会话的通道（首次建立与热升级都会回调）。
func (m *RdcliManager) noteChannel(code string, k channel.Kind, reason string) {
	m.mu.Lock()
	m.channels[code] = channelInfo{Kind: string(k), Label: k.Label(), Reason: reason}
	m.mu.Unlock()
	log.Printf("[rdcli] 会话 %s 通道: %s（%s）", code, k.Label(), reason)
}

// Channel 查询某会话当前通道。
func (m *RdcliManager) Channel(code string) channelInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.channels[code]; ok {
		return c
	}
	return channelInfo{Kind: "relay", Label: "服务器中继", Reason: "尚未建立链路"}
}

// SessionView 一条活动远程协助会话的精简对外视图（不含敏感信息）。
type SessionView struct {
	Code        string `json:"code"` // 会话内部键（host=机器码；viewer=机器码/会话ID）
	Role        string `json:"role"` // host=受助机(本机共享) / viewer=操作员(连到他人)
	MachineCode string `json:"machine_code"`
	SessionID   string `json:"session_id"`
	Connected   bool   `json:"connected"` // 是否已建立有效链路（已联通）
	Channel     string `json:"channel"`   // 当前通道 kind（p2p/relay），未建立为空
}

// ListSessions 列出本机当前所有活动远程协助会话，按「已联通优先」排序：
// 已联通排在前面，其次按角色（host 在前）、再按 code 稳定排序。
// 供托盘「远程协助」子菜单展示（fix24）。
func (m *RdcliManager) ListSessions() []SessionView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionView, 0, len(m.hosts)+len(m.viewers))
	for code, h := range m.hosts {
		ch := m.channels[code]
		out = append(out, SessionView{
			Code: code, Role: "host",
			MachineCode: h.MachineCode(), SessionID: h.SessionID(),
			Connected: h.ViewerConnected(), Channel: ch.Kind,
		})
	}
	for code, v := range m.viewers {
		ch := m.channels[code]
		out = append(out, SessionView{
			Code: code, Role: "viewer",
			MachineCode: v.MachineCode(), SessionID: v.SessionID(),
			Connected: v.Connected(), Channel: ch.Kind,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Connected != out[j].Connected {
			return out[i].Connected // true(已联通) 排前
		}
		if out[i].Role != out[j].Role {
			return out[i].Role == "host" // host 在前
		}
		return out[i].Code < out[j].Code
	})
	return out
}

// NewRdcliManager 创建会话管理器。
func NewRdcliManager() *RdcliManager {
	return &RdcliManager{
		hosts:     map[string]*session.HostSession{},
		viewers:   map[string]*session.ViewerSession{},
		injectors: map[string]*inject.Injector{},
		hostSink:  map[string]*wsSink{},
		errs:      map[string]string{},
		notices:   map[string]string{},
		rateUntil: map[string]int64{},
		channels:  map[string]channelInfo{},
	}
}

func (m *RdcliManager) setError(code, msg string) {
	m.mu.Lock()
	m.errs[code] = msg
	m.mu.Unlock()
	log.Printf("[rdcli] 会话 %s 失败: %s", code, msg)
}

// setNotice 记录一条瞬态提示（如链路断开等待重连）。与 errs 不同，瞬态提示
// 不终止会话，UI 应保持「共享中」态并显式提示，而不是复位按钮或停掉轮询。
func (m *RdcliManager) setNotice(code, msg string) {
	m.mu.Lock()
	m.notices[code] = msg
	m.mu.Unlock()
	log.Printf("[rdcli] 会话 %s 提示: %s", code, msg)
}

// notice 读取某会话的瞬态提示（无则空串）。
func (m *RdcliManager) notice(code string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notices[code]
}

// setRateLimit 记录某机器码因「配对频控（429）」被服务端临时阻断：同时写入致命错误
// 文案（UI 展示）与解除时间 unix 秒。与 setError 不同，它**不立即停掉占位 host**——
// 让 /api/remote/share/status 在封禁期内持续回传 retry_after，前端据此禁用「开始共享」
// 并做倒计时；封禁到期由 clearRateLimitIfExpired 自动清场并复位 UI（fix53）。
func (m *RdcliManager) setRateLimit(code string, until int64, msg string) {
	m.mu.Lock()
	m.errs[code] = msg
	m.rateUntil[code] = until
	m.mu.Unlock()
	log.Printf("[rdcli] 会话 %s 被频控: %s（约 %d 秒后解除）", code, msg, until-time.Now().Unix())
}

// clearRateLimitIfExpired 在状态查询时调用：若频控解除时间已过，清理错误与封禁标记，
// 并清掉占位 host（Start 已失败），使 active 回落、UI 重新可点击（fix53）。
func (m *RdcliManager) clearRateLimitIfExpired(code string) {
	m.mu.Lock()
	u := m.rateUntil[code]
	expired := u > 0 && time.Now().Unix() >= u
	if expired {
		delete(m.rateUntil, code)
		delete(m.errs, code)
	}
	m.mu.Unlock()
	if expired {
		// stopHost 会清 hosts/injectors/notices 并安全 Stop，且不触碰 errs/rateUntil
		// （上面已清），因此这里调用安全。
		m.stopHost(code)
	}
}

// retryAfter 返回某机器码距频控解除的剩余秒数（已过期/无封禁返回 0）。
func (m *RdcliManager) retryAfter(code string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.rateUntil[code]
	if u <= 0 {
		return 0
	}
	rem := u - time.Now().Unix()
	if rem < 0 {
		rem = 0
	}
	return int(rem)
}

// SetHostResolution 受助机 UI：设置输出分辨率模式。
//   - mode="auto"：开启自适应，以受控端原生为基准、操作员画布为软上限（缺省）。
//   - mode="fixed"：固定为 w×h（w、h 都 ≤0 表示原生/不缩放）。
//
// 仅作用于 code 对应的正在进行的受助机会话；无活动会话返回错误。
func (m *RdcliManager) SetHostResolution(code, mode string, w, h int) error {
	m.mu.Lock()
	hst := m.hosts[code]
	m.mu.Unlock()
	if hst == nil {
		return fmt.Errorf("该机器码没有正在共享的会话")
	}
	if mode == "fixed" {
		hst.SetOutputSize(w, h)
	} else {
		hst.SetAutoFit(true)
	}
	return nil
}

// Error 查询某会话最近一次异步失败原因（UI 轮询用）。
func (m *RdcliManager) Error(code string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.errs[code]
}

func (m *RdcliManager) addHost(code string, h *session.HostSession, inj *inject.Injector) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.hosts[code]; ok {
		old.Stop()
	}
	if old, ok := m.injectors[code]; ok {
		_ = old.Close()
	}
	m.hosts[code] = h
	if inj != nil {
		m.injectors[code] = inj
	}
	delete(m.errs, code)
	delete(m.notices, code)
}

func (m *RdcliManager) addViewer(code string, v *session.ViewerSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.viewers[code] = v
}

func (m *RdcliManager) stopHost(code string) {
	m.mu.Lock()
	h := m.hosts[code]
	delete(m.hosts, code)
	inj := m.injectors[code]
	delete(m.injectors, code)
	delete(m.notices, code)
	m.mu.Unlock()
	if h != nil {
		h.Stop()
	}
	if inj != nil {
		_ = inj.Close()
	}
}

func (m *RdcliManager) stopViewer(code string) {
	m.mu.Lock()
	v := m.viewers[code]
	delete(m.viewers, code)
	m.mu.Unlock()
	if v != nil {
		v.Stop()
	}
}

// stopViewerIfCurrent 只停 map 里登记的那个会话（按指针比对）。
//
// handleViewerWS 用 `defer stopViewer(code)` 收尾时，若同码的新会话已把
// map 项替换掉（旧页面晚关 / 独立窗口接管），按 code 停会把**新会话**误杀掉
// ——表现为"独立窗口连上后，一关主窗口画面就断"。必须按指针判定。
func (m *RdcliManager) stopViewerIfCurrent(code string, v *session.ViewerSession) {
	m.mu.Lock()
	cur := m.viewers[code]
	if cur != v {
		m.mu.Unlock()
		return
	}
	delete(m.viewers, code)
	m.mu.Unlock()
	if cur != nil {
		cur.Stop()
	}
}

// getViewer 取回指定 code 的正在进行的操作员会话（按指针，不触发接管判定）。
// 供「手动重连」等需要直接操作会话的场景使用；无则 nil（前端据此提示尚未连接）。
func (m *RdcliManager) getViewer(code string) *session.ViewerSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.viewers[code]
}

func (m *RdcliManager) hostChat(code, text string, toClipboard bool) error {
	m.mu.Lock()
	h := m.hosts[code]
	m.mu.Unlock()
	if h == nil {
		return errors.New("没有正在共享的受助机会话")
	}
	return h.SendChat(text, toClipboard)
}

func (m *RdcliManager) telemetry(code string) session.Telemetry {
	m.mu.Lock()
	h := m.hosts[code]
	m.mu.Unlock()
	if h == nil {
		return session.Telemetry{}
	}
	return h.Telemetry()
}

func (m *RdcliManager) attachHostSink(code string, s *wsSink) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.hosts[code]; !ok {
		return false
	}
	m.hostSink[code] = s
	return true
}

func (m *RdcliManager) detachHostSink(code string, s *wsSink) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.hostSink[code]; ok && cur == s {
		delete(m.hostSink, code)
	}
}

func (m *RdcliManager) sinkFor(code string) *wsSink {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hostSink[code]
}

// sigForRdcli 按当前配置构造一个对接 hbbs 的信令客户端。
//
// cred 必须传「本次会话实际要用的凭据」（即 rdcliCredential 的结果），
// 不能图省事用 rdcliCredential()：后者优先返回账户 JWT——当账户令牌已被信令侧
// 拒绝、决策回退到设备凭据时，这个回退只会作用到中继握手（Config.Auth），
// 信令建会话却仍拿着坏 JWT 去 401，报出一堆误导性的「共享口令不匹配」。
func (a *App) sigForRdcli(cred string) session.Signal {
	return session.NewHTTPClientSignal(a.cfg.Rdcli.SignalURL, cred)
}

// probeSignalWithRetry 在「开始共享 / 连接」真正建会话之前，自动测试信令服务器是否
// 联通：连续重试最多 5 次，全部失败才返回错误。信使用户无需手动配置——地址由账户服务端
// 登录后下发（applyRemoteAssist），未登录回落官方缺省；这里只做「连通性自检 + 重试」，
// 避免直接建会话才在 /api/register 上 401 / 超时，把用户引向完全错误的排查方向。
//
// 仅对「网络类瞬时故障」（不可达 / 超时 / DNS / TLS）重试；凭据类（ErrAuthMismatch）、
// 协议类（ErrNotSignalService / ErrVerifyUnsupported）属非瞬时故障，重试无意义，直接返回。
func (a *App) probeSignalWithRetry(ctx context.Context, cred string) error {
	const maxRetry = 5
	base := strings.TrimRight(a.cfg.Rdcli.SignalURL, "/")
	if base == "" {
		return fmt.Errorf("未配置信令地址，无法测试连通性（请先登录账户以自动获取信令地址）")
	}
	var lastErr error
	for i := 0; i < maxRetry; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		cli := signal.NewClient(base, cred)
		cli.HTTP = netx.NewClient(5 * time.Second)
		_, err := cli.Verify(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if errors.Is(err, signal.ErrAuthMismatch) ||
			errors.Is(err, signal.ErrNotSignalService) ||
			errors.Is(err, signal.ErrVerifyUnsupported) {
			return err
		}
		log.Printf("[rdcli] 信令连通测试第 %d/%d 次失败: %v", i+1, maxRetry, err)
	}
	return fmt.Errorf("信令服务器连通测试失败（已重试 %d 次）: %w", maxRetry, lastErr)
}

// hwCapturer 由 GPU 采集后端实现（Windows DXGI / Linux DRM），用于如实展示“硬件加速”。
type hwCapturer interface{ HardwareAccelerated() bool }

// sizeable 由所有采集后端实现，返回采集输出尺寸。
// 键鼠注入拿它当“操作员坐标系”的基准：DPI 虚拟化或采集降采样时，
// 采集尺寸与真实桌面尺寸不等，不换算鼠标就会偏出半屏。
type sizeable interface{ Size() (int, int) }

// newCapturer 返回平台采集器；无桌面或不支持时回退 headless（便于协议联调）。
// 第二个返回值表示是否走了硬件（GPU）采集路径。
func newCapturer(w, h int) (capture.Capturer, bool, error) {
	c, err := capture.NewCapturer()
	if err != nil {
		return capture.NewHeadlessCapturer(w, h), false, err
	}
	if hc, ok := c.(hwCapturer); ok {
		return c, hc.HardwareAccelerated(), nil
	}
	return c, false, nil
}

// stunServers 返回实际用于打洞的 STUN 服务器列表。
//
// 用户没配 rdcli.stun 时用内置默认：不配也能跑，但发布的只是本机私网地址，
// 跨公网基本必失败，结果是所有会话都走中继——"自动选路"就成了摆设。
func (a *App) stunServers() []string {
	a.profilesMu.Lock()
	stun := a.cfg.Rdcli.Stun
	a.profilesMu.Unlock()
	if len(stun) > 0 {
		return stun
	}
	return p2p.DefaultStun
}

// rdcliCredential 返回实际用于鉴权的凭据串。
//
// 优先级：设备凭据（AuthToken，由一次性注册码换来）> 共享口令（Auth）。
// 两者都为空即"服务端也不要求鉴权"的零配置场景——与历史行为一致。
func (a *App) rdcliCredential() string {
	a.profilesMu.Lock()
	token, auth := a.cfg.Rdcli.AuthToken, a.cfg.Rdcli.Auth
	a.profilesMu.Unlock()
	if t := strings.TrimSpace(token); t != "" {
		return t
	}
	return strings.TrimSpace(auth)
}

// 鉴权来源（供 UI 如实展示：现在到底是用凭据还是口令在鉴权）。
const (
	AuthSourceDevice = "device" // 设备凭据（注册码激活）
	AuthSourceShared = "shared" // 老式共享口令
	AuthSourceNone   = "none"   // 本机未配置，服务端大概是零配置部署
)

// rdcliAuthSource 返回当前鉴权来源。
func (a *App) rdcliAuthSource() string {
	a.profilesMu.Lock()
	defer a.profilesMu.Unlock()
	switch {
	case strings.TrimSpace(a.cfg.Rdcli.AuthToken) != "":
		return AuthSourceDevice
	case strings.TrimSpace(a.cfg.Rdcli.Auth) != "":
		return AuthSourceShared
	default:
		return AuthSourceNone
	}
}

// rdcliSourceOf 按凭据串判定它的来源（供 UI 如实展示"这次实际用的哪份凭据"）。
func (a *App) rdcliSourceOf(cred string) string {
	a.profilesMu.Lock()
	token, auth := strings.TrimSpace(a.cfg.Rdcli.AuthToken), strings.TrimSpace(a.cfg.Rdcli.Auth)
	a.profilesMu.Unlock()
	cred = strings.TrimSpace(cred)
	switch {
	case cred == "":
		return AuthSourceNone
	case token != "" && cred == token:
		return AuthSourceDevice
	case auth != "" && cred == auth:
		return AuthSourceShared
	default:
		// 回退/探测中间态：凭据不等于任何已配置项（理论不可达），按形态兜底。
		if strings.HasPrefix(cred, "c1.") {
			return AuthSourceDevice
		}
		return AuthSourceShared
	}
}

// ensureDeviceID 返回本机标识；首次调用时生成并落盘。
//
// 只用于在服务端凭据列表里区分"哪台设备"，**不是**安全凭据——
// 真正的凭证是 AuthToken 里的 secret（服务端只存它的 sha256）。
// p2pEnabledForCurrent 依据「账户态 × 手动开关 × 服务端下发的付费状态」计算本次会话的 P2P 策略。
//
// 商业规则（2026-10-02 最终校正）：
//   - 临时密码（共享口令、未登录账户）用户：仅走中继，不打洞（免费档）。
//   - 长期密码（账户）用户：无论是否付费，都「尝试打洞」——但只在「同子网」场景下能成。
//     同一 NAT 跨子网、跨 NAT 由 dial.Hole 内部统一回落中继，不打洞（产品规则：
//     「同一 NAT 非同一网段不打洞」对所有用户一律适用）。
//     付费状态只决定「是否弹付费墙」与「是否解锁长期密码」，不决定「是否尝试打洞」。
//   - 非付费（长期密码未付费）：打洞 10 秒超时回落中继，并弹付费墙（paymentRequired=true）。
//   - 已付费（长期密码权益有效，p2p_allowed=true）：打洞 10 秒超时回落中继，不弹付费墙。
//
// 返回值：punch 是否尝试打洞、打洞预算（账户用户均 10s）、是否需提示付费、付费提示文案。

// p2pEnabledForCurrent 依据「手动开关」计算本次会话的 P2P 策略（开源版无账户/付费区分）。
//
// 开源版对所有用户开放 P2P 打洞直连（连接免费）：打洞 10 秒超时自动回落中继。
// 排查"画面卡但服务端正常"时可在 config.json 把 rdcli.p2p 设为 false 强制走中继做对照。
func (a *App) p2pEnabledForCurrent() (punch bool, timeout time.Duration, paymentRequired bool, paymentLabel string) {
	a.profilesMu.Lock()
	manual := a.cfg.Rdcli.P2PEnabled()
	a.profilesMu.Unlock()
	if !manual {
		return false, 0, false, ""
	}
	return true, 10 * time.Second, false, ""
}

func (a *App) ensureDeviceID() string {
	a.profilesMu.Lock()
	id := strings.TrimSpace(a.cfg.Rdcli.DeviceID)
	if id != "" {
		a.profilesMu.Unlock()
		return id
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		// 生成失败不该阻断激活：退回主机名，服务端仍能展示出"是谁"。
		a.profilesMu.Unlock()
		if h, herr := os.Hostname(); herr == nil && h != "" {
			return h
		}
		return "unknown"
	}
	id = hex.EncodeToString(b)
	a.cfg.Rdcli.DeviceID = id
	_ = a.cfg.Save()
	a.profilesMu.Unlock()
	return id
}

// deviceLabel 人类可读的设备名（主机名），随激活一起上报。
func (a *App) deviceLabel() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return ""
}

// encoderFormat 把 UI 上的编码器名映射为格式号；未知值取无损 deflate。
func encoderFormat(name string) codec.Format {
	if f := codec.ParseFormat(name); f != 0 && f != codec.FormatRGBA {
		return f
	}
	return codec.FormatDeflate
}

// handleRemoteCapabilities 返回本机远程协助能力（供 UI 如实展示）：
// 键鼠注入是否可用、为什么不可用、有哪些编码器。
//
// inject_reason/inject_note 是刻意加的：Linux 下“不支持”可能是 Wayland 会话、
// 也可能是 DISPLAY 没进来，用户需要知道是哪一种、怎么改，否则只能干瞪眼。
//
// 这里刻意**不**探测采集器：Windows 上创建采集器意味着真的去建 D3D/DXGI 设备，
// 为了一句“是否硬件加速”而分配 GPU 资源（还得记得释放）不划算。
// 采集是否走硬件由 /api/remote/share 的响应如实回报。
func (a *App) handleRemoteCapabilities(w http.ResponseWriter, r *http.Request) {
	// 视频编码能否用取决于"此刻有没有浏览器页面登记为编码桥"，
	// 所以每次查询都现取，不用缓存——否则页面关掉后 UI 还在承诺 H.265 可用。
	avail := a.enc.availableVideo()
	caps := codec.Capabilities(avail)
	list := make([]map[string]any, 0, len(caps))
	for _, c := range caps {
		list = append(list, map[string]any{
			"name":      c.Name,
			"format":    uint32(c.Format),
			"lossless":  c.Lossless,
			"video":     c.Video,
			"available": c.Available,
			"reason":    c.Reason,
		})
	}
	// p2pEnabledForCurrent 自带 profilesMu 加锁，外面不能再包一层——
	// sync.Mutex 不可重入，重复加锁会当场死锁（曾导致 /api/remote/capabilities
	// 等远程协助入口永久挂起：机器码不回填、键鼠注入一直"检测中"）。
	punch, p2pTimeout, paymentRequired, paymentLabel := a.p2pEnabledForCurrent()
	// 机器码是本机稳定身份（重装系统/换主板才变），页面一打开就能显示，
	// 不必等"开始共享"——操作员抄码可以提前准备。
	mcStr := ""
	if mc, err := identity.MachineCode(); err == nil {
		mcStr = mc
	}
	p2pTimeoutSec := int(p2pTimeout / time.Second)
	writeJSON(w, http.StatusOK, map[string]any{
		"machine_code":     mcStr,
		"inject_supported": inject.Supported(),
		"inject_reason":    inject.Reason(),
		"inject_note":      inject.Note(),
		"encoders":         list,
		// 打洞能否成功说不准，但"有没有开"是确定的，UI 要如实显示
		"p2p_enabled": punch,
		// 打洞超时（秒）：账户用户尝试打洞时为 10 秒，超时回落中继
		"p2p_timeout": p2pTimeoutSec,
		// 付费墙：长期密码用户未付费时为真，UI 据此展示「¥10/台/月」提示
		"payment_required": paymentRequired,
		"payment_label":    paymentLabel,
		"stun":             a.stunServers(),
		// 鉴权来源：让 UI 说清"现在是设备凭据还是老式共享口令"，
		// 而不是笼统一句"已配置"——后者在排查 401 时毫无帮助。
		"auth_source": a.rdcliAuthSource(),
	})
}

// handleShareStart 受助机发起：采集本机屏幕并经 rdcli 端到端加密推给操作员。
// 请求体：{width?, height?, encoder?}；返回 {machine_code, session_id} 供操作员输入配对。
//
// 机器码是本机稳定身份（由 identity.MachineCode 派生，跨平台稳定）；
// 会话 ID 每次协助临时随机生成（同时是中继配对令牌），用后即废、不可预测，
// 根除旧版「会话码永远 RD-4c5748」导致任何人凭一次会话码就能长期重连的安全缺陷。
func (a *App) handleShareStart(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Rdcli.SignalURL == "" {
		httpError(w, http.StatusBadRequest, "未配置信令地址（rdcli.signal_url）")
		return
	}
	var req struct {
		Width         int    `json:"width"`
		Height        int    `json:"height"`
		Encoder       string `json:"encoder"`
		AllowKeyboard *bool  `json:"allow_keyboard"` // 受助机侧「键盘」勾选；nil=默认允许
		AllowMouse    *bool  `json:"allow_mouse"`    // 受助机侧「鼠标」勾选；nil=默认允许
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Width <= 0 {
		req.Width = 1280
	}
	if req.Height <= 0 {
		req.Height = 800
	}

	cap, hw, capErr := newCapturer(req.Width, req.Height)
	if capErr != nil {
		log.Printf("[rdcli] 使用 headless 采集器（无桌面）: %v", capErr)
	}

	// 机器码（稳定身份）+ 临时会话 ID（中继令牌）。
	machineCode, err := identity.MachineCode()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "获取本机机器码失败: "+err.Error())
		return
	}
	// 会话 ID：开源版仅提供临时会话——每次协助随机生成，共享结束即作废
	// （不可预测、不可重连，最安全）。商业版的「长期密码（固定会话）」此处不开放。
	sessionID := session.NewCode()
	// 主机侧按机器码单键即可（每机只有一个屏幕共享）；会话 ID 仅用于下发配对。
	code := machineCode
	// 幂等闸门：同一受助机（machineCode）只应有一个 HostSession 在跑。
	// 否则两份 host 会用同一会话 token 把对方当成"操作员"互相对打（候选交换互相命中）、
	// 并到中继开两条同 token 连接互踢 RST——正是 P2P 假通、链路断断续续的根因。
	// 已在共享中直接返回（幂等），避免页面重复初始化/连点把第二个实例拉起来。
	a.rdcli.mu.Lock()
	if old, exists := a.rdcli.hosts[code]; exists {
		a.rdcli.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"already":      true,
			"machine_code": old.MachineCode(),
			"session_id":   old.SessionID(),
		})
		return
	}
	a.rdcli.mu.Unlock()
	format := encoderFormat(req.Encoder)
	// 视频编码需要浏览器编码桥；不可用时**明确回退并告知**，
	// 而不是让用户开始共享后才发现画面走的是 deflate（那样他会以为是 bug）。
	fallback := ""
	if codec.IsVideo(format) {
		if !a.enc.supports(format) {
			fallback = fmt.Sprintf("本机当前无法使用 %s 编码（需打开远程协助页面且浏览器支持 WebCodecs），已改用 deflate", format)
			format = codec.FormatDeflate
		}
	}
	// p2pEnabledForCurrent 自带 profilesMu 加锁，外面不能再包一层——
	// sync.Mutex 不可重入，重复加锁会当场死锁（曾导致 /api/remote/capabilities
	// 等远程协助入口永久挂起：机器码不回填、键鼠注入一直"检测中"）。
	punch, p2pTimeout, paymentRequired, paymentLabel := a.p2pEnabledForCurrent()

	// 首次使用时自助注册（已有凭据则直接跳过；open 模式自动放行）。
	// 登录账户后凭据由账户体系自动取用（账户 JWT 优先），无需手抄共享口令；
	// 仅「未对接账户服务端」的旧式手动部署在缺凭据时才会落到 need_auth——此时提示去「⚙ 中继设置」配置。
	if err := a.ensureEnrolled(r.Context()); err != nil {
		if errors.Is(err, ErrNeedSharedPassword) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": err.Error(), "need_auth": true,
			})
			return
		}
		httpError(w, http.StatusBadRequest, "注册失败: "+err.Error())
		return
	}

	// 凭据实测回退：账户令牌被信令侧拒绝时改用设备凭据（见 rdcliResolvedCredential）。
	// 同一份凭据必须同时用于信令建会话与中继握手——两处各用各的就会出现
	// 「信令 401 但中继握手本来能过」的割裂失败。
	cred := a.rdcliCredential()

	// 建会话前自动检测信令服务器连通性（不通重试 5 次），失败直接报错，避免建会话时才在 /api/register 上 401 / 超时。
	if err := a.probeSignalWithRetry(r.Context(), cred); err != nil {
		httpError(w, http.StatusBadGateway, "信令服务器连通测试失败: "+err.Error())
		return
	}

	host, err := session.NewHost(&session.Config{
		MachineCode: machineCode,
		SessionID:   sessionID,
		RelayAddr:   a.cfg.Rdcli.RelayURL,
		Auth:        cred,
		Transport:   a.cfg.Rdcli.Transport,
		KCPKey:      []byte(a.cfg.Rdcli.KCPKey),
		Stun:        a.stunServers(),
		Capturer:    cap,
		Encoder:     format,
		P2P:         punch,
		P2PTimeout:  p2pTimeout,
		P2PPort:     a.cfg.Rdcli.P2PPort,
		// 开源版仅临时会话：操作员离线后在重连窗口耗尽后自我撤销信令会话。
		Persistent:      false,
		FrameEncFactory: a.frameEncoderFactory(format),
		OnChannel: func(k channel.Kind, reason string) {
			a.rdcli.noteChannel(code, k, reason)
		},
		// fix51：受助机首连按 PairWindow 多轮等待操作员（最长约 10 分钟），
		// 轮次进度实时透传给受助机 UI（远程协助页对话区），不再「静默干等 1 分钟后报错」。
		OnProgress: func(stage, msg string) {
			a.rdcli.setNotice(code, msg)
		},
	}, a.sigForRdcli(cred))
	if err != nil {
		httpError(w, http.StatusInternalServerError, "创建受助机会话失败: "+err.Error())
		return
	}
	if fallback != "" {
		log.Printf("[rdcli] %s", fallback)
	}

	inj := inject.New()
	// 受助机侧键/鼠开关：UI 勾选项，默认都开；共享过程中也可经
	// /api/remote/input-policy 实时改，这里只是落定「开始共享那一刻」的状态。
	inj.SetInputAllow(req.AllowKeyboard == nil || *req.AllowKeyboard,
		req.AllowMouse == nil || *req.AllowMouse)
	// 告诉注入器“操作员看到的画面有多大”，它才能把坐标换算到真实桌面像素。
	if sz, ok := cap.(sizeable); ok {
		if cw, ch := sz.Size(); cw > 0 && ch > 0 {
			inj.SetReference(cw, ch)
		}
	}
	// 自适应分辨率会改变实际发送帧尺寸：每当发送尺寸变化，同步更新键鼠坐标参考系，
	// 否则操作员画布坐标与桌面坐标比例错位 → 鼠标偏移/失灵（自适应模式尤其明显）。
	host.OnOutputSize = func(w, h int) {
		if w > 0 && h > 0 {
			inj.SetReference(w, h)
		}
	}
	// 操作员输入 → 本机键鼠。输入事件优先于画面：链路里它们是独立小消息，
	// 不排队等帧，故即使画面降档操作手感也不受影响。
	var injWarnOnce sync.Once
	// 输入链路诊断（123GO_INPUT_DEBUG=1 开启）：“画面正常但键鼠失效”需要先分清
	// 是「事件没到受助机」还是「到了但注入失败」——这里对收到的输入事件做限频
	// 计数日志，配合操作员侧的发送失败日志即可定位丢失环节。
	inputDebug := os.Getenv("123GO_INPUT_DEBUG") != ""
	var inCount, inLastLog int64
	host.InputHandler = func(e *proto.Input) {
		if inputDebug {
			inCount++
			now := time.Now().UnixMilli()
			if now-inLastLog > 5000 {
				inLastLog = now
				log.Printf("[rdcli][input-debug] 收到输入事件累计 %d（最新 kind=%d）", inCount, e.Kind)
			}
		}
		if err := inj.Handle(e); err != nil {
			injWarnOnce.Do(func() { log.Printf("[rdcli] 键鼠注入不可用: %v", err) })
		}
	}
	// 会话结束（对端掉线/停止共享）时补发释放仍按着的键。不补发的后果：
	// 操作员在按键中途断线，keyup 永远不会再来，受助机的修饰键被永久按住，
	// 桌面键盘表现为"失灵"（Linux XTEST 下尤其明显）。
	host.OnEnd = func() { inj.ReleaseAll() }
	// 操作员对话 → 本机 UI；勾选“发到剪贴板”时顺手写入本机剪贴板，
	// 受助机直接 Ctrl+V 就能粘贴操作员发来的命令。
	host.ChatHandler = func(msg *proto.Chat) {
		if msg.ToClipboard {
			if err := setOSClipboardText(msg.Text); err == nil {
				log.Printf("[rdcli] 已把操作员对话写入本机剪贴板（%d 字符）", len(msg.Text))
			}
		}
		if sink := a.rdcli.sinkFor(code); sink != nil {
			_ = sink.json(map[string]any{
				"type": "chat", "from": "viewer", "text": msg.Text,
				"to_clipboard": msg.ToClipboard, "ts": msg.TS,
			})
		}
	}

	a.rdcli.addHost(code, host, inj)
	// 受助机开始共享时，自动起动“正向文件接收端”（操作员→受助机 落 inbox）。
	// 这样操作员无需受助机额外点“开始共享”即可发文件，符合“万全之策”的无列目录模型。
	if a.cfg.Rdcli.RelayURL != "" {
		go a.startFileInboxAuto(sessionID, false)
	}
	// 异步启动：Start 内部会在 ExchangeKey 处阻塞等待操作员接入（最长约 10 分钟，
	// 按 PairWindow 多轮重试；期间轮次进度经 OnProgress → setNotice 透出），
	// 必须由后台 goroutine 跑；handler 立即返回 machine_code/session_id 给前端，
	// 前端据此建立事件 WebSocket 并轮询状态。同步调用会让 HTTP 请求挂起、前端拿不到
	// 响应（空 body），进而在前端 JSON.parse 时抛 SyntaxError。
	go func() {
		if e := host.Start(); e != nil {
			// 被服务端配对频控（429）→ 记录解除时间，让前端倒计时禁点，而非立即复位
			// （立即复位会诱导用户反复点击，反而把封禁越烧越长，fix53）。
			var rl *signal.RateLimitedError
			if errors.As(e, &rl) {
				until := time.Now().Add(time.Duration(rl.RetryAfter) * time.Second).Unix()
				a.rdcli.setRateLimit(code, until, "受助机启动失败: "+e.Error())
			} else {
				a.rdcli.setError(code, "受助机启动失败: "+e.Error())
			}
			a.rdcli.stopHost(code) // 启动失败清掉占位 host，允许后续重试
			return
		}
		a.audit("rdcli_share", code, "", "ok", code)
		for {
			select {
			case e, ok := <-host.Errs:
				if !ok {
					return
				}
				// 会话建立后的所有异步事件都是「链路断开→等待重连」这类瞬态提示，
				// 不应当作致命错误（否则 UI 会停掉轮询并复位按钮，重连后界面再无变化）。
				// 真正的致命错误（启动失败）已在上面的 host.Start() 分支用 setError 记录。
				a.rdcli.setNotice(code, e.Error())
			case <-host.Done():
				// 会话自然结束（操作员离线超时 / 中继硬失败）时，从活动表移除受助机，
				// 使 /api/remote/share/status 回到 active=false，前端共享按钮复位为
				// 「开始共享」，避免一直卡在「共享中…」。用户主动停止走 handleShareStop
				// 已先删表，此处 stopHost 幂等（host 已结束，再 Stop 安全）。
				a.rdcli.stopHost(code)
				return
			}
		}
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"machine_code":         machineCode,
		"session_id":           sessionID,
		"inject_supported":     inject.Supported(),
		"hardware_accelerated": hw,
		"encoder":              format.String(),
		"encoder_fallback":     fallback,
		"p2p_enabled":          punch,
		"payment_required":     paymentRequired,
		"payment_label":        paymentLabel,
	})
}

// handleShareStop 停止本机的屏幕共享。
// 请求体：{machine_code}
func (a *App) handleShareStop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MachineCode string `json:"machine_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MachineCode == "" {
		httpError(w, http.StatusBadRequest, "参数缺失")
		return
	}
	a.rdcli.stopHost(req.MachineCode)
	a.audit("rdcli_share_stop", req.MachineCode, "", "ok", req.MachineCode)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleShareStatus 查询受助机会话的异步错误（起停失败要能看见，而不是静默黑屏）。
// query: ?machine_code=XXXX
func (a *App) handleShareStatus(w http.ResponseWriter, r *http.Request) {
	machineCode := r.URL.Query().Get("machine_code")
	// 频控解除时间已到则自动清场（清错误标记与占位 host），让 UI 复位可点击。
	a.rdcli.clearRateLimitIfExpired(machineCode)
	a.rdcli.mu.Lock()
	hst, active := a.rdcli.hosts[machineCode]
	a.rdcli.mu.Unlock()
	connected := active && hst != nil && hst.ViewerConnected()
	writeJSON(w, http.StatusOK, map[string]any{
		"active":           active,
		"error":            a.rdcli.Error(machineCode),
		"viewer_connected": connected,
		"notice":           a.rdcli.notice(machineCode),
		"retry_after":      a.rdcli.retryAfter(machineCode),
	})
}

// handleInputPolicy 共享进行中实时切换受助机侧「键盘 / 鼠标」勾选。
// 请求体：{machine_code, keyboard?, mouse?}（nil 字段保持不变——这里以
// 「请求里显式带了什么」为准，与 handleShareStart 的 nil=默认允许语义不同）。
func (a *App) handleInputPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MachineCode string `json:"machine_code"`
		Keyboard    *bool  `json:"keyboard"`
		Mouse       *bool  `json:"mouse"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MachineCode == "" {
		httpError(w, http.StatusBadRequest, "参数缺失")
		return
	}
	a.rdcli.mu.Lock()
	inj := a.rdcli.injectors[req.MachineCode]
	a.rdcli.mu.Unlock()
	if inj == nil {
		httpError(w, http.StatusNotFound, "该机器码当前没有进行中的共享会话")
		return
	}
	inj.SetInputAllow(req.Keyboard != nil && *req.Keyboard, req.Mouse != nil && *req.Mouse)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRemoteResolution 受助机 UI：设置输出分辨率模式（共享进行中实时生效）。
// 请求体：{machine_code, mode, width, height}
//   - mode="auto"：自适应，以受控端原生为基准、操作员画布为软上限（缺省）。
//   - mode="fixed"：固定 width×height；都 ≤0 表示原生（不缩放）。
func (a *App) handleRemoteResolution(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MachineCode string `json:"machine_code"`
		Mode        string `json:"mode"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MachineCode == "" {
		httpError(w, http.StatusBadRequest, "参数缺失（需要 machine_code）")
		return
	}
	mode := req.Mode
	if mode != "fixed" {
		mode = "auto"
	}
	if err := a.rdcli.SetHostResolution(req.MachineCode, mode, req.Width, req.Height); err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode})
}

// handleViewerWS 操作员接入：WebSocket 承载屏幕帧（二进制）与键鼠/对话（JSON）。
// query: ?machine_code=XXXX&session_id=YYYY
//
// machine_code 是受助机稳定身份，session_id 是本次协助的临时令牌；
// 两者共同定位一台具体受控机的一次具体协助，操作员从受助机处手抄获得。
// 一个操作员可同时连接多台受控机（每台一个独立窗口），故这里用
// 「机器码/会话 ID」复合键，互不覆盖（见 sessionKey 注释）。
func (a *App) handleViewerWS(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	machineCode := q.Get("machine_code")
	sessionID := q.Get("session_id")
	if machineCode == "" || sessionID == "" {
		httpError(w, http.StatusBadRequest, "缺少 machine_code 或 session_id")
		return
	}
	if a.cfg.Rdcli.SignalURL == "" {
		httpError(w, http.StatusBadRequest, "未配置信令地址（rdcli.signal_url）")
		return
	}
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	sink := newWSSink(conn)

	// p2pEnabledForCurrent 自带 profilesMu 加锁，外面不能再包一层——
	// sync.Mutex 不可重入，重复加锁会当场死锁（曾导致 /api/remote/capabilities
	// 等远程协助入口永久挂起：机器码不回填、键鼠注入一直"检测中"）。
	punch, p2pTimeout, paymentRequired, paymentLabel := a.p2pEnabledForCurrent()

	if paymentRequired {
		// 长期密码用户但未付费：提示付费墙（连接仍免费：先 P2P 打洞、打不通回落中继；付费解锁长期密码）。
		_ = sink.json(map[string]any{
			"type":  "payment_required",
			"label": paymentLabel,
			"msg":   "仅「长期密码」为付费功能：远程协助连接免费（优先 P2P 打洞直连，打不通自动回落中继）；付费后解锁长期密码",
		})
	}

	// 首次使用时自助注册（已有凭据则直接跳过；open 模式自动放行）。
	// 登录账户后凭据由账户体系自动取用（账户 JWT 优先），无需手抄共享口令；
	// 仅「未对接账户服务端」的旧式手动部署在缺凭据时才会落到 need_auth——前端据此提示去「⚙ 中继设置」。
	if err := a.ensureEnrolled(r.Context()); err != nil {
		_ = sink.json(map[string]any{
			"type": "error", "msg": "注册失败: " + err.Error(),
			"need_auth": errors.Is(err, ErrNeedSharedPassword),
		})
		return
	}

	cred := a.rdcliCredential()

	// 建会话前自动检测信令服务器连通性（不通重试 5 次），失败直接报错，避免建会话时才在 /api/register 上 401 / 超时。
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 35*time.Second)
	probeErr := a.probeSignalWithRetry(probeCtx, cred)
	probeCancel()
	if probeErr != nil {
		_ = sink.json(map[string]any{"type": "error", "msg": "信令服务器连通测试失败: " + probeErr.Error()})
		return
	}

	code := sessionKey(machineCode, sessionID)

	// 同一受控机同一会话只保留一个操作员会话：主窗口还连着时又开独立窗口（或反过来），
	// 若不先停旧会话，两个 ViewerSession 会在信令侧抢同一个配对——keyHub 一次
	// 公钥交换只有两端，第二端要干等 60s 然后 408「等待对端连接超时」，表现成
	// "独立窗口经常连不上"。语义上后者是接管：旧页面随后关闭时也不许误杀新会话
	// （见 stopViewerIfCurrent）。
	a.rdcli.stopViewer(code)

	viewer, err := session.NewViewer(&session.Config{
		MachineCode: machineCode,
		SessionID:   sessionID,
		RelayAddr:   a.cfg.Rdcli.RelayURL,
		Auth:        cred,
		Transport:   a.cfg.Rdcli.Transport,
		KCPKey:      []byte(a.cfg.Rdcli.KCPKey),
		Stun:        a.stunServers(),
		P2P:         punch,
		P2PTimeout:  p2pTimeout,
		P2PPort:     a.cfg.Rdcli.P2PPort,
		OnChannel: func(k channel.Kind, reason string) {
			a.rdcli.noteChannel(code, k, reason)
			_ = sink.json(map[string]any{
				"type": "channel", "kind": string(k),
				"label": k.Label(), "reason": reason,
			})
		},
		// 链路死亡进入自动重连时立刻告知前端：重连最长约 1 分钟，
		// 不通知的话操作员会对着一帧死画面误以为一切正常。
		OnReconnecting: func(reason string) {
			_ = sink.json(map[string]any{"type": "reconnecting", "msg": reason})
		},
		// 连接过程的阶段进度（配对/密钥交换/中继/打洞）实时透传给前端状态栏，
		// 让操作员在等待期间看得到当前卡在哪一步，而不是对着静态文案干等。
		OnProgress: func(stage, msg string) {
			_ = sink.json(map[string]any{"type": "progress", "stage": stage, "msg": msg})
		},
	}, a.sigForRdcli(cred))
	if err != nil {
		_ = sink.json(map[string]any{"type": "error", "msg": err.Error()})
		return
	}
	viewer.FrameHandler = func(f *proto.Frame) {
		_ = sink.binary(append(encodeFrameHeader(f), f.Data...))
	}
	viewer.ChatHandler = func(m *proto.Chat) {
		_ = sink.json(map[string]any{
			"type": "chat", "from": m.From, "text": m.Text,
			"to_clipboard": m.ToClipboard, "ts": m.TS,
		})
	}
	// 视频编码（H.264/H.265/VP9）的解码器描述必须在首个视频帧之前下发，
	// 否则浏览器 VideoDecoder 不知道 SPS/PPS，解出来全是绿屏/花屏。
	viewer.CodecHandler = func(format uint32, desc []byte, name string) {
		_ = sink.json(map[string]any{
			"type": "codec", "format": format, "name": name,
			"desc_b64": base64.StdEncoding.EncodeToString(desc),
		})
	}

	startErr := make(chan error, 1)
	go func() { startErr <- viewer.Start() }()
	// fix50：硬超时放宽到 240s——Start 内部的公钥交换会容忍 relinkWaitRounds+1
	// 轮（fix51 起每轮最长 25s+10s 客户端缓冲 ≈ 35s，6 轮 ≈ 210s < 240s，见
	// viewer.Start 注释），旧的 60s 上限会在受助端正处于「检测死链→重连登记」窗口
	// 时把还在走向成功的会话掐死在半路。等待期间的阶段进度经 OnProgress 实时透传
	// 给前端状态栏，操作员不会无反馈地干等。
	select {
	case e := <-startErr:
		if e != nil {
			_ = sink.json(map[string]any{"type": "error", "msg": e.Error()})
			viewer.Stop() // Start 半途失败：释放 ctx/链路，避免悬挂
			return
		}
	case <-time.After(240 * time.Second):
		_ = sink.json(map[string]any{"type": "error", "msg": "配对超时：受助机可能已停止共享或旧会话已失效，请让受助机停止后重新开始共享再连"})
		viewer.Stop() // 悬空的 Start 必须停掉：否则它稍后连上也没人消费帧
		return
	}
	a.rdcli.addViewer(code, viewer)
	// 操作员接入会话时，自动起动“反向文件接收端”（受助机→操作员 落 inbox）。
	// 这样受助机无需操作员额外操作即可发文件过来，符合“万全之策”的无列目录模型。
	if a.cfg.Rdcli.RelayURL != "" {
		go a.startFileInboxAuto(sessionID, true)
	}
	defer a.rdcli.stopViewerIfCurrent(code, viewer)
	// 会话彻底结束（受助机停止共享 / 链路死亡且重连失败 / 本端断开）时，
	// 主动通知前端并关闭 WS——否则独立窗口会一直"无状态"地挂在那。
	// CtrlSessionEnd 能让结束在百毫秒内干净发生，不必等 keyexchange 60s 超时。
	go func() {
		<-viewer.Done()
		// 结束原因取会话记录的第一条致命原因（受助机主动停止 / 重连超时失联 /
		// 重连失败），让前端能区分"对方正常停止"与"对方失联"，而不是笼统一句话。
		reason := viewer.EndReason()
		if reason == "" {
			reason = "受控机已停止共享或连接已断开"
		}
		_ = sink.json(map[string]any{
			"type":   "ended",
			"reason": reason,
		})
		_ = conn.Close()
	}()
	ch := a.rdcli.Channel(code)
	_ = sink.json(map[string]any{
		"type": "ready", "inject_supported": inject.Supported(),
		"inject_reason": inject.Reason(), "inject_note": inject.Note(),
		"channel": ch.Kind, "channel_label": ch.Label, "channel_reason": ch.Reason,
	})

	// 浏览器 → 操作员侧：键鼠输入 / 对话 / 请求关键帧
	for {
		mt, data, e := conn.ReadMessage()
		if e != nil {
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			ToClipboard bool   `json:"to_clipboard"`
			W           int    `json:"w"`
			H           int    `json:"h"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "input":
			var in proto.Input
			if json.Unmarshal(data, &in) != nil {
				continue
			}
			if err := viewer.SendInput(&in); err != nil {
				// 写失败即通道异常，readLoop 退出后页面会重连；这里必须留痕，
				// 否则“键鼠失灵”时查不到输入是从操作员侧就没发出去。
				log.Printf("[rdcli] 输入事件发送失败（通道异常），关闭操作员通道: %v", err)
				return
			}
		case "chat":
			if strings.TrimSpace(msg.Text) == "" {
				continue
			}
			if err := viewer.SendChat(msg.Text, msg.ToClipboard); err != nil {
				return
			}
			_ = sink.json(map[string]any{
				"type": "chat", "from": "viewer", "text": msg.Text,
				"to_clipboard": msg.ToClipboard, "ts": time.Now().UnixMilli(), "self": true,
			})
		case "keyframe":
			_ = viewer.RequestKeyframe()
		case "resize":
			// 操作员画布尺寸上报：受助机据此自适应缩放输出分辨率。
			_ = viewer.SendResize(msg.W, msg.H)
		}
	}
}

// handleViewerReconnect 操作员手动触发重连（前端「手动重连」按钮）。
//
// 当画面卡死但连接尚未被自动判死时，操作员可主动强制重连，不必苦等自动超时
// （最长约 1 分钟）。后端找到对应会话后调用 ViewerSession.Reconnect()——它与
// recvLoop 读错误触发的自动重连走同一 relink 路径（重新配对 → 重协商密钥 → 重拨中继）。
// 请求体：{machine_code, session_id}
func (a *App) handleViewerReconnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MachineCode string `json:"machine_code"`
		SessionID   string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MachineCode == "" || req.SessionID == "" {
		httpError(w, http.StatusBadRequest, "参数缺失（需要 machine_code 与 session_id）")
		return
	}
	code := sessionKey(req.MachineCode, req.SessionID)
	v := a.rdcli.getViewer(code)
	if v == nil {
		httpError(w, http.StatusNotFound, "没有正在进行的操作员会话（可能尚未连接或已结束）")
		return
	}
	v.Reconnect()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "已触发重连"})
}

// handleHostEventsWS 受助机端事件通道：接收操作员对话，并周期性推送自适应码率档位
// 与链路指标（画质自动升降要能被用户看见，否则会误判成“卡了”）。
// query: ?machine_code=XXXX
func (a *App) handleHostEventsWS(w http.ResponseWriter, r *http.Request) {
	machineCode := r.URL.Query().Get("machine_code")
	if machineCode == "" {
		httpError(w, http.StatusBadRequest, "缺少 machine_code")
		return
	}
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	sink := newWSSink(conn)
	if !a.rdcli.attachHostSink(machineCode, sink) {
		_ = sink.json(map[string]any{"type": "error", "msg": "该机器码没有正在共享的会话"})
		return
	}
	defer a.rdcli.detachHostSink(machineCode, sink)

	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				tel := a.rdcli.telemetry(machineCode)
				ch := a.rdcli.Channel(machineCode)
				if err := sink.json(map[string]any{
					"type": "status", "role": "host",
					"fps": tel.Rate.FPS, "quality": tel.Rate.Quality, "scale": tel.Rate.Scale,
					"latency_ms": tel.LatencyMS, "kbps": tel.Kbps,
					"backlog": tel.BacklogB, "encode_ms": tel.EncodeMS, "level": tel.Level,
					"inject_supported": inject.Supported(),
					// 通道：用户看到"卡"时第一件要知道的事就是"现在走的是哪条路"
					"channel": ch.Kind, "channel_label": ch.Label, "channel_reason": ch.Reason,
					// 编码与流畅度：画质降档必须能被看见，否则会误判成"软件坏了"
					"codec": tel.Codec, "hw_enc": tel.HWEnc,
					"smooth_score": tel.Smooth.Score, "smooth_level": string(tel.Smooth.Level),
					"smooth_reason": tel.Smooth.Reason,
				}); err != nil {
					return
				}
			}
		}
	}()

	for {
		_, data, e := conn.ReadMessage()
		if e != nil {
			return
		}
		var msg struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			ToClipboard bool   `json:"to_clipboard"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Type != "chat" || strings.TrimSpace(msg.Text) == "" {
			continue
		}
		if err := a.rdcli.hostChat(machineCode, msg.Text, msg.ToClipboard); err != nil {
			return
		}
		_ = sink.json(map[string]any{
			"type": "chat", "from": "host", "text": msg.Text,
			"to_clipboard": msg.ToClipboard, "ts": time.Now().UnixMilli(), "self": true,
		})
	}
}
