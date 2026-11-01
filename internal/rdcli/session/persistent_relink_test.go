// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// 长期有效（固定）会话 relink 回归：受助机在操作员离线后不应自我撤销信令会话，
// 而应无限期等待其重连；临时会话维持约 2.5 分钟窗口后干净放弃。
//
// 这两类语义此前被 relink/finish 一视同仁（都按临时会话的窗口把会话自我销毁），
// 正是「长期密码」受助端开着、操作员离线几分钟再连却报「会话不存在」的根因。

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/signal"
)

// persistSignal 测试替身：ExchangeKey 永远返回 ErrWaitTimeout（模拟操作员离线、
// 信令侧在本轮没等到公钥），并记录 RevokeSession 调用次数，用于断言会话是否被撤销。
type persistSignal struct {
	mu      sync.Mutex
	revoked []string
	miss    bool
}

func (s *persistSignal) CreateSession(machineCode, sessionID string, hostPub []byte) error {
	return nil
}
func (s *persistSignal) RevokeSession(machineCode, sessionID string) error {
	s.mu.Lock()
	s.revoked = append(s.revoked, sessionID)
	s.mu.Unlock()
	return nil
}
func (s *persistSignal) Pair(machineCode, sessionID string) (*signal.PairResult, error) {
	return &signal.PairResult{Token: sessionID}, nil
}
func (s *persistSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	if s.miss {
		return nil, signal.ErrWaitTimeout
	}
	return nil, nil
}
func (s *persistSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	return nil, errors.New("P2P 未启用")
}
func (s *persistSignal) revokeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.revoked)
}

// newPersistentTestHost 构造一个最小初始化的受助机会话（不跑 Start，仅驱动 relink）：
// 直接注入 ctx / linkHolder / 机器码 / 会话 ID，使 relink 可被独立触发与断言。
func newPersistentTestHost(t *testing.T, persistent bool, sig Signal) *HostSession {
	return newPersistentTestHostWin(t, persistent, sig, 0)
}

// newPersistentTestHostWin 同上，但可指定 ReconnectWindow（0 取默认 5 分钟），
// 用于把「长期会话窗口到期即结束」的路径压缩到毫秒级来跑。
func newPersistentTestHostWin(t *testing.T, persistent bool, sig Signal, win time.Duration) *HostSession {
	t.Helper()
	cap := newScriptedCapturer(32, 32)
	h, err := NewHost(&Config{
		MachineCode:     testMachineCode,
		SessionID:       "PERSIST-TEST",
		Capturer:        cap,
		Persistent:      persistent,
		ReconnectWindow: win,
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.machineCode = testMachineCode
	h.sessionID = "PERSIST-TEST"
	c1, _ := net.Pipe()
	h.lk = newLinkHolder(c1, channel.KindRelay, "test")
	return h
}

// TestHostPersistentRelinkWaitsForever 核心回归：长期有效会话在操作员离线后应持续等待
// 重连（在 ReconnectWindow 内），既不撤销信令会话、也不结束会话（Done 保持打开）。
// 观察窗取 4s，落在默认 5 分钟窗口之内，且远大于临时会话的放弃时间（<1s）。
func TestHostPersistentRelinkWaitsForever(t *testing.T) {
	sig := &persistSignal{miss: true}
	h := newPersistentTestHost(t, true, sig)
	defer h.cancel() // 结束后让 relink 退出，避免 goroutine 泄漏

	go func() { _ = h.relink(h.lk.get()) }()

	// 4 秒的观察窗：临时会话会在此窗口内（<1s）干净结束并撤销；长期会话必须仍存活。
	select {
	case <-h.Done():
		t.Fatal("长期有效会话在重连窗口内不应结束（应继续等待操作员重连）")
	case <-time.After(4 * time.Second):
	}
	if got := sig.revokeCount(); got != 0 {
		t.Fatalf("长期有效会话（窗口内）不应撤销信令会话，实际撤销次数 %d", got)
	}
}

// TestHostPersistentRelinkGivesUpAfterWindow 长期会话不再是「无限期」等待：重连窗口
// （ReconnectWindow）耗尽后必须干净结束并撤销信令会话，让受助端复位为「未共享」，
// 而不是永远停在「共享中」、操作员却怎么都连不回来（用户实测的假活状态）。
func TestHostPersistentRelinkGivesUpAfterWindow(t *testing.T) {
	sig := &persistSignal{miss: true}
	// 把窗口压到数百毫秒，测试不必等默认的 5 分钟。
	h := newPersistentTestHostWin(t, true, sig, 300*time.Millisecond)
	defer h.cancel()

	// 复刻 recvLoop/sendLoop 的收尾语义：relink 返回 false → finish（撤销 + 关闭 Done）。
	go func() {
		if !h.relink(h.lk.get()) {
			h.finish()
		}
	}()

	select {
	case <-h.Done():
		// 窗口耗尽后应结束
	case <-time.After(5 * time.Second):
		t.Fatal("长期会话在重连窗口耗尽后仍未结束（受助端会一直卡在「共享中」）")
	}
	if got := sig.revokeCount(); got != 1 {
		t.Fatalf("长期会话窗口耗尽结束应恰好撤销一次信令会话，实际 %d", got)
	}
}

// TestHostTempRelinkGivesUp 护栏：临时会话在容忍窗口耗尽后必须干净结束并撤销信令会话，
// 不能变成永久等待（否则临时会话码长期可被重连，违背「用后作废」安全模型）。
func TestHostTempRelinkGivesUp(t *testing.T) {
	sig := &persistSignal{miss: true}
	h := newPersistentTestHost(t, false, sig)
	defer h.cancel()

	// 复刻 recvLoop 的收尾语义：relink 返回 false → finish（撤销 + 关闭 Done）。
	go func() {
		if !h.relink(h.lk.get()) {
			h.finish()
		}
	}()

	select {
	case <-h.Done():
		// 临时会话应在容忍窗口内结束
	case <-time.After(3 * time.Second):
		t.Fatal("临时会话应在容忍窗口内结束（relink 可能未正确放弃）")
	}
	if got := sig.revokeCount(); got != 1 {
		t.Fatalf("临时会话结束应恰好撤销一次信令会话，实际 %d", got)
	}
}
