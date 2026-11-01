// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"open123go/internal/netx"
)

// ErrAuthMismatch 服务端拒绝了本端凭据（未携带、无效或不匹配）。
//
// 单独定义成哨兵错误，是为了让上层（探活接口、UI）把“凭据不对”与“网络不可达”
// 分开——两者的排查方向完全不同：前者改配置，后者查防火墙。
// 服务端 401 响应体现在会附具体原因（账户令牌无效/凭据被吊销/口令不匹配…），
// 客户端解析后会以「哨兵文案：具体原因」的形式呈现。
var ErrAuthMismatch = errors.New("鉴权未通过：服务端拒绝了本端凭据（未携带、无效或不匹配）")

// ErrVerifyUnsupported 对端 hbbs 没有 /api/verify 端点（旧版本服务端）。
//
// 调用方应据此回退到只探 /api/health，并如实告知“只能确认服务在，无法确认口令”。
var ErrVerifyUnsupported = errors.New("服务端不支持 /api/verify（旧版本）")

// ErrNotSignalService 应答**不是** 123go 信令服务发出的。
//
// 必须靠响应体而不是状态码来判断：云主机 443 常已被别的站点占用，若信令地址
// 填成裸域名（https://example.com）而漏掉 nginx 里配的路径前缀，请求就会打到
// 那个站点上——它可能恰好也有 /api/verify 或 /api/health 并返回 200，
// 只看状态码会给出一盏**假绿灯**。本服务的这两个端点必定回带 auth_required 字段。
var ErrNotSignalService = errors.New("该地址返回的不是 123go 信令服务（响应缺少 auth_required 字段）")

// ErrWaitTimeout 信令侧的「等待对端超时」（/api/keyexchange、/api/candidate 在对端未到达时回 408）。
//
// 它与「注册 / 鉴权失败」完全无关——纯粹是两端的连接时序没对上（操作员还没输入会话码、
// 或网络不通导致对端没连上来）。把它从笼统的「hbbs 返回 408」里单独拎出来，
// 是为了让上层（受助机 / UI）给出「让操作员在 X 秒内输入会话码」这种可操作提示，
// 而不是误导用户去查注册 / 防火墙。
var ErrWaitTimeout = errors.New("等待对端连接超时：操作员可能尚未输入会话码或网络不通")

// WaitPeerTimeout 信令侧**单次**长轮询等待对端完成公钥/候选交换的时长。
//
// ⚠️ fix51：从 60s 收紧到 25s。两个原因：
//  1. 生产部署经 nginx 反代（proxy_read_timeout 默认 60s），单次长轮询等满 60s
//     正好顶着网关读超时的边，偶发被 nginx 掐成 504 Gateway Time-out（用户实测：
//     「公钥交换失败: hbbs 返回 504」）。25s 留足一倍以上缓冲，网关不再误杀。
//  2. 单轮等待时长不再决定配对窗口——受助机首连按 PairWindow 多轮循环重试
//     （见 host.Start），总窗口仍是宣称的 10 分钟。
const WaitPeerTimeout = 25 * time.Second

// PairWindow 受助机首连的**总配对窗口**：受助机点「开始共享」后，会话 ID 在这么长
// 时间内有效（与远程协助页「临时（10分钟内有效，用后作废）」的宣称一致）。
// 实现上由 host.Start 多轮 ExchangeKey 循环达成（每轮 WaitPeerTimeout），
// 而不是一次长轮询等满 10 分钟——那会被网关读超时掐断。
const PairWindow = 10 * time.Minute

// ErrGatewayTimeout 信令本轮请求未得到应答——可能是网关掐断（502/503/504），
// 也可能是客户端侧超时（旧版 relay 长轮询握住 60s、新版客户端只等 35s）或连接中断。
//
// 对配对端点（keyexchange/candidate）而言，这些情况的语义都是「这一轮没等到对端」，
// 上层应重试而非判死。单独成错便于上层把「网络/时序未对上」与真正的服务端故障、
// 鉴权失败区分开（fix52 起也涵盖客户端侧超时）。
var ErrGatewayTimeout = errors.New("信令本轮未得到应答：网关掐断（504/502）或客户端等待超时/连接中断")

// ErrRateLimited 服务端配对频控触发（HTTP 429）。
//
// 单独成哨兵，让上层（受助机首连 / UI）能 errors.Is 识别「被限流」，给出
// 「稍后重试，还需等待 N 秒」的可操作提示，并在封禁期内禁用「开始共享」按钮做倒计时——
// 避免用户反复连点把封禁越烧越长（fix53）。带 Retry-After 的具体秒数见 *RateLimitedError。
var ErrRateLimited = errors.New("配对请求过于频繁，已被服务端临时限流")

// RateLimitedError 包装 429 响应：携带服务端返回的 Retry-After（秒）与原因文本。
// 客户端据此渲染倒计时；RetryAfter 默认 300（服务端 denyRateLimit 兜底 5 分钟）。
type RateLimitedError struct {
	RetryAfter int    // 还需等待的秒数
	Reason     string // 服务端返回的中文原因（可为空）
}

func (e *RateLimitedError) Error() string {
	reason := strings.TrimSpace(e.Reason)
	if reason != "" {
		return fmt.Sprintf("%s（请 %d 秒后重试）", reason, e.RetryAfter)
	}
	return fmt.Sprintf("%s（请 %d 秒后重试）", ErrRateLimited, e.RetryAfter)
}

// Unwrap 让 errors.Is(err, ErrRateLimited) 命中。
func (e *RateLimitedError) Unwrap() error { return ErrRateLimited }

// candidateHub 维护按 token 配对的两方候选地址交换（用于 P2P 打洞前的互通）。
type candidateHub struct {
	mu      sync.Mutex
	pending map[string]*candWait
}

// candWait 一次配对等待：首到者写好自己的候选列表(my)后阻塞等次到者；次到者取走
// my、写入自己的候选列表(peer)并关闭 done 唤醒首到者。用结构体字段而非单通道传值，
// 彻底避免“单通道两读竞争导致读回自己值”的死锁。
type candWait struct {
	my   []net.UDPAddr
	peer []net.UDPAddr
	done chan struct{}
	// paired 同 keyWait.paired：ctx 取消路径防「second 恰好完成配对却被清场」。
	paired bool
}

func newCandidateHub() *candidateHub { return &candidateHub{pending: map[string]*candWait{}} }

// exchange 两方各调用一次完成候选列表互换（多候选：反射地址 + 本地接口地址）。
// ctx 感知理由同 keyHub.exchange（fix52：first 被掐断立即清场，防配对错位）。
func (h *candidateHub) exchange(ctx context.Context, token string, mine []net.UDPAddr) ([]net.UDPAddr, error) {
	h.mu.Lock()
	w, ok := h.pending[token]
	if !ok {
		// 首到者：登记自己的地址并阻塞等待
		w = &candWait{my: mine, done: make(chan struct{})}
		h.pending[token] = w
		h.mu.Unlock()
		select {
		case <-w.done:
			return w.peer, nil
		case <-ctx.Done():
			h.mu.Lock()
			if w.paired {
				h.mu.Unlock()
				return w.peer, nil
			}
			delete(h.pending, token)
			h.mu.Unlock()
			return nil, ctx.Err()
		case <-time.After(WaitPeerTimeout):
			h.mu.Lock()
			if w.paired {
				h.mu.Unlock()
				return w.peer, nil
			}
			delete(h.pending, token)
			h.mu.Unlock()
			return nil, ErrWaitTimeout
		}
	}
	// 次到者：取走首到者地址，写入自己地址并唤醒
	delete(h.pending, token)
	peer := w.my
	w.peer = mine
	w.paired = true
	close(w.done)
	h.mu.Unlock()
	return peer, nil
}

// keyHub 维护按会话码配对的两方公钥交换（host/viewer 互取对端 NaCl 公钥）。
type keyHub struct {
	mu      sync.Mutex
	pending map[string]*keyWait
}

// keyWait 同 candWait，用于公钥互换。
type keyWait struct {
	my   []byte
	peer []byte
	done chan struct{}
	// paired 配对是否已完成（second 已写入 peer 并关闭 done）。ctx 取消路径
	// 必须在锁内检查它：second 恰好完成配对时 first 不能再当作「被取消」清场，
	// 否则 second 拿到公钥继续走、first 却重新登记——两端从此错位（fix52）。
	paired bool
}

func newKeyHub() *keyHub { return &keyHub{pending: map[string]*keyWait{}} }

// exchange 两方各调用一次完成 NaCl 公钥互换（端到端加密会话需要双方公钥）。
//
// fix52：增加 ctx 感知。此前 first（受助机长轮询）的 HTTP 请求被客户端掐断
// （网络中断 / 客户端超时 < 服务端等待窗）时，handler 不会返回，登记条目要
// 等满 WaitPeerTimeout 才被超时分支清掉——期间 second（操作员）到达会立刻
// 「配对成功」拿走公钥，而 first 的请求早已不在，下一轮重新登记也永远等不到
// second 回头，配对从根上错位。ctx 取消后立即清场（并确认未与 second 撞车），
// 让 second 下一轮重试与 first 的新登记真正会合。
func (h *keyHub) exchange(ctx context.Context, code string, my []byte) ([]byte, error) {
	h.mu.Lock()
	w, ok := h.pending[code]
	if !ok {
		w = &keyWait{my: my, done: make(chan struct{})}
		h.pending[code] = w
		h.mu.Unlock()
		select {
		case <-w.done:
			return w.peer, nil
		case <-ctx.Done():
			h.mu.Lock()
			if w.paired {
				// second 恰在本轮取消瞬间完成配对：配对已成立，按成功返回，
				// 不清场、不报错（fix52 竞态收口）。
				h.mu.Unlock()
				return w.peer, nil
			}
			delete(h.pending, code)
			h.mu.Unlock()
			return nil, ctx.Err()
		case <-time.After(WaitPeerTimeout):
			h.mu.Lock()
			if w.paired {
				h.mu.Unlock()
				return w.peer, nil
			}
			delete(h.pending, code)
			h.mu.Unlock()
			return nil, ErrWaitTimeout
		}
	}
	delete(h.pending, code)
	peer := w.my
	w.peer = my
	w.paired = true
	close(w.done)
	h.mu.Unlock()
	return peer, nil
}

// Service 组合信令（hbbs）+ 候选交换 + 公钥交换 + HTTP 暴露。
type Service struct {
	*Server
	hub      *candidateHub
	keys     *keyHub
	auth     string
	relayURL string

	// 配对频控：按来源 IP 与机器码双层限流，防信令端点被海量配对请求打爆
	// （猜解会话码 / 暴力枚举机器码 / 单纯 DoS）。详见 ratelimit.go。
	//   - ipLimit：同一 IP 一分钟最多 1000 次配对请求，超限封禁 5 分钟。
	//   - mcLimit：同一机器码一小时最多 120 次「会话建立 / 配对」（create / pair），
	//     属「一次性建立」类，频率天然低，阈值收紧。
	//   - mcWaitLimit：同一机器码一小时最多 1000 次「等待对端」轮询（keyexchange /
	//     candidate）。受助机首连按 PairWindow 多轮循环（pairWaitRounds≈24 轮，
	//     每轮 1 次 keyexchange），一次失败共享就打 ~25 次；用户重试几次即逼近旧
	//     mcLimit 的 120 上限 → 误封（fix53）。这类轮询端点不建会话、不产生副作用，
	//     单独放宽阈值，把真正的限流压力留给「建立类」端点。
	ipLimit    *rateLimiter
	mcLimit    *rateLimiter
	mcWaitLimit *rateLimiter

	// policy 决定"要不要鉴权、接受哪种凭证"。NewService 会按 auth 初始化成
	// 历史语义（auth 为空即完全开放），装配方可用 SetAuthPolicy 覆盖。
	policy AuthPolicy
}

// NewService 构造一个可被 HTTP 暴露的信令服务。
func NewService(relayAddr string, stun []string, auth, relayURL string) *Service {
	svc := &Service{
		Server: NewWithStun(relayAddr, stun), hub: newCandidateHub(), keys: newKeyHub(),
		auth: auth, relayURL: relayURL,
		// 历史语义：口令为空＝完全开放。启用设备凭据必须走 SetAuthPolicy，
		// 不能靠"顺手把 auth 设成非空"来暗示，否则配置含义会变得不可预测。
		policy: AuthPolicy{RequireAuth: auth != "", SharedSecret: auth},
	}
	// 配对频控默认值（可按部署需要调整，见 SetRateLimits / 服务端 rate_limit 配置段）。
	svc.SetRateLimits(DefaultRateLimitConfig())
	return svc
}

// RateLimitConfig 配对频控三层桶的阈值（窗口 / 上限 / 封禁时长）。
//
// 三层各自独立计数：
//   - IP*：来源 IP 维度（防单 IP 狂刷，best-effort，X-Forwarded-For 可被伪造）。
//   - MCPair*：机器码维度「建立类」端点（/api/session/create、/api/pair）。
//   - MCWait*：机器码维度「等待对端」轮询端点（/api/keyexchange、/api/candidate）。
//
// 把轮询端点单列，是为了不把受助机首连的多轮循环（pairWaitRounds≈24 轮）计入
// 「建立类」的严格额度——否则一次失败共享 ≈25 次请求就能把 120/小时额度打满，
// 用户重试几次即被误封 5 分钟（fix53）。
type RateLimitConfig struct {
	IPWindow time.Duration
	IPMax    int
	IPBlock  time.Duration

	MCPairWindow time.Duration
	MCPairMax    int
	MCPairBlock  time.Duration

	MCWaitWindow time.Duration
	MCWaitMax    int
	MCWaitBlock  time.Duration
}

// DefaultRateLimitConfig 返回出厂默认阈值（生产环境验证过的起步值）。
//
//	机器码-建立类：1 小时 120 次（约每 30 秒一次建立会话，足够正常长期使用），
//	机器码-等待类：1 小时 1000 次（约等于每分钟 16 次 keyexchange，覆盖多轮重试与
//	              多个操作员先后接入，仍能在单机器码维度挡住纯 DoS）。
func DefaultRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{
		IPWindow: time.Minute, IPMax: 1000, IPBlock: 5 * time.Minute,
		MCPairWindow: time.Hour, MCPairMax: 120, MCPairBlock: 5 * time.Minute,
		MCWaitWindow: time.Hour, MCWaitMax: 1000, MCWaitBlock: 5 * time.Minute,
	}
}

// SetRateLimits 覆盖配对频控阈值（运维可按服务端负载 / 部署需要调整）。
// 调用后新建三层桶并替换；旧桶的封禁/计数状态不迁移（阈值调整属低频运维动作，
// 切换瞬间清空计数可接受）。
func (s *Service) SetRateLimits(cfg RateLimitConfig) {
	s.ipLimit = newRateLimiter(cfg.IPWindow, cfg.IPMax, cfg.IPBlock)
	s.mcLimit = newRateLimiter(cfg.MCPairWindow, cfg.MCPairMax, cfg.MCPairBlock)
	s.mcWaitLimit = newRateLimiter(cfg.MCWaitWindow, cfg.MCWaitMax, cfg.MCWaitBlock)
}

// SetAuthPolicy 覆盖鉴权策略（同时决定是否暴露注册端点）。
func (s *Service) SetAuthPolicy(p AuthPolicy) { s.policy = p }

// AuthPolicy 返回当前鉴权策略（供装配方/测试断言）。
func (s *Service) CurrentAuthPolicy() AuthPolicy { return s.policy }

// CredStore 返回凭据存储（未启用时为 nil）。
func (s *Service) CredStore() *CredStore { return s.policy.Creds }

// authRequired 服务端是否要求鉴权。
//
// 这个值会出现在 /api/health 与 /api/verify 的响应里，客户端靠它判断
// "应答是不是本服务"（见 ErrNotSignalService）。所以**启用凭据后必须为 true**，
// 否则老客户端会把我们的应答误判成"同域名上别的站点"而报红。
func (s *Service) authRequired() bool { return s.policy.RequireAuth }

// ExchangeCandidate 进程内候选地址交换（供 session 的 inprocSignal 复用）。
func (s *Service) ExchangeCandidate(token string, mine []net.UDPAddr) ([]net.UDPAddr, error) {
	return s.hub.exchange(context.Background(), token, mine)
}

// ExchangeCandidateCtx 带 ctx 的候选交换（HTTP handler 传入请求 ctx，客户端断开即时清场）。
func (s *Service) ExchangeCandidateCtx(ctx context.Context, token string, mine []net.UDPAddr) ([]net.UDPAddr, error) {
	return s.hub.exchange(ctx, token, mine)
}

// ExchangeKey 进程内公钥交换（host/viewer 互取对端公钥）。
func (s *Service) ExchangeKey(code string, my []byte) ([]byte, error) {
	return s.keys.exchange(context.Background(), code, my)
}

// ExchangeKeyCtx 带 ctx 的公钥交换（HTTP handler 传入请求 ctx，客户端断开即时清场）。
func (s *Service) ExchangeKeyCtx(ctx context.Context, code string, my []byte) ([]byte, error) {
	return s.keys.exchange(ctx, code, my)
}

// ---- HTTP API ----

type sessionCreateReq struct {
	MachineCode string `json:"machine_code"`
	SessionID   string `json:"session_id"`
	PubKey      string `json:"pubkey"` // hex
}
type sessionRevokeReq struct {
	MachineCode string `json:"machine_code"`
	SessionID   string `json:"session_id"`
}
type pairReq struct {
	MachineCode string `json:"machine_code"`
	SessionID   string `json:"session_id"`
}
type candidateReq struct {
	Token string `json:"token"`
	Addr  string `json:"addr"` // ip:port
}
type candidateResp struct {
	Peer string `json:"peer"` // ip:port
}
type keyReq struct {
	Token  string `json:"token"` // 会话 ID（同时是中继配对令牌）
	PubKey string `json:"pubkey"` // hex
}
type keyResp struct {
	Peer string `json:"peer"` // hex
}

// checkAuth 按当前策略校验请求头里的凭据（账户 JWT / 设备凭据 / 共享口令），
// nil 表示放行；非 nil 即被拒的具体原因（账户令牌无效 / 凭据被吊销 / 口令不匹配…）。
//
// 只认 `Authorization: Bearer <cred>`。各 handler 虽然也会解析 body 里的
// auth 字段（兼容早期客户端），但这里刻意不据此放行：请求体只能读一次，
// 让鉴权把它消费掉，后面的 handler 就取不到参数了。
func (s *Service) checkAuth(r *http.Request) error {
	return s.policy.Authenticate(credentialOf(r))
}

// denyAuth 输出 401 + 带具体原因的 JSON。
//
// 历史上这里只回一行纯文本 "unauthorized"，客户端只能笼统报「共享口令不正确」——
// 而真实的拒绝原因（账户令牌无效、jwt_secret 不一致、凭据被吊销、口令写错…）
// 处置方式完全不同，必须在响应体里如实下发，让客户端提示直达病灶。
func denyAuth(w http.ResponseWriter, err error) {
	writeJSONStatus(w, http.StatusUnauthorized, map[string]any{
		"ok": false, "auth_required": true, "error": err.Error(),
	})
}

// denyRateLimit 输出配对频控拒绝（429 + Retry-After + 中文原因）。
//
// 频控独立于鉴权：在 checkAuth 之前执行，未带凭据的狂刷同样受限。retryAfter 为
// 还需等待的封禁时长；客户端可据此提示“稍后重试”，而非不明所以地反复失败。
func denyRateLimit(w http.ResponseWriter, retryAfter time.Duration, reason string) {
	secs := int(retryAfter.Seconds())
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
	writeJSONStatus(w, http.StatusTooManyRequests, map[string]any{
		"ok":          false,
		"rate_limited": true,
		"retry_after":  secs,
		"error":        reason,
	})
}

// guardIP 配对类端点的「来源 IP」频控闸门（独立于鉴权，在 checkAuth 之前调用）。
// 返回 false 表示已被限流（已写出 429 响应），调用方应直接 return。
func (s *Service) guardIP(w http.ResponseWriter, r *http.Request) bool {
	if ok, wait := s.ipLimit.allow(clientIP(r), time.Now()); !ok {
		denyRateLimit(w, wait, "同一 IP 配对请求过于频繁，已临时禁用 5 分钟，请稍后重试")
		return false
	}
	return true
}

// guardMachine 配对类「建立端点」(/api/session/create、/api/pair) 的「机器码」频控闸门。
// machineCode 为空时直接放行（如请求体尚未解析）。返回 false 表示已限流。
func (s *Service) guardMachine(w http.ResponseWriter, r *http.Request, machineCode string) bool {
	if machineCode == "" {
		return true
	}
	if ok, wait := s.mcLimit.allow(machineCode, time.Now()); !ok {
		denyRateLimit(w, wait, "该机器码配对过于频繁，已临时禁用 5 分钟，请稍后重试")
		return false
	}
	return true
}

// guardMachineWait 「等待对端」轮询端点（/api/keyexchange、/api/candidate）的「机器码」闸门。
//
// 这两类端点由受助机首连的多轮循环高频触发（pairWaitRounds≈24 轮，每轮 1 次
// keyexchange），且每次命中只做一次「阻塞等操作员」、无任何副作用，不应计入
// 「建立类」的严格额度——否则正常重试几次就被 120/小时 误封（fix53）。
// 因此走独立、宽松的 mcWaitLimit 桶；仍保留封禁作为兜底，纯 DoS 也会被拦下。
func (s *Service) guardMachineWait(w http.ResponseWriter, r *http.Request, machineCode string) bool {
	if machineCode == "" {
		return true
	}
	if ok, wait := s.mcWaitLimit.allow(machineCode, time.Now()); !ok {
		denyRateLimit(w, wait, "该机器码配对轮询过于频繁，已临时禁用 5 分钟，请稍后重试")
		return false
	}
	return true
}

// credentialOf 从 Authorization 头取出凭据（支持 "Bearer <cred>"，也接受裸值）。
func credentialOf(r *http.Request) string {
	const prefix = "Bearer "
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return h
}

// Handler 返回信令 HTTP 处理器（健康检查/鉴权校验/注册/配对/候选交换）。
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	// /api/health 刻意**不鉴权**：存活探测与负载均衡要能打它，加了口令反而麻烦。
	// 代价是它只能证明“服务在”，证明不了“口令对”——要验口令请用 /api/verify。
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "auth_required": s.authRequired()})
	})
	// /api/verify 是唯一会真正校验凭据的探测端点。
	//
	// 客户端探活必须打它，否则服务端设了 -auth 而本机口令写错时，界面会显示一个
	// 误导性的绿灯，直到真正开会话才在 /api/register 上 401，排查成本很高。
	mux.HandleFunc("/api/verify", func(w http.ResponseWriter, r *http.Request) {
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "auth_required": s.authRequired()})
	})
	mux.HandleFunc("/api/session/create", func(w http.ResponseWriter, r *http.Request) {
		if !s.guardIP(w, r) {
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q sessionCreateReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !s.guardMachine(w, r, q.MachineCode) {
			return
		}
		pk, err := decodeHex(q.PubKey)
		if err != nil || len(pk) != 32 {
			http.Error(w, "pubkey 必须为 32 字节 hex", http.StatusBadRequest)
			return
		}
		if err := s.CreateSession(q.MachineCode, q.SessionID, pk); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "relay_addr": s.relayURL, "token": q.SessionID})
	})
	mux.HandleFunc("/api/session/revoke", func(w http.ResponseWriter, r *http.Request) {
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q sessionRevokeReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.RevokeSession(q.MachineCode, q.SessionID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/pair", func(w http.ResponseWriter, r *http.Request) {
		if !s.guardIP(w, r) {
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q pairReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !s.guardMachine(w, r, q.MachineCode) {
			return
		}
		res, err := s.Pair(q.MachineCode, q.SessionID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{
			"token":      res.Token,
			"relay_addr": res.RelayAddr,
			"stun":       res.Stun,
			"pubkey":     encodeHex(res.PubKey),
		})
	})
	mux.HandleFunc("/api/candidate", func(w http.ResponseWriter, r *http.Request) {
		if !s.guardIP(w, r) {
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q candidateReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Addr 兼容两种形态：单个 "ip:port" 或分号分隔的多个（多候选打洞）。
		var addrs []net.UDPAddr
		for _, part := range strings.Split(q.Addr, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			ua, err := net.ResolveUDPAddr("udp", part)
			if err != nil {
				http.Error(w, "addr 非法", http.StatusBadRequest)
				return
			}
			addrs = append(addrs, *ua)
		}
		if len(addrs) == 0 {
			http.Error(w, "addr 非法", http.StatusBadRequest)
			return
		}
		if !s.guardMachineWait(w, r, s.machineOfSession(q.Token)) {
			return
		}
		peer, err := s.hub.exchange(r.Context(), q.Token, addrs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		parts := make([]string, 0, len(peer))
		for i := range peer {
			parts = append(parts, peer[i].String())
		}
		writeJSON(w, candidateResp{Peer: strings.Join(parts, ";")})
	})
	mux.HandleFunc("/api/keyexchange", func(w http.ResponseWriter, r *http.Request) {
		if !s.guardIP(w, r) {
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q keyReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pk, err := decodeHex(q.PubKey)
		if err != nil || len(pk) != 32 {
			http.Error(w, "pubkey 必须为 32 字节 hex", http.StatusBadRequest)
			return
		}
		if !s.guardMachineWait(w, r, s.machineOfSession(q.Token)) {
			return
		}
		peer, err := s.ExchangeKeyCtx(r.Context(), q.Token, pk)
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		writeJSON(w, keyResp{Peer: encodeHex(peer)})
	})

	// ---- 设备凭据：注册与管理 ----
	s.registerEnrollRoutes(mux)
	return mux
}

// registerEnrollRoutes 注册「设备凭据」相关端点。
//
// 两类注册入口，门槛不同：
//   - /api/enroll/self  共享口令自助注册：**需鉴权**（持有效共享口令或已激活凭据）。
//     管理员只把共享口令分发到各客户端一次，客户端首次使用时自助换取凭据，无需发卡 / 重启。
//   - /api/enroll       一次性注册码注册：**不鉴权**——open 模式（无共享口令）下用，
//     安全押在「注册码一次性 + 80 位熵 + 只出现在服务端日志」。
//
// 管理端点（均**需鉴权**）：
//   - /api/enroll/issue          重签注册码（加设备用）。
//   - /api/credentials           列出已激活设备。
//   - /api/credentials/revoke    吊销某台设备（丢了/换机/离职）。
func (s *Service) registerEnrollRoutes(mux *http.ServeMux) {
	// 自助注册：用共享口令换取本机设备凭据（"每个客户端自己生成 ID 拿凭据"的入口）。
	// 与 /api/enroll 的区别只是门槛——这里要求已经持有有效凭据（共享口令或已激活凭据），
	// 因此管理员不必为每台新设备签发一次性注册码。
	mux.HandleFunc("/api/enroll/self", func(w http.ResponseWriter, r *http.Request) {
		if s.policy.Creds == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": ErrEnrollDisabled.Error()})
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q struct {
			DeviceID string `json:"device_id"`
			Name     string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cred, meta, err := s.policy.Creds.Mint(q.DeviceID, q.Name)
		if err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ok":            true,
			"credential":    cred,
			"credential_id": meta.ID,
			"device_id":     meta.DeviceID,
		})
	})

	mux.HandleFunc("/api/enroll", func(w http.ResponseWriter, r *http.Request) {
		if s.policy.Creds == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": ErrEnrollDisabled.Error()})
			return
		}
		var q struct {
			Code     string `json:"code"`
			DeviceID string `json:"device_id"`
			Name     string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cred, meta, err := s.policy.Creds.Issue(q.Code, q.DeviceID, q.Name)
		if err != nil {
			// 401 而不是 403：语义是"凭证不对"，客户端据此提示"去服务端取最新注册码"。
			writeJSONStatus(w, http.StatusUnauthorized, map[string]any{
				"ok": false, "error": err.Error(),
				// 刻意不回带"还剩几次""码是否正确前缀"之类的信息，避免把码变成可探测的。
			})
			return
		}
		writeJSON(w, map[string]any{
			"ok":            true,
			"credential":    cred,
			"credential_id": meta.ID,
			"device_id":     meta.DeviceID,
		})
	})

	mux.HandleFunc("/api/enroll/issue", func(w http.ResponseWriter, r *http.Request) {
		if s.policy.Creds == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": ErrEnrollDisabled.Error()})
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		code, fresh, err := s.policy.Creds.EnsureEnrollCode("", 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{
			"ok": true, "code": code, "fresh": fresh,
			"note": "该码只能使用一次，换到凭据后立即作废；请通过安全渠道交给使用者。",
		})
	})

	mux.HandleFunc("/api/credentials", func(w http.ResponseWriter, r *http.Request) {
		if s.policy.Creds == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": ErrEnrollDisabled.Error()})
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		writeJSON(w, map[string]any{
			"ok":          true,
			"credentials": s.policy.Creds.List(),
			"enroll_open": s.policy.Creds.EnrollCodeValid(),
		})
	})

	mux.HandleFunc("/api/credentials/revoke", func(w http.ResponseWriter, r *http.Request) {
		if s.policy.Creds == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": ErrEnrollDisabled.Error()})
			return
		}
		if err := s.checkAuth(r); err != nil {
			denyAuth(w, err)
			return
		}
		var q struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.policy.Creds.Revoke(strings.TrimSpace(q.ID)); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONStatus 同 writeJSON，但带显式状态码。
// 用 JSON 而非 http.Error，是为了让客户端能拿到结构化的 auth_required/error，
// 而不是一段纯文本导致解析失败。
func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func encodeHex(b []byte) string {
	const hexd = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2] = hexd[c>>4]
		out[i*2+1] = hexd[c&0x0f]
	}
	return string(out)
}
func decodeHex(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("hex 长度需为偶数")
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		var hi, lo byte
		if _, err := fmt.Sscanf(s[i*2:i*2+2], "%02x", &hi); err != nil {
			return nil, err
		}
		_ = lo
		out[i] = hi
	}
	return out, nil
}

// ---- HTTP 客户端（供 123go 进程内/跨机调用 hbbs） ----

// Client 是 hbbs 的 HTTP 客户端。
type Client struct {
	BaseURL string
	Auth    string
	HTTP    *http.Client
}

// NewClient 构造客户端。
//
// ⚠️ 超时固定 70s，必须超过「任何已知服务端」的 WaitPeerTimeout：
//   - 旧版 relay（早期线上版本）：WaitPeerTimeout=60s，长轮询握住 60s 才回 408。
//   - 新版 relay（fix51）：WaitPeerTimeout=25s，更早回 408，更快走重试。
//
// 若把超时设成紧跟新版服务端的 35s，连上旧版 60s 服务端就会在 35s 触发
// 「Client.Timeout exceeded while awaiting headers」（这正是用户实测的「不到 1 分钟就失败」），
// 且裸超时错误不会被上层当成瞬态重试（fix52 已把此类超时映射进 ErrGatewayTimeout 兜底，
// 但把超时设大仍是正解：让服务端先回 408，配对时序干净，不依赖客户端超时重试）。
func NewClient(baseURL, auth string) *Client {
	return &Client{BaseURL: baseURL, Auth: auth, HTTP: netx.NewClient(70 * time.Second)}
}

// isRoundAborted 判断错误是否为「本轮请求没拿到应答」：客户端 HTTP 超时
// （net.Error.Timeout）或 ctx 被取消（context.DeadlineExceeded / Canceled）。
// 这些情况对信令配对端点等价于网关掐断，应重试而非判死（fix52）。
func isRoundAborted(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// authErrFromResp 把 401 响应转成带具体原因的 ErrAuthMismatch。
//
// 服务端会在 JSON body 的 error 字段里给出**具体拒绝原因**（账户令牌无效、
// jwt_secret 不一致、设备凭据被吊销、共享口令不匹配…），能解析就附在错误里——
// 否则客户端只能笼统报「口令不对」，把用户引向完全错误的排查方向。
func authErrFromResp(r *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	if raw, err := io.ReadAll(io.LimitReader(r.Body, 4096)); err == nil {
		_ = json.Unmarshal(raw, &body)
	}
	if reason := strings.TrimSpace(body.Error); reason != "" {
		return fmt.Errorf("%w：%s", ErrAuthMismatch, reason)
	}
	return ErrAuthMismatch
}

// respReason 从错误响应里提取人类可读原因：优先 JSON 的 error 字段，
// 回退到 http.Error 写出的纯文本正文（去掉换行）。取不出来返回空串。
func respReason(r *http.Response) string {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		return ""
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && strings.TrimSpace(body.Error) != "" {
		return strings.TrimSpace(body.Error)
	}
	return strings.TrimSpace(string(raw))
}

func (c *Client) do(path string, req, resp any) error {
	return c.doCtx(context.Background(), path, req, resp)
}

// doCtx 同 do，但请求绑定 ctx：ctx 取消即中止本次请求，服务端（keyHub/candidateHub）
// 随之收到请求 ctx 结束并**立刻清场**本轮登记。
//
// 为什么必须能中止：公钥交换是「一次性配对」——先到者在服务端登记自己的公钥并阻塞等待。
// 若发起方（受助机停止共享 / 操作员关窗口）在途请求不能被中止，服务端会残留一条
// 「等待配对」条目最多 WaitPeerTimeout；这段时间内**任何**后到的对端都会与这条幽灵
// 记录配成对：新的受助机会拿到旧实例的公钥、新操作员会与已停止的对端"配对成功"，
// 结果是「受助端显示共享中，但操作员怎么都连不上」「重新共享有时失灵」。
func (c *Client) doCtx(ctx context.Context, path string, req, resp any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.Auth != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	r, err := c.HTTP.Do(httpReq)
	if err != nil {
		// fix52：客户端侧超时（HTTP Client 超时先于服务端响应头——典型是
		// 旧版 relay 长轮询握住 60s 而新版客户端只等 35s）或连接中断，语义上
		// 等价于「这一轮没拿到应答」，应像 504 一样当瞬态重试，而不是第一轮就
		// 硬判「公钥交换失败」。映射到 ErrGatewayTimeout 复用上层瞬态重试逻辑。
		if isRoundAborted(err) {
			return fmt.Errorf("%w: %v", ErrGatewayTimeout, err)
		}
		return err
	}
	defer r.Body.Close()
	// 401 单独映射：这是配置问题（凭据），不是协议/网络问题，
	// 上层要据此给出可操作提示（具体原因见 authErrFromResp）。
	if r.StatusCode == http.StatusUnauthorized {
		return authErrFromResp(r)
	}
	if r.StatusCode == http.StatusRequestTimeout {
		// 408 只来自 /api/keyexchange、/api/candidate：对端（操作员）没在窗口内连上来，
		// 与鉴权 / 网络无关。单独成错，避免上层把它误读成"注册失败 / 服务器挂了"。
		return ErrWaitTimeout
	}
	if r.StatusCode == http.StatusTooManyRequests {
		// 429：服务端配对频控（denyRateLimit 写回 429 + Retry-After + JSON）。
		// 解析 Retry-After（响应头优先；JSON 的 retry_after 兜底）封装成带倒计时的
		// ErrRateLimited，便于上层提示与禁点。默认 300s（服务端封禁 5 分钟兜底）。
		secs := 300
		if ra := r.Header.Get("Retry-After"); ra != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && n > 0 {
				secs = n
			}
		}
		var body struct {
			RetryAfter int    `json:"retry_after"`
			Error      string `json:"error"`
		}
		if raw, err := io.ReadAll(io.LimitReader(r.Body, 4096)); err == nil {
			_ = json.Unmarshal(raw, &body)
			if body.RetryAfter > 0 {
				secs = body.RetryAfter
			}
		}
		return &RateLimitedError{RetryAfter: secs, Reason: strings.TrimSpace(body.Error)}
	}
	if r.StatusCode >= 400 {
		// 502/503/504：网关层掐断（配对长轮询被 nginx 读超时误杀、或信令后端瞬态不可达）。
		// 对配对端点这是「本轮没等到、应重试」的瞬态错误，单独成哨兵便于上层循环重试；
		// 真正持续不可达时上层窗口耗尽自然会放弃。其余 4xx/5xx 原样透出原因。
		if r.StatusCode == http.StatusBadGateway || r.StatusCode == http.StatusServiceUnavailable || r.StatusCode == http.StatusGatewayTimeout {
			return fmt.Errorf("%w：hbbs 返回 %d", ErrGatewayTimeout, r.StatusCode)
		}
		// 服务端 4xx/5xx 的 body 里带具体原因（http.Error 的纯文本，或 JSON 的
		// error 字段）。原样透出，别只报「hbbs 返回 400」——用户没法靠状态码排查。
		reason := respReason(r)
		// 配对端点对「机器码/会话不匹配」回 404 + 该原因文本：保留 ErrMismatch 根，
		// 让上层（viewer.Start / relink）能 errors.Is 识别「用户填错码」并给出可操作的
		// 核对提示，而不是被套上「配对失败」「受控端可能已离线」这类误导文案。
		if r.StatusCode == http.StatusNotFound && strings.Contains(reason, "不匹配") {
			return fmt.Errorf("%w：%s", ErrMismatch, reason)
		}
		return fmt.Errorf("hbbs 返回 %d：%s", r.StatusCode, reason)
	}
	if resp != nil {
		return json.NewDecoder(r.Body).Decode(resp)
	}
	return nil
}

// Verify 让服务端真正校验一次共享口令，返回服务端是否启用了口令。
//
// 这是唯一能证明“口令对”的调用：/api/health 不鉴权，只能证明“服务在”。
// 错误可能是 ErrAuthMismatch（口令不对）、ErrVerifyUnsupported（旧服务端，
// 调用方应回退到 /api/health）或网络类错误。
func (c *Client) Verify(ctx context.Context) (authRequired bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/verify", nil)
	if err != nil {
		return false, err
	}
	if c.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	r, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer r.Body.Close()
	switch r.StatusCode {
	case http.StatusOK:
		// 用指针接收：字段缺失说明响应不是本服务（同域名上的别的站点），
		// 不能默默当成「服务端未设口令」放行。
		var v struct {
			AuthRequired *bool `json:"auth_required"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&v); err != nil || v.AuthRequired == nil {
			return false, ErrNotSignalService
		}
		return *v.AuthRequired, nil
	case http.StatusUnauthorized:
		return true, authErrFromResp(r)
	case http.StatusNotFound:
		return false, ErrVerifyUnsupported
	default:
		return false, fmt.Errorf("hbbs /api/verify 返回 %d", r.StatusCode)
	}
}

// EnrollResult 一次成功激活的结果。
type EnrollResult struct {
	// Credential 客户端要保存的完整凭据串（`c1.<id>.<secret>`）。
	Credential string
	// CredentialID 服务端侧的凭据 ID（吊销时用它）。
	CredentialID string
	// DeviceID 服务端记录的本机标识。
	DeviceID string
}

// Enroll 用一次性注册码换取本机设备凭据。
//
// 这是**唯一不鉴权**的调用：注册码本身就是凭证。安全边界（服务端侧实现）：
// 注册码一次性、80 位熵、只在服务端日志出现；换取成功即作废。
//
// 注意这里刻意不走 do()：do() 会把 401 统一映射成 ErrAuthMismatch，
// 而激活失败需要区分"码不对"（去取新码）与"服务端没开注册"（改用口令）。
func (c *Client) Enroll(ctx context.Context, code, deviceID, name string) (*EnrollResult, error) {
	body, err := json.Marshal(map[string]string{"code": code, "device_id": deviceID, "name": name})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/enroll", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	r, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()

	switch r.StatusCode {
	case http.StatusOK:
		var raw struct {
			Credential   string `json:"credential"`
			CredentialID string `json:"credential_id"`
			DeviceID     string `json:"device_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&raw); err != nil {
			return nil, fmt.Errorf("解析激活响应失败: %w", err)
		}
		if raw.Credential == "" {
			return nil, ErrEnrollDisabled
		}
		return &EnrollResult{Credential: raw.Credential, CredentialID: raw.CredentialID, DeviceID: raw.DeviceID}, nil
	case http.StatusNotFound:
		// 旧服务端没有这个端点，或它根本没启用凭据存储。
		return nil, ErrEnrollDisabled
	case http.StatusUnauthorized:
		return nil, ErrEnrollCodeInvalid
	default:
		return nil, fmt.Errorf("hbbs /api/enroll 返回 %d", r.StatusCode)
	}
}

// SelfEnroll 用共享口令自助注册本机设备凭据（无需管理员签发一次性注册码）。
//
// 仅在服务端启用了凭据存储（state_file 非 none）且本端持有有效共享口令时可用
// （auth_mode=both / shared）。open 模式（不要求鉴权）无需注册；device 模式（只用注册码）
// 不接受共享口令，须走 /api/enroll 注册码路径。
//
// 这是「每个客户端自己生成 ID 拿凭据」的客户端侧实现：管理员只分发共享口令一次，
// 客户端首次使用时带口令自助换取一份可单独吊销的凭据，新设备上线无需重启服务。
func (c *Client) SelfEnroll(ctx context.Context, deviceID, name string) (*EnrollResult, error) {
	body, err := json.Marshal(map[string]string{"device_id": deviceID, "name": name})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/enroll/self", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	r, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	switch r.StatusCode {
	case http.StatusOK:
		var raw struct {
			Credential   string `json:"credential"`
			CredentialID string `json:"credential_id"`
			DeviceID     string `json:"device_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&raw); err != nil {
			return nil, fmt.Errorf("解析自助注册响应失败: %w", err)
		}
		if raw.Credential == "" {
			return nil, ErrEnrollDisabled
		}
		return &EnrollResult{Credential: raw.Credential, CredentialID: raw.CredentialID, DeviceID: raw.DeviceID}, nil
	case http.StatusNotFound:
		return nil, ErrEnrollDisabled
	case http.StatusUnauthorized:
		return nil, ErrAuthMismatch
	default:
		return nil, fmt.Errorf("hbbs /api/enroll/self 返回 %d", r.StatusCode)
	}
}

// CreateSession 受助机建立一次协助会话（登记机器码 + 会话 ID + 公钥）。
func (c *Client) CreateSession(machineCode, sessionID string, hostPub []byte) error {
	return c.do("/api/session/create", sessionCreateReq{
		MachineCode: machineCode, SessionID: sessionID, PubKey: encodeHex(hostPub),
	}, nil)
}

// RevokeSession 受助机结束会话时撤销。
func (c *Client) RevokeSession(machineCode, sessionID string) error {
	return c.do("/api/session/revoke", sessionRevokeReq{
		MachineCode: machineCode, SessionID: sessionID,
	}, nil)
}

// Pair 请求与 (machineCode, sessionID) 配对，返回 token/中继地址/host 公钥。
func (c *Client) Pair(machineCode, sessionID string) (*PairResult, error) {
	var raw struct {
		Token     string   `json:"token"`
		RelayAddr string   `json:"relay_addr"`
		Stun      []string `json:"stun"`
		PubKey    string   `json:"pubkey"`
	}
	if err := c.do("/api/pair", pairReq{MachineCode: machineCode, SessionID: sessionID}, &raw); err != nil {
		return nil, err
	}
	pk, err := decodeHex(raw.PubKey)
	if err != nil {
		return nil, err
	}
	return &PairResult{Token: raw.Token, RelayAddr: raw.RelayAddr, Stun: raw.Stun, PubKey: pk}, nil
}

// ExchangeCandidate 与对端交换 P2P 候选地址列表（阻塞至对端到达或超时）。
// addrs 为本端候选（反射地址 + 本地接口地址）；返回对端候选列表。
func (c *Client) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	var resp candidateResp
	if err := c.do("/api/candidate", candidateReq{Token: token, Addr: strings.Join(addrs, ";")}, &resp); err != nil {
		return nil, err
	}
	var out []net.UDPAddr
	for _, part := range strings.Split(resp.Peer, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ua, err := net.ResolveUDPAddr("udp", part)
		if err != nil {
			return nil, err
		}
		out = append(out, *ua)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("对端未提供候选地址")
	}
	return out, nil
}

// ExchangeKey 与对端交换 NaCl 公钥（阻塞至对端到达或超时）。token 即会话 ID。
func (c *Client) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	return c.ExchangeKeyCtx(context.Background(), token, myPub)
}

// ExchangeKeyCtx 同 ExchangeKey，但可被 ctx 取消（见 doCtx 注释：取消即让服务端
// 立刻清掉本轮的「等待配对」登记，避免它被后续会话误配成对）。
func (c *Client) ExchangeKeyCtx(ctx context.Context, token string, myPub []byte) ([]byte, error) {
	var resp keyResp
	if err := c.doCtx(ctx, "/api/keyexchange", keyReq{Token: token, PubKey: encodeHex(myPub)}, &resp); err != nil {
		return nil, err
	}
	return decodeHex(resp.Peer)
}
