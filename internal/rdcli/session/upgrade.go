// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/p2p"
	"open123go/internal/rdcli/proto"
)

// 通道热升级（中继 → P2P）的时间参数。
const (
	// upgradeFirst 两端都上线后第一次尝试打洞的延迟。
	// 太早没意义（操作员可能还没完成配对），太晚用户要多忍受一段中继延迟。
	upgradeFirst = 800 * time.Millisecond
	// upgradeRetry 两次尝试之间的间隔。
	upgradeRetry = 25 * time.Second
	// upgradeMax 最多尝试多少次。对称 NAT 打不通就是打不通，
	// 无限重试只会白耗 STUN 流量与 UDP 端口。
	upgradeMax = 6
	// ackWait 发出提议后等操作员确认的时间。
	ackWait = 8 * time.Second
	// confirmWait 操作员发出 ack 后等受助机切换确认的时间。
	// 必须覆盖受助机的 ackWait（它可能更晚才打洞成功）加上消息往返裕量；
	// 超时说明受助机没打通，操作员不能单方面切链（数据会写进没人读的连接）。
	confirmWait = 12 * time.Second
	// p2pStableWindow P2P 链路的「稳定观察窗」：打通切换后在此窗口内又断，
	// 视为该网络拓扑下 P2P 不可用（典型：打洞握手双向可达、但随后的数据面
	// 单向不通——VMware NAT 虚拟网卡/WSL vEthernet 拓扑实测如此）。此时本会话
	// 钉死中继、不再重试打洞，杜绝「P2P↔中继」每十几秒飘一次（真机 2026-09-30）。
	p2pStableWindow = 120 * time.Second
	// p2pFastDropMax 连续速断多少次触发防飘熔断（钉死中继）。取 2：单次速断
	// 可能只是对端正常消失重连（TestP2PDeadLinkRelinkAndReupgrade），连续两次
	// 才坐实「打洞握手能通但数据面单向不通」的拓扑问题。
	p2pFastDropMax = 3
)

// upgradeState 一次热升级尝试的中间状态（两端共用形状）。
type upgradeState struct {
	mu      sync.Mutex
	pending net.Conn      // 已打通但尚未确认切换的 P2P 连接
	ack     chan struct{} // 操作员"我这边通了"信号（受助机侧使用）
	confirm chan struct{} // 受助机"我也通了，一起切"信号（操作员侧使用）
	busy    bool          // 是否正在一次尝试中
	stopped bool
	// loopRunning 打洞循环是否在跑：relink 会重启循环，防止与
	// 尚未退出的旧循环并发跑出两份候选交换。
	loopRunning bool
}

func (u *upgradeState) takeAck() <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.ack
}

// upgradeLog 统一的过程日志前缀，便于在 123go.log 里 grep 出打洞全过程。
func upgradeLog(role, msg string) { log.Printf("[rdcli][%s][p2p] %s", role, msg) }

// ---- 受助机侧：主动提议 ----

// upgradeLoop 受助机在走中继时周期性尝试打洞，成功则提议把会话搬到 P2P。
//
// 由受助机主导而不是两端各自乱试，是为了让候选地址交换**成对发生**：
// 两端都往信令发自己的地址，谁先到谁等，后到的把先到者的地址取走。
// 如果两边节奏完全无关，就会出现一端等 15 秒超时、另一端才姗姗来迟的空转。
func (h *HostSession) upgradeLoop() {
	h.ups.mu.Lock()
	if h.ups.loopRunning {
		h.ups.mu.Unlock()
		return // 已有循环在跑（relink 重启与旧循环收尾竞争时防重入）
	}
	h.ups.loopRunning = true
	h.ups.mu.Unlock()
	defer func() {
		h.ups.mu.Lock()
		h.ups.loopRunning = false
		h.ups.mu.Unlock()
	}()
	if exchangeFor(h.cfg, h.sig, h.sessionID) == nil {
		return
	}
	timer := time.NewTimer(upgradeFirst)
	defer timer.Stop()
	for i := 0; i < upgradeMax; i++ {
		select {
		case <-h.ctx.Done():
			return
		case <-timer.C:
		}
		if k, _ := h.lk.info(); k != channel.KindRelay {
			return // 已经切到 P2P 了
		}
		h.ups.mu.Lock()
		if h.ups.busy || h.ups.stopped {
			h.ups.mu.Unlock()
			return
		}
		h.ups.busy = true
		h.ups.mu.Unlock()

		h.upgradeOnce(i)
		timer.Reset(upgradeRetry)
	}
}

// upgradeOnce 完成一次「提议同步打洞 → 双方打洞 → 确认 → 双方切换」。
//
// 次序是这里的一切：必须**先**把 CtrlP2POffer 发出去、再开始自己的打洞。
// 曾有的死锁：旧实现先自己打洞、成功后才发提议——但打洞的候选交换要等
// 操作员发布候选，而操作员只有收到提议才开始打洞、发布候选。双方互等，
// 候选交换 100% 超时，打洞从未成功过（线上实测复现）。
func (h *HostSession) upgradeOnce(round int) {
	defer func() {
		h.ups.mu.Lock()
		h.ups.busy = false
		h.ups.mu.Unlock()
	}()

	// 必须在发提议**之前**登记 ack：操作员打得快时，确认会在我们自己
	// 打洞完成之前到达，晚登记会把它丢掉。
	ack := make(chan struct{}, 1)
	h.ups.mu.Lock()
	if h.ups.stopped {
		h.ups.mu.Unlock()
		return
	}
	h.ups.ack = ack
	h.ups.mu.Unlock()

	upgradeLog("host", "提议同步打洞：通知操作员同时开工")
	if err := h.sendControl(&proto.Control{Kind: proto.CtrlP2POffer, Note: "p2p"}); err != nil {
		upgradeLog("host", "提议发送失败（中继链路不可用）: "+err.Error())
		h.ups.mu.Lock()
		h.ups.ack = nil
		h.ups.mu.Unlock()
		return
	}

	ctx, cancel := context.WithTimeout(h.ctx, h.punchBudget())
	defer cancel()
	logf := func(s string) { upgradeLog("host", s) }
	conn, err := tryP2P(ctx, h.cfg, h.sig, h.sessionID, logf)
	if err != nil {
		upgradeLog("host", "第 "+itoa(round+1)+" 次打洞未成功: "+err.Error())
		h.ups.mu.Lock()
		h.ups.ack = nil
		// 同一 NAT 等拓扑性死局：本次会话内再打也是白费，且会反复打断稳定的中继。
		// 直接标记 stopped，让 upgradeLoop 不再重试本会话的 P2P。
		if errors.Is(err, p2p.ErrSameNAT) {
			h.ups.stopped = true
		}
		h.ups.mu.Unlock()
		return
	}
	h.ups.mu.Lock()
	if h.ups.stopped {
		h.ups.mu.Unlock()
		_ = conn.Close()
		return
	}
	h.ups.pending = conn
	h.ups.mu.Unlock()

	// 带内等待操作员的 GO：确认信号直接走刚验证过双向可达的直连，不依赖中继。
	// 中继抖动曾让「ack 已发却收不到 / confirm 已发却收不到」，一条可用的直连
	// 被两端各自等超时后废弃（线上 2026-10-07：双向探通成功、ack 已发，却整轮
	// 切换失败）。中继 ack 信号保留作兜底，先到先生效。
	pc, _ := conn.(*p2p.Conn) // 断言失败（非 P2P 连接，理论上不会发生）时仅退化为只等中继 ack
	goCtx, goCancel := context.WithCancel(h.ctx)
	defer goCancel()
	goReady := make(chan struct{}, 1) // 无人写入时该分支永不触发
	if pc != nil {
		go func() {
			if p2p.WaitMagic(goCtx, pc, p2p.GoMagic) {
				select {
				case goReady <- struct{}{}:
				default:
				}
			}
		}()
	}

	// 统一的切链动作：先经直连回 GO-ACK（操作员可能正在带内等它），再尽力走
	// 中继补发 confirm（操作员若还在等中继信号也能切），最后本端切链。
	swapNow := func() {
		goCancel() // 停掉带内等待者：切链后 conn 上是会话帧，不能再被它读走
		if pc != nil {
			if err := pc.SendMagic(p2p.GoAckMagic); err != nil {
				upgradeLog("host", "带内切换确认（GO-ACK）发送失败: "+err.Error())
			}
		}
		// 中继 confirm 兜底：与带内信号先到先生效，发送失败不再阻拦切链
		//（直连本身已验证可用，不该因中继抖动而废弃）。
		if err := h.sendControlRetry(3, time.Second, &proto.Control{Kind: proto.CtrlP2PConfirm, Note: "p2p"}); err != nil {
			upgradeLog("host", "中继切换确认发送失败（带内已发，继续切链）: "+err.Error())
		}
		h.applyUpgrade(conn)
	}

	upgradeLog("host", "打洞成功，等待操作员确认")
	select {
	case <-ack:
		upgradeLog("host", "收到操作员切换确认（中继 ack）")
		swapNow()
	case <-goReady:
		upgradeLog("host", "收到操作员切换确认（带内 GO）")
		swapNow()
	case <-time.After(ackWait):
		upgradeLog("host", "操作员未在预期时间内确认，保持中继")
		_ = conn.Close()
		h.ups.mu.Lock()
		if h.ups.pending == conn {
			h.ups.pending = nil
			h.ups.ack = nil
		}
		h.ups.mu.Unlock()
	case <-h.ctx.Done():
		_ = conn.Close()
	}
}

// applyUpgrade 把当前链路换成 P2P 并请求关键帧（新链路上的解码器需要从头起）。
func (h *HostSession) applyUpgrade(conn net.Conn) {
	old := h.lk.swap(conn, channel.KindP2P, "打洞成功，已热切换到 P2P 直连（数据不再经过服务器）")
	if old != nil {
		_ = old.Close()
	}
	h.markP2PActive() // 记录生效时刻：速断时 relink 据此触发防飘熔断
	h.forceKF.Store(true)
	h.flight.reset() // 中继链路的在途/延迟统计对新链路无意义
	h.rate.Reset()   // P2P 带宽与中继完全不同：回到初始档位，不带着中继时期的低档慢慢爬
	h.ups.mu.Lock()
	h.ups.pending = nil
	h.ups.ack = nil
	h.ups.stopped = true
	h.ups.mu.Unlock()
	upgradeLog("host", "已切换到 P2P 直连")
	if h.cfg.OnChannel != nil {
		h.cfg.OnChannel(channel.KindP2P, "打洞成功，已热切换到 P2P 直连")
	}
}

// onP2PAck 收到操作员的切换确认。
func (h *HostSession) onP2PAck() {
	h.ups.mu.Lock()
	ack := h.ups.ack
	h.ups.mu.Unlock()
	if ack != nil {
		select {
		case ack <- struct{}{}:
		default:
		}
	}
}

// sendControlRetry 发送一条控制指令，失败时按固定间隔重试最多 maxTimes 次。
//
// 为什么需要它：切换确认（CtrlP2PConfirm）等关键信令走中继，而中继链路在会话
// 抖动期可能瞬时丢包（日志里"链路断开后已自动重连"即此类窗口）。一次性发送失败
// 就整轮打洞作废，会让操作员空等 12s 退回中继、P2P 永远切不过去。重试可容忍瞬时
// 抖动、显著提高升级成功率；ctx 取消时立即中止（用户主动停止不再重发）。
func (h *HostSession) sendControlRetry(maxTimes int, interval time.Duration, c *proto.Control) error {
	if maxTimes < 1 {
		maxTimes = 1
	}
	var lastErr error
	for i := 0; i < maxTimes; i++ {
		if i > 0 {
			select {
			case <-h.ctx.Done():
				return fmt.Errorf("发送取消: %w", h.ctx.Err())
			case <-time.After(interval):
			}
		}
		if err := h.sendControl(c); err != nil {
			lastErr = err
			upgradeLog("host", fmt.Sprintf("控制指令发送失败（第 %d/%d 次），%s 后重试: %v", i+1, maxTimes, interval, err))
			continue
		}
		if i > 0 {
			upgradeLog("host", fmt.Sprintf("控制指令第 %d 次重试发送成功", i+1))
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("控制指令发送失败（未知原因）")
}

// sendControlRetry 发送一条控制指令，失败时按固定间隔重试最多 maxTimes 次。
//
// 与受助机侧的 sendControlRetry 完全对称：切换确认（CtrlP2PAck）走中继，而中继链路
// 在会话抖动期可能瞬时丢包。旧实现此处只用单次 sendControl 发确认——一旦唯一一次
// 确认因中继抖动丢失，受助机侧 8s 超时关闭自身 P2P 连接且不切链，操作员却已切到 P2P，
// 其心跳永远无人 ACK，约 20s 后 KCP 判死（与线上“P2P 通了十几秒又断”同源）。
// 重试可容忍瞬时中继抖动，让两端都稳定切到 P2P。ctx 取消时立即中止。
func (v *ViewerSession) sendControlRetry(maxTimes int, interval time.Duration, c *proto.Control) error {
	if maxTimes < 1 {
		maxTimes = 1
	}
	var lastErr error
	for i := 0; i < maxTimes; i++ {
		if i > 0 {
			select {
			case <-v.ctx.Done():
				return fmt.Errorf("发送取消: %w", v.ctx.Err())
			case <-time.After(interval):
			}
		}
		if err := v.sendControl(c); err != nil {
			lastErr = err
			upgradeLog("viewer", fmt.Sprintf("控制指令发送失败（第 %d/%d 次），%s 后重试: %v", i+1, maxTimes, interval, err))
			continue
		}
		if i > 0 {
			upgradeLog("viewer", fmt.Sprintf("控制指令第 %d 次重试发送成功", i+1))
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("控制指令发送失败（未知原因）")
}

// ---- 操作员侧：收到提议后同步打洞 ----

// handleP2POffer 收到受助机的同步打洞提议：立刻开始打洞。
//
// 必须**同时**打洞才有效：UDP 打洞的本质是"两端都主动往外发包，
// 让自己的 NAT 为对端开一个回程口子"。一端先发完停下、另一端才开始，
// 端口映射很可能已经老化，成功率会明显下降。
//
// 打通后**不立即切链**：受助机可能没打通（对称 NAT 下单向可达很常见），
// 单方面切过去只会把数据写进一条没人读的连接。先回 ack 登记意图，
// 等受助机的 CtrlP2PConfirm 再一起切。
func (v *ViewerSession) handleP2POffer() {
	v.ups.mu.Lock()
	if v.ups.busy || v.ups.stopped {
		v.ups.mu.Unlock()
		return
	}
	v.ups.busy = true
	v.ups.mu.Unlock()

	go func() {
		defer func() {
			v.ups.mu.Lock()
			v.ups.busy = false
			v.ups.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(v.ctx, v.punchBudget())
		defer cancel()
		v.notifyProgress("p2p", "受助机已发起 P2P 直连，正在同步打洞（最长 10 秒）…")
		conn, err := tryP2P(ctx, v.cfg, v.sig, v.sessionID, func(s string) { upgradeLog("viewer", s) })
		if err != nil {
			upgradeLog("viewer", "同步打洞失败: "+err.Error())
			v.notifyProgress("p2p", "P2P 打洞未成功，继续走服务器中继")
			return
		}
		v.notifyProgress("p2p", "P2P 打洞成功，等待受助机确认切换…")
		// 我这边通了：登记 pending 与确认通道，回 ack。
		confirm := make(chan struct{}, 1)
		v.ups.mu.Lock()
		if v.ups.stopped {
			v.ups.mu.Unlock()
			_ = conn.Close()
			return
		}
		v.ups.pending = conn
		v.ups.confirm = confirm
		v.ups.mu.Unlock()
		// 带内 GO：切换意图直接走刚验证过双向可达的直连（KCP ARQ 保证送达），
		// 不依赖中继——中继抖动曾把 ack 拦下，受助机等不到就整轮废弃可用直连。
		vpc, _ := conn.(*p2p.Conn) // 断言失败时仅退化为只走中继 ack
		if vpc != nil {
			if err := vpc.SendMagic(p2p.GoMagic); err != nil {
				upgradeLog("viewer", "带内切换信号（GO）发送失败: "+err.Error())
			}
		}
		goAck := make(chan struct{}, 1) // 无人写入时该分支永不触发
		goCtx, goCancel := context.WithCancel(v.ctx)
		defer goCancel()
		if vpc != nil {
			go func() {
				if p2p.WaitMagic(goCtx, vpc, p2p.GoAckMagic) {
					select {
					case goAck <- struct{}{}:
					default:
					}
				}
			}()
		}
		// 中继 ack 兜底：与带内 GO 承载同一个意图，双保险。
		if err := v.sendControlRetry(3, time.Second, &proto.Control{Kind: proto.CtrlP2PAck, Note: "p2p"}); err != nil {
			upgradeLog("viewer", "中继 ack 发送失败（带内 GO 已发，继续等待确认）: "+err.Error())
		}
		upgradeLog("viewer", "打洞成功，等待受助机切换确认")
		swapNow := func() {
			goCancel() // 停掉带内等待者：切链后 conn 上是会话帧
			old := v.lk.swap(conn, channel.KindP2P, "打洞成功，已热切换到 P2P 直连（数据不再经过服务器）")
			if old != nil {
				_ = old.Close()
			}
			v.markP2PActive() // 记录生效时刻：速断时 relink 据此触发防飘熔断
			v.ups.mu.Lock()
			v.ups.pending = nil
			v.ups.confirm = nil
			v.ups.stopped = true
			v.ups.mu.Unlock()
			upgradeLog("viewer", "已切换到 P2P 直连")
			if v.cfg.OnChannel != nil {
				v.cfg.OnChannel(channel.KindP2P, "打洞成功，已热切换到 P2P 直连")
			}
			// 关键帧不能省：视频编码的 P 帧依赖本链路上的参考帧，
			// 新链路没有历史，不补关键帧会先花屏一段时间。
			_ = v.RequestKeyframe()
		}
		select {
		case <-confirm:
			upgradeLog("viewer", "收到受助机切换确认（中继 confirm）")
			swapNow()
		case <-goAck:
			upgradeLog("viewer", "收到受助机切换确认（带内 GO-ACK）")
			swapNow()
		case <-time.After(confirmWait):
			upgradeLog("viewer", "受助机未确认切换（对端可能没打通），保持中继")
			_ = conn.Close()
			v.ups.mu.Lock()
			if v.ups.pending == conn {
				v.ups.pending = nil
				v.ups.confirm = nil
			}
			v.ups.mu.Unlock()
		case <-v.ctx.Done():
			_ = conn.Close()
		}
	}()
}

// onP2PConfirm 收到受助机的切换确认：它已切到 P2P，我们跟进。
func (v *ViewerSession) onP2PConfirm() {
	v.ups.mu.Lock()
	ch := v.ups.confirm
	v.ups.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// punchBudget 单次打洞预算。
func (h *HostSession) punchBudget() time.Duration {
	if h.cfg.P2PTimeout > 0 {
		return h.cfg.P2PTimeout
	}
	return p2p.DefHoleTimeout
}

func (v *ViewerSession) punchBudget() time.Duration {
	if v.cfg.P2PTimeout > 0 {
		return v.cfg.P2PTimeout
	}
	return p2p.DefHoleTimeout
}

// itoa 小整数转字符串（避免为一次日志拉进 strconv 的格式化开销）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
