// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// fix50 回归测试：「很多次卡在『配对成功，正在交换端到端加密公钥…』，需要重新共享」。
//
// 三个根因与对应用例：
//  1. viewer.Start 的公钥交换只有一次机会——受助端正处在「检测死链 → relink 重新
//     登记」窗口时，首轮 60s 等不到即整体失败。fix50 后容忍 relinkWaitRounds 轮，
//     次轮会合即成功（TestViewerStartToleratesMissedKeyRound）。
//  2. 受助机对中继（TCP 半开）死链感知极慢——recvLoop 原本只对 P2P 挂读超时，
//     操作员静默消失（休眠/断网）后受助机抱着死链几分钟不 relink，期间每次重连
//     的操作员都在 keyexchange 处干等。fix50 后：链路上见过对端数据（桥已建立）
//     再挂 heartbeatTimeout，静默即判死（TestHostRelayHalfOpenLinkDetected）。
//  3. 会话结束后信令条目残留——操作员 Pair 依旧「成功」随后必然干等超时，只能
//     重新共享。fix50 后 finish() 撤销条目（TestHostFinishRevokesSignalSession）。

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// ---- 用例 1：viewer.Start 公钥交换错过首轮后应会合 ----

// startMissSignal ExchangeKey 第 1 次返回 ErrWaitTimeout（模拟受助端尚未登记），
// 第 2 次起交由内嵌 healSignal 返回真实公钥（保证建会话成功）。
type startMissSignal struct {
	healSignal
	calls int
}

func (s *startMissSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	if n == 1 {
		return nil, signal.ErrWaitTimeout
	}
	return s.healSignal.ExchangeKey(token, myPub)
}

func TestViewerStartToleratesMissedKeyRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relaySrv, err := relay.NewAuth("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()

	sig := &startMissSignal{healSignal: *newHealSignal(0, false)}
	sig.setRelayAddr(relaySrv.Addr())

	v, err := NewViewer(&Config{
		MachineCode: "MC-FIX50",
		SessionID:   "fix50-start",
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	var waits int
	v.cfg.OnProgress = func(stage, msg string) {
		if strings.Contains(msg, "继续等待") {
			waits++
		}
	}
	// 旧行为：首轮 ErrWaitTimeout 立即返回「公钥交换失败」。
	// fix50 行为：容忍轮内重新登记并会合，Start 成功。
	if err := v.Start(); err != nil {
		t.Fatalf("公钥交换错过首轮后 Start 应自愈成功，实际失败: %v", err)
	}
	t.Cleanup(v.Stop)
	if waits == 0 {
		t.Fatal("重试期间应上报「继续等待」进度，实际没有")
	}
}

// ---- 用例 2：中继半开链路（见过数据后静默）必须被判死 ----

func TestHostRelayHalfOpenLinkDetected(t *testing.T) {
	oldTimeout := heartbeatTimeout
	heartbeatTimeout = 300 * time.Millisecond
	defer func() { heartbeatTimeout = oldTimeout }()

	fx := startFixture(t, 64, 64, codec.FormatDeflate, false)
	// 等首帧到达：桥已建立、host recvLoop 已「见过对端数据」。
	select {
	case <-fx.frames:
	case <-time.After(5 * time.Second):
		t.Fatal("未收到首帧，夹具未就绪")
	}

	// 换入一条「发过一帧后永久静默且不关闭」的半开链路。
	// 不能用 Close 模拟——关闭会产生 EOF/读错误，那是旧机制就能感知的路径；
	// 这里验证的正是 fix50 的静默超时判定（半开 TCP 的真实表现）。
	pipeHost, pipeFar := net.Pipe()
	old := fx.host.lk.swap(pipeHost, channel.KindRelay, "test-halfopen")
	_ = old.Close() // 关旧链路让 recvLoop 尽快切到新链路
	go func() {
		_ = transport.WriteFrame(pipeFar, []byte("garbage-not-encrypted"))
		<-make(chan struct{}) // 之后永久静默（永不关闭、永不读）
	}()

	// fix50：见过对端数据后，静默超过 heartbeatTimeout 即判死 → relink 前
	// recvLoop 先 report「接收失败」。旧行为下这条静默链路永远读不超时。
	deadline := time.After(5 * time.Second)
	select {
	case err := <-fx.host.Errs:
		if !strings.Contains(err.Error(), "接收失败") {
			t.Fatalf("应先收到接收失败报告，实际: %v", err)
		}
	case <-deadline:
		t.Fatal("半开中继链路未在期限内被判死（fix50 读超时未生效）")
	}
}

// ---- 用例 3：会话真正结束时必须撤销信令条目 ----

func TestHostFinishRevokesSignalSession(t *testing.T) {
	fx := startFixture(t, 64, 64, codec.FormatDeflate, false)

	// 夹具的 host 已经 Start 成功：信令条目应已登记、Pair 可达。
	if _, err := fx.svc.Server.Pair(testMachineCode, testCode); err != nil {
		t.Fatalf("会话 %s 应已在信令侧登记且可配对，实际 Pair 失败: %v", testCode, err)
	}

	fx.host.Stop() // 触发 finish()（恰好一次）

	// fix50：finish 必须撤销信令条目——否则操作员对已死会话 Pair 依旧「成功」，
	// 随后在公钥交换处干等 60s×N，用户被迫重新共享。撤销后 Pair 立即失败。
	if _, err := fx.svc.Server.Pair(testMachineCode, testCode); err == nil {
		t.Fatal("会话结束后 Pair 仍成功：信令条目未被撤销（fix50 finish RevokeSession 未生效）")
	} else if !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("Pair 失败原因应是「会话不存在」，实际: %v", err)
	}
}
