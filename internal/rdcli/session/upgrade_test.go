// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"testing"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/proto"
)

// TestRelayUpgradeToP2P 中继热升级回归：两端都上线后，受助机先发同步打洞提议、
// 双方同时打洞，会话必须搬到 P2P 直连，且数据在新链路上继续流动。
//
// 这是「打洞从未成功过」（线上实测复现）的回归守卫：旧实现先自己打洞、
// 成功后才发提议——而打洞的候选交换要等操作员发布候选，操作员只有收到
// 提议才开始打洞。双方互等，候选交换 100% 超时。
func TestRelayUpgradeToP2P(t *testing.T) {
	fx := startFixture(t, 320, 240, codec.FormatDeflate, true)

	// 受助机主导升级（upgradeFirst=800ms + 打洞耗时），等它先切换。
	waitUntil(t, 30*time.Second, func() bool {
		k, _ := fx.host.lk.info()
		return k == channel.KindP2P
	}, "受助机未在预期时间内热切换到 P2P")
	// 操作员在收到切换确认后跟进。
	waitUntil(t, 10*time.Second, func() bool {
		k, _ := fx.viewer.lk.info()
		return k == channel.KindP2P
	}, "操作员未在预期时间内热切换到 P2P")

	// 切换后数据必须继续流动：改一个像素，操作员应在新链路上收到帧。
	// （静态画面不发增量，所以这里的帧只能来自切换后的关键帧/变化帧。）
	fx.cap.fill(0, 0, 10, 10, 0xAA)
	fx.waitFrame(t, 10*time.Second, func(f *proto.Frame) bool { return true })
}

// TestP2PDeadLinkRelinkAndReupgrade P2P 死链恢复回归：
// 操作员端消失（UDP 对端关闭，无任何断开信号）后，受助机必须靠心跳超时
// 检测到死链并自动 relink 回中继；新操作员重连后必须能**再次**打洞升级。
//
// 守卫的两个历史缺陷：
//  1. P2P/KCP 对端消失后读写都不报错，受助机永远卡在死链上——徽标仍是 P2P、
//     帧往黑洞发，新操作员只能走中继（两端状态不对称）。
//  2. 切换成功曾把 ups.stopped 置 true 且永不复位：重连后两端回到中继，
//     也永远不会再发起打洞（「重连几次之后 P2P 再也打不通」）。
func TestP2PDeadLinkRelinkAndReupgrade(t *testing.T) {
	// 缩短心跳参数，避免测试等 12 秒的真实超时。
	oldEvery, oldTimeout := heartbeatEvery, heartbeatTimeout
	heartbeatEvery, heartbeatTimeout = 150*time.Millisecond, 800*time.Millisecond
	t.Cleanup(func() { heartbeatEvery, heartbeatTimeout = oldEvery, oldTimeout })

	fx := startFixture(t, 320, 240, codec.FormatDeflate, true)
	waitUntil(t, 30*time.Second, func() bool {
		k, _ := fx.host.lk.info()
		return k == channel.KindP2P
	}, "受助机未在预期时间内热切换到 P2P")
	waitUntil(t, 10*time.Second, func() bool {
		k, _ := fx.viewer.lk.info()
		return k == channel.KindP2P
	}, "操作员未在预期时间内热切换到 P2P")

	// 模拟操作员端瞬间消失：直接 Stop（关闭 UDP 套接字，对端收不到任何通知）。
	fx.viewer.Stop()

	// 受助机必须在心跳超时内检测到死链。注意：检测到之后 relink 会阻塞在
	// ExchangeKey 等操作员重连，切换到中继发生在新操作员配对之后，所以
	// 这里的断言放在新 viewer 启动之后做。
	const auth = "test-secret"
	viewer2, err := NewViewer(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode,
		RelayAddr:   fx.host.cfg.RelayAddr,
		Auth:      auth,
		P2P:       true,
	}, &inprocSignal{svc: fx.svc})
	if err != nil {
		t.Fatal(err)
	}
	viewer2.FrameHandler = func(f *proto.Frame) { push(fx.frames, f) }
	t.Cleanup(viewer2.Stop)
	errViewer2 := make(chan error, 1)
	go func() { errViewer2 <- viewer2.Start() }()
	waitErr(t, errViewer2, 20*time.Second, "viewer2 重连启动")

	// 受助机应已 relink 回中继（与新操作员配对成功）。
	waitUntil(t, 20*time.Second, func() bool {
		k, _ := fx.host.lk.info()
		return k == channel.KindRelay
	}, "受助机未在预期时间内 relink 回中继（P2P 死链未检测或配对失败）")
	waitUntil(t, 10*time.Second, func() bool {
		k, _ := viewer2.lk.info()
		return k == channel.KindRelay
	}, "新操作员未走中继建立链路")

	// relink 会重启打洞循环：两端应再次升级到 P2P。
	waitUntil(t, 30*time.Second, func() bool {
		k, _ := fx.host.lk.info()
		return k == channel.KindP2P
	}, "重连后受助机未再次升级到 P2P（ups.stopped 未重置？）")
	waitUntil(t, 10*time.Second, func() bool {
		k, _ := viewer2.lk.info()
		return k == channel.KindP2P
	}, "重连后新操作员未再次升级到 P2P")

	// 新链路上数据必须继续流动。
	fx.cap.fill(0, 0, 10, 10, 0xBB)
	fx.waitFrame(t, 10*time.Second, func(f *proto.Frame) bool { return true })
}

// TestViewerEndsOnSessionEndControl 会话结束通知回归（Fix 3）：
// 受助机停止共享时应经链路下发 CtrlSessionEnd，操作员收到后立即干净收尾
// （Done 关闭），而不是卡在 keyexchange 等待对端 60s——这正是"受控端停止后
// 控制端独立界面无状态、不关闭"的根因。
//
// 直接走 host.sendControl 下发该消息（与 host.Stop 下发的同一条），隔离关闭链路的
// 竞态，精确验证"收到即结束"这一核心行为。
func TestViewerEndsOnSessionEndControl(t *testing.T) {
	fx := startFixture(t, 320, 240, codec.FormatDeflate, false) // 中继链路，不触发 P2P 升级

	// 受助机下发结束控制（host.Stop 走的就是这一条）。
	if err := fx.host.sendControl(&proto.Control{Kind: proto.CtrlSessionEnd}); err != nil {
		t.Fatalf("下发结束控制失败: %v", err)
	}

	// 操作员必须在很短时间内结束会话：Done 关闭即代表 recvLoop 干净退出，
	// app 层据此立即通知前端关闭独立窗口。超时即说明仍卡在重连黑洞。
	waitUntil(t, 5*time.Second, func() bool {
		select {
		case <-fx.viewer.Done():
			return true
		default:
			return false
		}
	}, "操作员未在收到 CtrlSessionEnd 后结束会话（独立窗口会一直无状态）")
}
