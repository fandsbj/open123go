// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package channel 决定一次远程协助会话走哪条通道：P2P 直连还是服务器中继。
//
// 现实网络里“能不能直连”只有试了才知道：两端可能都在对称型 NAT 后面、
// 可能有一端在运营商级 CGNAT 后、可能防火墙只放行已建立的出向连接。
// 所以这里不做静态判断，而是**先试打洞，不通就回落中继**——
// 宁可多花几百毫秒试探，也不要让用户对着“连接失败”干瞪眼。
//
// 通道优先级：
//  1. P2P 直连（UDP 打洞 + KCP ARQ）：延迟最低、不占服务器带宽；
//  2. 服务器中继（hbbr）：穿透不了时的兜底，画质自适应降档保证可用。
//
// 无论走哪条，端到端加密都在两端完成（crypto.Session），中继只搬密文，
// 因此**回落中继不会降低安全性**。
package channel

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"open123go/internal/rdcli/p2p"
)

// Kind 通道类型。
type Kind string

const (
	// KindP2P 两端 UDP 打洞后的直连。
	KindP2P Kind = "p2p"
	// KindRelay 经服务器中继（hbbr）转发。
	KindRelay Kind = "relay"
)

// Label 通道的中文名（UI 直接展示）。
func (k Kind) Label() string {
	if k == KindP2P {
		return "P2P 直连"
	}
	return "服务器中继"
}

// Good 该通道是否为更优的通道（P2P 优于中继）。
func (k Kind) Good() bool { return k == KindP2P }

// Params 拨号参数。
type Params struct {
	// Token 会话码（同时作为中继 token 与 KCP conv 派生种子）。
	Token string
	// RelayAddr 中继地址 host:port。
	RelayAddr string
	// Stun STUN 服务器列表。
	Stun []string
	// Exchange 候选地址交换（信令提供）；为 nil 表示本次不做 P2P 尝试。
	Exchange p2p.CandidateExchange
	// P2PTimeout 单次打洞预算；0 取 p2p.DefHoleTimeout。
	P2PTimeout time.Duration
	// P2PPort 本地 P2P UDP 套接字绑定的固定端口；0 表示系统随机分配。
	// 固定端口便于在受助机上建一条"按端口"的持久防火墙入站规则，
	// 让宿主机↔虚拟机这类同网段直连不再被 Windows Defender 拦。
	P2PPort int
	// DialRelay 建立中继链路的回调（由调用方注入，避免本包反向依赖 session）。
	DialRelay func(ctx context.Context, token string) (net.Conn, error)
	// Logger 过程日志（可为空）。
	Logger func(string)
}

// Result 拨号结果：链路 + 实际通道 + 为什么是它。
//
// Reason 是刻意保留的：用户看到“服务器中继”时必须知道是"打洞失败"还是
// "根本没试"，否则会以为软件不支持直连。
type Result struct {
	Conn   net.Conn
	Kind   Kind
	Reason string
}

// Dial 自动选择通道建立链路。
//
// 顺序：P2P 打洞 → 失败则中继。P2P 尝试被限制在 P2PTimeout 内，
// 超时不会拖长用户的等待感（典型打洞成功耗时在 1 秒内）。
func Dial(ctx context.Context, p Params) (*Result, error) {
	if p.Exchange != nil {
		holeCtx, cancel := context.WithTimeout(ctx, p.timeout())
		res, err := p2p.Hole(holeCtx, p2p.Options{
			Token:             p.Token,
			Stun:              p.Stun,
			Exchange:          p.Exchange,
			Timeout:           p.timeout(),
			Port:              p.P2PPort,
			Logger:            p.Logger,
		})
		cancel()
		if err == nil {
			return &Result{
				Conn:   res,
				Kind:   KindP2P,
				Reason: "UDP 打洞成功，两端直连（数据不经服务器）",
			}, nil
		}
		if p.DialRelay == nil {
			return nil, fmt.Errorf("P2P 打洞失败且未配置中继: %w", err)
		}
		if p.Logger != nil {
			p.Logger("P2P 打洞失败，回落中继: " + err.Error())
		}
		return p.fallback(ctx, "打洞失败："+brief(err))
	}
	if p.DialRelay == nil {
		return nil, fmt.Errorf("既无 P2P 候选交换通道，也无中继拨号回调")
	}
	return p.fallback(ctx, "未启用 P2P（未配置候选交换）")
}

// fallback 建立中继链路。
func (p Params) fallback(ctx context.Context, reason string) (*Result, error) {
	if strings.TrimSpace(p.RelayAddr) == "" {
		return nil, fmt.Errorf("%s，且未配置中继地址", reason)
	}
	conn, err := p.DialRelay(ctx, p.Token)
	if err != nil {
		return nil, fmt.Errorf("%s，且中继连接失败: %w", reason, err)
	}
	return &Result{Conn: conn, Kind: KindRelay, Reason: reason + "；已改用服务器中继"}, nil
}

func (p Params) timeout() time.Duration {
	if p.P2PTimeout <= 0 {
		return p2p.DefHoleTimeout
	}
	return p.P2PTimeout
}

// brief 把打洞错误压成一句用户能看懂的话（原始 error 常含端口/超时细节，
// 直接抛给 UI 会显得很吓人）。
func brief(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "探超时"), strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "context deadline"):
		return "未在预期时间内收到对端回应（多为对称型 NAT 或 UDP 被拦）"
	case strings.Contains(msg, "未获取到对端候选地址"), strings.Contains(msg, "候选地址交换超时"):
		return "对端未参与打洞（可能已下线或版本较旧）"
	case strings.Contains(msg, "候选地址交换失败"):
		return "信令侧候选地址交换失败"
	case strings.Contains(msg, "STUN"), strings.Contains(msg, "反射地址"):
		return "无法获取公网映射地址"
	default:
		if len([]rune(msg)) > 60 {
			return string([]rune(msg)[:60]) + "…"
		}
		return msg
	}
}
