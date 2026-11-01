// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/p2p"
	"open123go/internal/rdcli/transport"
)

// errP2PDisabled 本次会话不尝试 P2P（未开启或缺少候选交换通道）。
var errP2PDisabled = errors.New("P2P 未启用")

// linkHolder 持有当前链路，支持**热切换**（中继 → P2P）。
//
// 为什么要能换：通道能不能直连，只有两端都上线之后才知道。
// 受助机先点“开始共享”时操作员还没接入，此时打洞必然失败；
// 等两端都连上（此时走的是中继）再补一次打洞，成功就能把已经开始的会话
// 无缝搬到 P2P 上——用户不需要断开重连，画面也不会从头再来。
//
// 切换不影响加密：crypto.Session 每条消息都带随机 nonce，
// 与承载它的链路无关，因此换链路后解密照常。
type linkHolder struct {
	mu     sync.RWMutex
	c      net.Conn
	kind   channel.Kind
	reason string
}

func newLinkHolder(c net.Conn, k channel.Kind, reason string) *linkHolder {
	return &linkHolder{c: c, kind: k, reason: reason}
}

func (h *linkHolder) get() net.Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.c
}

// swap 换上新链路，返回被替换掉的旧连接（由调用方决定何时关闭）。
func (h *linkHolder) swap(c net.Conn, k channel.Kind, reason string) net.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.c
	h.c, h.kind, h.reason = c, k, reason
	return old
}

// isCurrent 判断给定连接是否仍是当前链路（recvLoop 据此区分
// “链路断了”与“链路被热切换了”，后者应当换条连接继续读，而不是退出）。
func (h *linkHolder) isCurrent(c net.Conn) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.c == c
}

// dropDead 重连失败时把死链从 holder 摘除并关闭（仅当它仍是当前链路）。
//
// 不摘除的后果（fix23 真机复现）：relink 失败 return false 后死链仍留在
// holder 里，sendLoop 可能正阻塞在死链 Write 上（TCP 死链写可阻塞数分钟，
// 且持有写锁 wmu）——Start 永不返回、会话变僵尸；Stop 的收尾通知同样写不
// 出去，「停止共享」按钮永久无响应。摘除 + Close 双保险：Close 会立刻解除
// 阻塞中的 Write/Read，写锁随之释放。
func (h *linkHolder) dropDead(dead net.Conn) {
	if cur := h.get(); cur == dead {
		h.swap(nil, "", "重连失败，已丢弃死链")
	}
	_ = dead.Close()
}

// linkWriteTimeout 链路写入超时。死链（对端消失 / NAT 静默丢包）上的 TCP
// Write 可能阻塞数分钟（重传超时）甚至永久，不设 deadline 会让写 goroutine
// 永久持有写锁——Stop/聊天/控制消息全部卡死。10s 与心跳超时量级一致：
// 连续 10s 都写不出去的链路按死链处理。
const linkWriteTimeout = 10 * time.Second

// writeFrameWithDeadline 带写超时地写一帧（fix23：根修死链写入永久阻塞）。
func writeFrameWithDeadline(c net.Conn, data []byte) error {
	if s, ok := c.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = s.SetWriteDeadline(time.Now().Add(linkWriteTimeout))
		defer func() { _ = s.SetWriteDeadline(time.Time{}) }()
	}
	return transport.WriteFrame(c, data)
}

func (h *linkHolder) info() (channel.Kind, string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.kind, h.reason
}

// candidateVia 把 Signal 的候选地址交换适配成 p2p.CandidateExchange。
//
// 适配器而不是改接口：Signal 是 host/viewer 共用的抽象，
// 为一个还没完全定型的打洞能力去改它，会让所有实现都跟着动。
type candidateVia struct {
	sig   Signal
	token string
}

// Publish 发布本端候选地址列表并取回对端候选列表。
func (c candidateVia) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	strs := make([]string, 0, len(mine))
	for i := range mine {
		strs = append(strs, mine[i].String())
	}
	list, err := c.sig.ExchangeCandidate(c.token, strs)
	if err != nil {
		return nil, false, err
	}
	if len(list) == 0 {
		return nil, false, nil
	}
	return list, true, nil
}

// exchangeFor 构造候选地址交换器；P2P 关闭时返回 nil（此时不做任何打洞尝试）。
func exchangeFor(cfg *Config, sig Signal, token string) p2p.CandidateExchange {
	if cfg == nil || !cfg.P2P || sig == nil || token == "" {
		return nil
	}
	return candidateVia{sig: sig, token: token}
}

// tryP2P 尝试打洞；成功返回直连，失败返回错误且不留残余连接。
func tryP2P(ctx context.Context, cfg *Config, sig Signal, token string, logf func(string)) (net.Conn, error) {
	ex := exchangeFor(cfg, sig, token)
	if ex == nil {
		return nil, errP2PDisabled
	}
	res, err := channel.Dial(ctx, channel.Params{
		Token:            token,
		Stun:             cfg.Stun,
		Exchange:         ex,
		P2PTimeout:       cfg.P2PTimeout,
		P2PPort:          cfg.P2PPort,
		Logger:           logf,
	})
	if err != nil {
		return nil, err
	}
	return res.Conn, nil
}
