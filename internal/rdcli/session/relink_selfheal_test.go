// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// fix29 回归测试：relink 的配对登记是一次性的（keyHub 完成即删），两端独立重试
// 极易错过一次登记窗口。旧行为：ExchangeKey 一旦 ErrWaitTimeout 立即判"对端已
// 离线"并结束会话——而对端可能正卡在拨中继上（已取走我们的公钥、不会再登记
// 第二次），最终两端双双超时、会话死亡，受控端 UI 永远停在"会话仍在，操作员
// 重连即可自动恢复"。fix29 后：多容忍 relinkWaitRounds 轮，等对端重新登记再会合。

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
)

// healSignal 测试替身：第 keyMissCall 次 ExchangeKey 返回 ErrWaitTimeout
//（模拟错过一次登记窗口），其余返回真实对端公钥保证建会话成功。
type healSignal struct {
	mu           sync.Mutex
	keyCalls     int
	keyMissCall  int // 第几次 ExchangeKey 注入 ErrWaitTimeout（0=不注入）
	alwaysMiss   bool
	peer         *crypto.KeyPair
	addr         string
}

func newHealSignal(missCall int, alwaysMiss bool) *healSignal {
	kp, err := crypto.GenerateKeyPair()
	if err != nil {
		panic(err)
	}
	return &healSignal{peer: kp, keyMissCall: missCall, alwaysMiss: alwaysMiss}
}

func (s *healSignal) CreateSession(machineCode, sessionID string, hostPub []byte) error { return nil }
func (s *healSignal) RevokeSession(machineCode, sessionID string) error                 { return nil }

func (s *healSignal) Pair(machineCode, sessionID string) (*signal.PairResult, error) {
	return &signal.PairResult{Token: sessionID, RelayAddr: s.addr}, nil
}

func (s *healSignal) setRelayAddr(a string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addr = a
}

func (s *healSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keyCalls++
	if s.keyCalls == 1 {
		return s.peer.PublicBytes(), nil // 第 1 次=初始连接，必须成功
	}
	if s.alwaysMiss || (s.keyMissCall > 0 && s.keyCalls == s.keyMissCall) {
		return nil, signal.ErrWaitTimeout
	}
	return s.peer.PublicBytes(), nil
}

func (s *healSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	return nil, errors.New("P2P 未启用")
}

// drain 静默排空一条连接（模拟不发数据的受控端）。
func drain(c net.Conn) {
	if c != nil {
		_, _ = io.Copy(io.Discard, c)
	}
}

// TestViewerRelinkMissedPairingWindowRecovers 复现"控制端断了也不重连"：
// 链路死亡后 relink 的第一次 keyexchange 错过登记窗口（ErrWaitTimeout），
// fix29 必须多容忍几轮、等下一次登记重新会合，而不是立即结束会话。
func TestViewerRelinkMissedPairingWindowRecovers(t *testing.T) {
	oldTimeout := heartbeatTimeout
	heartbeatTimeout = 200 * time.Millisecond
	defer func() { heartbeatTimeout = oldTimeout }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relaySrv, err := relay.NewAuth("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()

	// keyCalls: 第 1 次=初始连接；第 2 次=relink 首轮 → 注入 ErrWaitTimeout。
	sig := newHealSignal(2, false)
	sig.setRelayAddr(relaySrv.Addr())

	// 初始受控端占住 token 第一端；viewer 拨入配成初始链路。
	hostConn1, err := relay.Dial(ctx, relaySrv.Addr(), "heal-test", "")
	if err != nil {
		t.Fatalf("初始受控端拨入失败: %v", err)
	}
	go drain(hostConn1)

	v, err := NewViewer(&Config{
		MachineCode: "MC-HEAL",
		SessionID:   "heal-test",
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	relinked := make(chan string, 4)
	v.cfg.OnChannel = func(k channel.Kind, reason string) {
		if strings.Contains(reason, "自动重连") {
			relinked <- reason
		}
	}
	if err := v.Start(); err != nil {
		t.Fatalf("viewer 启动失败: %v", err)
	}
	t.Cleanup(v.Stop)

	// 断开初始链路 → viewer relink：错过一次登记窗口后必须自愈。
	hostConn1.Close()
	// 稍后新的受控端拨入成为第二端（无论与 viewer 谁先到，中继都能配对）。
	go func() {
		time.Sleep(300 * time.Millisecond)
		c2, err := relay.Dial(ctx, relaySrv.Addr(), "heal-test", "")
		if err != nil {
			return
		}
		drain(c2)
	}()

	deadline := time.After(5 * time.Second)
	select {
	case <-relinked: // 自愈成功：链路断开后已自动重连
	case msg := <-v.Done():
		_ = msg
		t.Fatalf("错过一次配对窗口不应结束会话，实际结束，原因: %s", v.EndReason())
	case <-deadline:
		t.Fatal("relink 未在期限内自愈（ErrWaitTimeout 容忍轮可能退化为立即放弃）")
	}
}

// TestViewerRelinkWaitTimeoutStillEnds 护栏：对端真离线（keyexchange 永远
// ErrWaitTimeout）时，容忍轮耗尽后会话必须仍能干净结束，不能变成永久等待。
func TestViewerRelinkWaitTimeoutStillEnds(t *testing.T) {
	oldTimeout := heartbeatTimeout
	heartbeatTimeout = 200 * time.Millisecond
	defer func() { heartbeatTimeout = oldTimeout }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relaySrv, err := relay.NewAuth("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()

	// 初始连接成功（第 1 次 ExchangeKey 正常），此后 relink 永远等不到对端。
	sig := newHealSignal(2, false)
	sig.alwaysMiss = true // 除第 1 次外全部 ErrWaitTimeout
	sig.setRelayAddr(relaySrv.Addr())

	hostConn1, err := relay.Dial(ctx, relaySrv.Addr(), "heal-end-test", "")
	if err != nil {
		t.Fatalf("初始受控端拨入失败: %v", err)
	}
	go drain(hostConn1)

	v, err := NewViewer(&Config{
		MachineCode: "MC-HEAL-END",
		SessionID:   "heal-end-test",
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Start(); err != nil {
		t.Fatalf("viewer 启动失败: %v", err)
	}
	t.Cleanup(v.Stop)

	hostConn1.Close() // 触发链路死亡 → relink 全部轮次 ErrWaitTimeout → 应干净结束

	deadline := time.After(10 * time.Second)
	select {
	case <-v.Done():
		// 容忍轮耗尽后干净结束；原因应是明确的"失联/重连失败"，而非笼统断开
		if r := v.EndReason(); !strings.Contains(r, "失联") && !strings.Contains(r, "重连失败") {
			t.Fatalf("结束原因应记录失联详情，实际: %q", r)
		}
	case <-deadline:
		t.Fatal("对端真离线时会话应干净结束（容忍轮可能未设上限）")
	}
}
