// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"testing"
	"time"

	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/proto"
)

// TestHostViewerConnectedReflectsReconnect 回归「重连后按钮状态不变、看不出状态」：
// 受助机必须能在操作员断开时将 ViewerConnected 翻为 false（UI 据此提示“等待重连”），
// 操作员重连后翻回 true（UI 据此提示“操作员已连接”）。
//
// 旧逻辑把“链路断开等待重连”当致命错误写进 errs，受助机 UI 看到 error 就停掉轮询并
// 复位按钮，重连成功后界面再无变化，于是用户完全看不出连接状态。
func TestHostViewerConnectedReflectsReconnect(t *testing.T) {
	fx := startFixture(t, 64, 48, codec.FormatDeflate)
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })

	if !fx.host.ViewerConnected() {
		t.Fatal("操作员连上后 ViewerConnected 应为 true")
	}

	// 操作员断开：受助机应在数秒内检测到链路死亡并将状态翻为 false（等待重连）。
	fx.viewer.Stop()
	waitUntil(t, 8*time.Second, func() bool { return !fx.host.ViewerConnected() },
		"受助机未在超时内检测到操作员断开（ViewerConnected 未翻为 false）")

	// 操作员重连：复用同一会话 ID 的 viewer 重新连上，受助机 relink 完成后应翻回 true。
	viewer2, err := NewViewer(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode,
		RelayAddr:   fx.relay,
		Auth:        "test-secret",
	}, &inprocSignal{svc: fx.svc})
	if err != nil {
		t.Fatal(err)
	}
	defer viewer2.Stop()
	errViewer := make(chan error, 1)
	go func() { errViewer <- viewer2.Start() }()
	waitErr(t, errViewer, 20*time.Second, "viewer2 重连")

	waitUntil(t, 8*time.Second, func() bool { return fx.host.ViewerConnected() },
		"操作员重连后受助机 ViewerConnected 未翻回 true")
}

// TestHostMarksViewerDisconnectedOnCtrlSessionEnd 回归「操作员关闭后受助端仍长时间显示
// 共享中」：操作员关闭窗口时 viewer.Stop() 会**先**下发 CtrlSessionEnd（再去关链路）。
// 受助机此前静默忽略这条控制，只能等链路读错误才发现——半开链路（操作员休眠/断网）
// 下读可能阻塞数分钟，界面就一直显示「共享中」，而操作员其实早断了。
//
// 这里只发控制、不关链路，隔离断言「host 是否正确解析了 CtrlSessionEnd」：链路仍活，
// 状态若翻转，只可能来自这条控制消息（而非链路死亡路径）。
func TestHostMarksViewerDisconnectedOnCtrlSessionEnd(t *testing.T) {
	fx := startFixture(t, 64, 48, codec.FormatDeflate)
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	if !fx.host.ViewerConnected() {
		t.Fatal("操作员连上后 ViewerConnected 应为 true")
	}
	if err := fx.viewer.sendControl(&proto.Control{Kind: proto.CtrlSessionEnd}); err != nil {
		t.Fatalf("下发 CtrlSessionEnd 失败: %v", err)
	}
	waitUntil(t, 8*time.Second, func() bool { return !fx.host.ViewerConnected() },
		"受助机收到 CtrlSessionEnd 后未把 ViewerConnected 翻为 false（UI 会一直显示共享中）")
}
