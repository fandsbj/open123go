// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package session 把 rdcli 各子层（采集 / 加密 / 中继 / 信令 / 传输）编排成可端到端联调的
// 受助机(host)与操作员(viewer)会话。host 采集本机屏幕并经中继加密发往 viewer；viewer 解密
// 后把帧交给上层（如浏览器 canvas）并回传键鼠输入。
//
// 信道统一为 relay.Link（TCP/QUIC/KCP 皆可）。P2P 直连为可选增强：若提供了 P2P Link，
// 则优先直连，失败回退中继。
package session

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// Config 一次会话的配置。
type Config struct {
	// MachineCode 机器码（受助机稳定身份，由 identity.MachineCode 派生）。
	//   - host：可空，空则 Start 内自动取本机机器码；测试可显式注入。
	//   - viewer：必填，操作员从受助机处获知的受助机机器码。
	MachineCode string
	// SessionID 临时会话 ID（每次协助随机，由 identity.NewSessionID 派生），
	// 同时充当中继配对令牌（relay token）。
	//   - host：可空，空则 Start 内自动随机生成。
	//   - viewer：必填，操作员从受助机处获知的会话 ID。
	SessionID string
	RelayAddr string // 中继地址（如 relay.example.com:8443 或 127.0.0.1:port）
	Auth      string   // 中继/信令共享口令
	Stun      []string // STUN 服务器（P2P 用）
	Transport string   // relay 链路传输：tcp/quic/kcp
	KCPKey    []byte   // KCP 对称口令
	P2PLink   net.Conn // 可选：已建立的 P2P 直连（优先于中继）
	Capturer  capture.Capturer

	// P2P 是否尝试 UDP 打洞并把会话热升级到直连（默认建议开启）。
	//
	// 注意时机：受助机点“开始共享”时操作员通常还没接入，此刻打洞必然失败，
	// 所以真正的尝试发生在两端都上线（已走中继）之后——见 upgrade.go。
	P2P bool
	// P2PTimeout 单次打洞预算；0 取 p2p.DefHoleTimeout（10 秒）。
	P2PTimeout time.Duration
	// P2PPort 本地 P2P UDP 套接字绑定的固定端口；0 表示系统随机分配（默认）。
	//
	// 固定端口的目的：受助机（被控端）常因 Windows Defender 防火墙按"入站 UDP +
	// 未知端口"默认丢弃 P2P 探通包，导致同网段直连（宿主机↔虚拟机等）时通时不通。
	// 固定端口后，只需在受助机建一条"按端口"的持久入站放行规则即可根治。
	// 绑定失败（端口被占）会自动回退随机端口，不影响打洞。
	P2PPort int
	// OnChannel 通道变化回调（首次建立与热升级都会回调，供 UI 如实展示）。
	OnChannel func(kind channel.Kind, reason string)
	// OnProgress 连接过程的阶段进度回调（配对/密钥交换/中继/打洞等），
	// 供 UI 在"连接中"期间实时展示当前状态，避免用户对着无变化的等待发呆。
	// stage 为机器可读的阶段标识（pair/key/relay/p2p），msg 为中文描述。
	OnProgress func(stage, msg string)
	// OnReconnecting 链路死亡、即将自动重连时回调（仅 viewer 侧）。
	// 必须通知前端：重连最长要等 keyexchange 容忍轮数个窗口（约 2 分钟），
	// 不通知的话操作员会对着一帧死画面误以为一切正常（"受控端失联无感知"）。
	OnReconnecting func(reason string)

	// Encoder 帧编码格式（codec.FormatDeflate 无损 / codec.FormatJPEG 有损 /
	// H.264 / H.265 / VP9 视频编码）。0 值回退为 codec.FormatDeflate。
	Encoder codec.Format
	// FrameEncFactory 视频编码（H.264/H.265/VP9）的编码器工厂。
	// 为 nil 或返回错误时自动回退到 JPEG/deflate——视频编码是增强项，
	// 绝不因为它不可用就让远程协助整体失败。
	FrameEncFactory func() (codec.FrameEncoder, error)
	// TileW/TileH 差分图块尺寸；0 取默认 64×64。
	TileW, TileH int

	// Legibility 清晰优先：无论编码器是否有损，都锁定分辨率（绝不降采样）、
	// 只压帧率，确保文字始终清晰可读。默认 false——但无损（deflate）编码器
	// 会由 SetLossless 自动开启清晰优先，因此走无损远程协助时本开关天然生效。
	// 设为 true 可强制即便有损编码也保字清晰（代价是链路差时帧率更低）。
	Legibility bool

	// Persistent 是否为「长期有效（固定）」会话：受助机在操作员离线后应长期等待其重连，
	// 而非在约 2.5 分钟的容忍窗口耗尽后自我撤销信令会话——否则操作员离线几分钟后再连
	// 会被告知「会话不存在」（正是「长期密码」受助端一直开着、操作员离线一阵再连却失败
	// 的根因）。等多久由 ReconnectWindow 决定（默认 5 分钟，见该字段）。仅 host 侧使用；
	// viewer 侧忽略。临时（temp）会话保持轮次制容忍窗口（约 2 分钟）后干净放弃。
	Persistent bool

	// ReconnectWindow 受助机在操作员断开后**最多等待重连多久**（仅 Persistent 会话使用；
	// 0 取 DefaultReconnectWindow）。窗口耗尽即结束共享并撤销信令会话，受助机 UI 复位为
	// 「未共享」——避免操作员早已离开、受助机却无限期停在「共享中」的假活状态
	//（受助端显示共享中，但操作员怎么都连不回来，用户也无法重新共享）。
	//
	// 注意：结束会话**不改变**固定会话 ID（rdcli.session_code 落盘复用），因此操作员
	// 保存的配对信息在下次开始共享后依旧可用——「长期有效」的价值仍在。
	ReconnectWindow time.Duration
}

// DefaultReconnectWindow 长期（固定）会话在操作员断开后的默认等待重连窗口。
const DefaultReconnectWindow = 5 * time.Minute

// reconnectWaitWindow 返回实际生效的长期会话重连等待窗口：
// cfg.ReconnectWindow 非 0 取配置值，否则回退默认 5 分钟。
// 仅 host 侧长期使用，用于在「操作员断开」后给出准确的剩余等待文案，
// 以及作为 relink 里长期会话超时收尾的判定基准。
func reconnectWaitWindow(cfg *Config) time.Duration {
	if cfg == nil || cfg.ReconnectWindow <= 0 {
		return DefaultReconnectWindow
	}
	return cfg.ReconnectWindow
}

// Signal 是 host/viewer 与 hbbs 交互的抽象（进程内或 HTTP 均可）。
type Signal interface {
	// CreateSession 受助机建立一次协助会话（机器码 + 会话 ID + 本轮公钥）。
	CreateSession(machineCode, sessionID string, hostPub []byte) error
	// RevokeSession 受助机结束会话时撤销（清理信令侧状态）。
	RevokeSession(machineCode, sessionID string) error
	// Pair viewer 凭机器码 + 会话 ID 配对，返回中继 token 与 host 公钥。
	Pair(machineCode, sessionID string) (*signal.PairResult, error)
	// ExchangeKey 双方各调用一次，按会话 token（=会话 ID）互换 NaCl 公钥。
	ExchangeKey(token string, myPub []byte) ([]byte, error)
	// ExchangeCandidate 交换 P2P 候选地址列表（分号分隔字符串形式）。
	ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error)
}

// ctxSignal 是 Signal 的**可选**扩展：支持带 ctx 取消的公钥交换。
//
// 为什么需要它：公钥交换在服务端是「先到者登记并阻塞等待」的一次性配对。会话停止
// （受助机点停止共享 / 操作员关窗口）时若不能中止在途请求，服务端会残留一条幽灵
// 登记条目，被后续的受助机/操作员误配成对——表现为「受助端显示共享中，但操作员
// 连不上」「重新共享有时失灵」。用可选接口而不是改 Signal 本身，是为了不破坏
// 既有测试替身与第三方实现（未实现者自动回退到无 ctx 的旧调用）。
type ctxSignal interface {
	ExchangeKeyCtx(ctx context.Context, token string, myPub []byte) ([]byte, error)
}

// exchangeKey 优先走带 ctx 的配对（会话停止时可立即中止），不支持则回退旧调用。
func exchangeKey(ctx context.Context, sig Signal, token string, myPub []byte) ([]byte, error) {
	if cs, ok := sig.(ctxSignal); ok {
		return cs.ExchangeKeyCtx(ctx, token, myPub)
	}
	return sig.ExchangeKey(token, myPub)
}

// inprocSignal 进程内信令（测试 / 单实例自托管场景）。
type inprocSignal struct{ svc *signal.Service }

func (s *inprocSignal) CreateSession(machineCode, sessionID string, hostPub []byte) error {
	return s.svc.CreateSession(machineCode, sessionID, hostPub)
}
func (s *inprocSignal) RevokeSession(machineCode, sessionID string) error {
	return s.svc.RevokeSession(machineCode, sessionID)
}
func (s *inprocSignal) Pair(machineCode, sessionID string) (*signal.PairResult, error) {
	return s.svc.Pair(machineCode, sessionID)
}
func (s *inprocSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	return s.svc.ExchangeKey(token, myPub)
}
func (s *inprocSignal) ExchangeKeyCtx(ctx context.Context, token string, myPub []byte) ([]byte, error) {
	return s.svc.ExchangeKeyCtx(ctx, token, myPub)
}
func (s *inprocSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	var mine []net.UDPAddr
	for _, a := range addrs {
		ua, err := net.ResolveUDPAddr("udp", a)
		if err != nil {
			return nil, err
		}
		mine = append(mine, *ua)
	}
	return s.svc.ExchangeCandidate(token, mine)
}

// httpSignal HTTP 信令（对接独立部署的 hbbs）。
type httpSignal struct{ c *signal.Client }

func (s *httpSignal) CreateSession(machineCode, sessionID string, hostPub []byte) error {
	return s.c.CreateSession(machineCode, sessionID, hostPub)
}
func (s *httpSignal) RevokeSession(machineCode, sessionID string) error {
	return s.c.RevokeSession(machineCode, sessionID)
}
func (s *httpSignal) Pair(machineCode, sessionID string) (*signal.PairResult, error) {
	return s.c.Pair(machineCode, sessionID)
}
func (s *httpSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	return s.c.ExchangeKey(token, myPub)
}
func (s *httpSignal) ExchangeKeyCtx(ctx context.Context, token string, myPub []byte) ([]byte, error) {
	return s.c.ExchangeKeyCtx(ctx, token, myPub)
}
func (s *httpSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	return s.c.ExchangeCandidate(token, addrs)
}

// NewHTTPClientSignal 构造对接独立部署 hbbs 的 HTTP 信令（供 App 等外部包使用）。
func NewHTTPClientSignal(baseURL, auth string) Signal {
	return &httpSignal{c: signal.NewClient(baseURL, auth)}
}

// dialRelay 按配置建立到中继的 Link 并完成握手。
func dialRelay(ctx context.Context, cfg *Config, token string) (net.Conn, error) {
	switch cfg.Transport {
	case "quic":
		link, err := transport.DialQUIC(ctx, cfg.RelayAddr, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := relay.Connect(link, token, cfg.Auth); err != nil {
			_ = link.Close()
			return nil, err
		}
		return link, nil
	case "kcp":
		link, err := transport.DialKCP(ctx, cfg.RelayAddr, cfg.KCPKey)
		if err != nil {
			return nil, err
		}
		if err := relay.Connect(link, token, cfg.Auth); err != nil {
			_ = link.Close()
			return nil, err
		}
		return link, nil
	default:
		return relay.Dial(ctx, cfg.RelayAddr, token, cfg.Auth)
	}
}

// ---- 连接健壮性：中继拨号重试 + 重连瞬态重试（fix24，提高远程协助联通成功率） ----

const (
	// relayDialRetries 中继拨号最大尝试次数（含首次）。瞬态失败（网络抖动 /
	// 信令瞬时 reset）下多试几次，尽量保住联通；硬失败（鉴权被拒）立即放弃。
	relayDialRetries = 3
	// relayDialBackoff 相邻两次中继拨号之间的退避。
	relayDialBackoff = time.Second
	// relinkRetries 链路死亡后重连尝试次数（含首次）。
	relinkRetries = 3
	// relinkBackoff 相邻两次重连之间的退避。
	relinkBackoff = time.Second
	// relinkWaitRounds relink 时 keyexchange 等对端超时（ErrWaitTimeout）的额外容忍轮数。
	// fix29：配对登记是一次性的，两端独立重试极易错过一次登记窗口——错过 ≠ 对端
	// 离线（它可能正卡在拨中继上、不会再登记第二次）。立即放弃会把一次错过放大成
	// 会话死亡（对端还在中继槽位干等，最终双双超时）。多给几轮让两端重新会合。
	// fix51：单轮等待从 60s 收紧到 25s（避网关 504），轮数 2→5 维持约 2 分钟的重连容忍窗口。
	relinkWaitRounds = 5
	// pairWaitRounds 受助机**首连**等待操作员的容忍轮数（每轮 WaitPeerTimeout）。
	// fix51：远程协助页宣称「临时会话 ID 10 分钟内有效，用后作废」，但旧行为首连
	// 只等一轮 60s 就失败并撤销会话——实际有效期仅约 1 分钟。改为按 PairWindow
	// 多轮循环（25s×24≈10 分钟），宣称与实现一致；期间轮次进度经 OnProgress 透出。
	pairWaitRounds = int(signal.PairWindow / signal.WaitPeerTimeout) // 24 轮 ≈ 10 分钟
	// relinkDialOnlyRounds 密钥交换成功后、仅重拨中继（不重走配对）的轮数。
	// fix29：两端 kp 固定 ⇒ 会话密钥确定性相同，拨号失败无需换钥；先用便宜的重拨
	// 试几轮（对端可能还在中继槽位等），数轮不通再重走整轮配对——重新登记能让卡在
	// keyexchange 等待的对端完成配对。
	relinkDialOnlyRounds = 2
)

// dialRelayFn 是 dialRelay 的可替换入口（便于单测注入瞬时失败/拒绝响应）。
var dialRelayFn = dialRelay

// dialRelayWithRetry 带退避重试地建立中继链路。
//
// 只重试**瞬态**错误（网络抖动 / 握手超时 / 连接被 reset / 拨号失败）；
// 中继明确拒绝（令牌或鉴权有误，relay.ErrRelayRejected）属于硬失败，重试无意义，
// 直接透传。ctx 取消立即退出。
func dialRelayWithRetry(ctx context.Context, cfg *Config, token string) (net.Conn, error) {
	var lastErr error
	for attempt := 0; attempt < relayDialRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				if lastErr == nil {
					return nil, ctx.Err()
				}
				return nil, lastErr
			case <-time.After(relayDialBackoff * time.Duration(attempt)):
			}
		}
		c, err := dialRelayFn(ctx, cfg, token)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if errors.Is(err, relay.ErrRelayRejected) {
			return nil, err // 硬失败，不重试
		}
	}
	return nil, lastErr
}

// isTransientRelinkErr 判断一次重连失败是否值得重试。
//
// 值得重试：网络/传输类瞬态错误（连接 reset、超时、拨号失败、握手超时）。
// 立即放弃：
//   - signal.ErrWaitTimeout：操作员在配对窗口内根本没连上来，再等也没用；
//   - relay.ErrRelayRejected：令牌/鉴权被拒，硬失败。
func isTransientRelinkErr(err error) bool {
	if err == nil {
		return false
	}
	// fix51：网关掐断（504/502）对配对端点等价「本轮没等到」，但 relink 循环里它
	// 不应占用重试预算的判死路径——当作瞬态可重试错误处理。
	if errors.Is(err, signal.ErrGatewayTimeout) {
		return true
	}
	if errors.Is(err, signal.ErrWaitTimeout) || errors.Is(err, relay.ErrRelayRejected) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	s := err.Error()
	for _, sub := range []string{"connection reset", "connection refused", "EOF", "timeout", "dial ", "no such host", "i/o timeout"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// envelopeFor 构造并序列化一个加密信封。
func sealEnvelope(sess *crypto.Session, msgType proto.MsgType, from, to string, body []byte) ([]byte, error) {
	env := &proto.Envelope{Type: msgType, From: from, To: to, Body: body}
	return sess.Seal(env.Marshal())
}
