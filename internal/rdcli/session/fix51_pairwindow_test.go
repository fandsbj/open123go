// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// fix51 回归测试：「临时会话 ID 宣称 10 分钟内有效，实际约 1 分钟就失效」。
//
// 两个根因与对应用例：
//  1. 受助机首连的公钥交换只有一次机会——一轮（旧 60s）等不到操作员就整体失败并
//     撤销会话，实际配对窗口仅约 1 分钟，与 UI「10 分钟内有效」的宣称不符。
//     fix51 后按 PairWindow 多轮循环：错过轮（ErrWaitTimeout）与网关掐断
//     （ErrGatewayTimeout，nginx 504）都继续等，后续轮会合即成功
//     （TestHostStartToleratesLateOperatorAndGateway504）。
//  2. 窗口耗尽时的报错必须如实说明总等待时长，而不是旧的「请在约 1 分钟内」
//     （TestHostStartTimeoutMessageStatesFullWindow）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
)

// hostMissSignal 测试替身：前 missRounds 次 ExchangeKey 返回注入的错误
//（模拟操作员晚到 / 长轮询被网关掐断），其后交由 healSignal 返回真实公钥。
type hostMissSignal struct {
	healSignal
	missRounds int
	errs       []error // 依次注入的错误（不足时复用最后一个）
}

func (s *hostMissSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	s.mu.Lock()
	s.keyCalls++
	n := s.keyCalls
	s.mu.Unlock()
	if n <= s.missRounds {
		if len(s.errs) == 0 {
			return nil, signal.ErrWaitTimeout
		}
		e := s.errs[len(s.errs)-1]
		if n-1 < len(s.errs) {
			e = s.errs[n-1]
		}
		if e != nil {
			return nil, e
		}
	}
	return s.healSignal.ExchangeKey(token, myPub)
}

// newMissHost 起一个带替身信令的受助机会话（含本地中继），Start 放后台跑。
func newMissHost(t *testing.T, sig Signal) *HostSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	relaySrv, err := relay.NewAuth("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()
	sig.(*hostMissSignal).setRelayAddr(relaySrv.Addr())
	h, err := NewHost(&Config{
		MachineCode: "MC-FIX51",
		SessionID:   "fix51-host",
		RelayAddr:   relaySrv.Addr(),
		Capturer:    newScriptedCapturer(64, 64),
		Encoder:     codec.FormatDeflate,
		TileW:       32,
		TileH:       32,
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Stop)
	return h
}

// TestHostStartToleratesLateOperatorAndGateway504 首连错过两轮（一轮 408 等待超时、
// 一轮网关 504）后，第三轮必须会合成功——旧行为第一轮就判死并撤销会话。
func TestHostStartToleratesLateOperatorAndGateway504(t *testing.T) {
	sig := &hostMissSignal{
		healSignal: *newHealSignal(0, false),
		missRounds: 2,
		errs:       []error{signal.ErrWaitTimeout, signal.ErrGatewayTimeout},
	}
	// healSignal 的第 1 次必成功语义由 hostMissSignal 前置拦截覆盖，直接复用。
	h := newMissHost(t, sig)

	var waitNotices int
	h.cfg.OnProgress = func(stage, msg string) {
		if strings.Contains(msg, "正在等待操作员连接") {
			waitNotices++
		}
	}

	startErr := make(chan error, 1)
	go func() { startErr <- h.Start() }()

	// 替身立即返回（不真等 25s），Start 应很快穿过等待轮并成功返回
	//（Start 返回 nil = 会话建立成功，共享循环在其后继续）。
	select {
	case e := <-startErr:
		if e != nil {
			t.Fatalf("首连错过两轮后 Start 不应失败（fix51 多轮等待未生效）: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("替身立即返回，Start 5 秒内仍未建立会话（多轮等待疑似真实阻塞）")
	}
	if waitNotices < 2 {
		t.Fatalf("等待轮应经 OnProgress 透出「正在等待操作员连接」进度，实际 %d 次", waitNotices)
	}
}

// TestHostStartTimeoutMessageStatesFullWindow 窗口全耗尽（对端始终不出现）时，
// 报错必须说明真实总窗口（约 10 分钟）——不能回到旧的「约 1 分钟」文案。
// 替身立即返回 408，24 轮瞬间跑完，测试不会真等 10 分钟。
func TestHostStartTimeoutMessageStatesFullWindow(t *testing.T) {
	// missRounds 远大于 pairWaitRounds：所有轮次都立即返回 408（替身不真等），
	// 24 轮瞬间耗尽 → Start 失败。不用 alwaysMiss（healSignal 第 1 次必成功的
	// 语义会让替身在容忍轮后返回成功，破坏「全耗尽」场景）。
	sig := &hostMissSignal{
		healSignal: *newHealSignal(0, false),
		missRounds: pairWaitRounds + 10,
	}
	h := newMissHost(t, sig)

	startErr := make(chan error, 1)
	go func() { startErr <- h.Start() }()

	select {
	case e := <-startErr:
		if !strings.Contains(e.Error(), "10m0s") && !strings.Contains(e.Error(), "10 分钟") {
			t.Fatalf("超时报错应说明约 10 分钟的总窗口，实际: %v", e)
		}
		if strings.Contains(e.Error(), "1 分钟") {
			t.Fatalf("超时报错仍在宣称旧的「1 分钟」窗口: %v", e)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("替身立即返回超时，Start 应很快失败（多轮循环疑似在真实等待）")
	}
}
