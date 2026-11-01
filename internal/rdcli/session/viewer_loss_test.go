// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
)

// lossSignal 测试替身：Pair 第二次起返回失败（模拟受控端已彻底离线，
// keyexchange 永远等不到对端），ExchangeKey 用真实密钥对的公钥保证
// crypto.NewSession 能正常建会话。
type lossSignal struct {
	mu        sync.Mutex
	pairCalls int
	addr      string
	peer      *crypto.KeyPair
}

func newLossSignal() *lossSignal {
	kp, err := crypto.GenerateKeyPair()
	if err != nil {
		panic(err)
	}
	return &lossSignal{peer: kp}
}

func (s *lossSignal) CreateSession(machineCode, sessionID string, hostPub []byte) error { return nil }
func (s *lossSignal) RevokeSession(machineCode, sessionID string) error                 { return nil }

func (s *lossSignal) Pair(machineCode, sessionID string) (*signal.PairResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairCalls++
	if s.pairCalls >= 2 {
		return nil, errors.New("offline")
	}
	return &signal.PairResult{Token: sessionID, RelayAddr: s.addr}, nil
}

func (s *lossSignal) setRelayAddr(a string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addr = a
}

func (s *lossSignal) ExchangeKey(token string, myPub []byte) ([]byte, error) {
	return s.peer.PublicBytes(), nil
}

func (s *lossSignal) ExchangeCandidate(token string, addrs []string) ([]net.UDPAddr, error) {
	return nil, errors.New("P2P 未启用")
}

// TestViewerSilentRelayLinkDetected 复现"受控端失联后主控端无感知"：
//
// 受控端的中继连接静默（连接在、但永不来数据——对应断电/拔网线的 TCP 半开场景，
// 此时读错误永远不会来）。viewer 必须靠读超时在 heartbeatTimeout 内判定失联：
// 先通知上层"正在重连"（前端状态栏），随后因重连配对无人应答而干净结束会话，
// 且结束原因如实记录（而不是笼统的"连接已断开"）。
//
// 回归护栏：读超时若退回"只挂 P2P 链路"（本次修复前的行为），本测试的读会永远
// 阻塞，5 秒后超时失败。
func TestViewerSilentRelayLinkDetected(t *testing.T) {
	// 缩短死活判定窗口加速测试；包内无并行测试，改包级变量安全。
	oldTimeout := heartbeatTimeout
	heartbeatTimeout = 300 * time.Millisecond
	defer func() { heartbeatTimeout = oldTimeout }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relaySrv, err := relay.NewAuth("127.0.0.1:0", "")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()

	sig := newLossSignal()
	sig.setRelayAddr(relaySrv.Addr())

	// 伪造受控端：先占住中继 token 的"第一端"，随后只静默排水、永不发数据。
	// viewer 随后拨入成为第二端，与它配成一条"半开"链路。
	hostConn, err := relay.Dial(ctx, relaySrv.Addr(), "loss-test", "")
	if err != nil {
		t.Fatalf("伪造受控端拨入中继失败: %v", err)
	}
	defer hostConn.Close()
	go func() { _, _ = io.Copy(io.Discard, hostConn) }() // 排空 viewer 发来的心跳/帧

	v, err := NewViewer(&Config{
		MachineCode: "MC-TEST-HOST",
		SessionID:   "loss-test",
		Auth:        "",
	}, sig)
	if err != nil {
		t.Fatal(err)
	}
	rec := make(chan string, 4)
	v.cfg.OnReconnecting = func(reason string) { rec <- reason }
	if err := v.Start(); err != nil {
		t.Fatalf("viewer 启动失败: %v", err)
	}
	t.Cleanup(v.Stop)

	deadline := time.After(5 * time.Second)
	select {
	case msg := <-rec:
		if !strings.Contains(msg, "重连") {
			t.Fatalf("失联通知文案异常: %q", msg)
		}
	case <-deadline:
		t.Fatal("静默中继链路未在超时内触发失联检测（读超时可能退化为只挂 P2P）")
	}
	select {
	case <-v.Done():
	case <-deadline:
		t.Fatal("重连失败后会话应干净结束（Done 关闭）")
	}
	if r := v.EndReason(); !strings.Contains(r, "重连失败") {
		t.Fatalf("结束原因应记录重连失败详情，实际: %q", r)
	}
}
