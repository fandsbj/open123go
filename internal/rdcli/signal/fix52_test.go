// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// TestKeyHubExchangeCtxCancelCleansEntry fix52 核心：first（受助机长轮询）的客户端
// 在 second（操作员）到达前断开，服务端必须立即清场——否则 second 会拿到陈旧条目
// 「配对成功」，而 first 下一轮重新登记永远等不到 second，配对错位。
func TestKeyHubExchangeCtxCancelCleansEntry(t *testing.T) {
	h := newKeyHub()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, e := h.exchange(ctx, "code", []byte("hostpub"))
		done <- e
	}()
	// 等 first 登记并进入等待
	time.Sleep(20 * time.Millisecond)
	cancel() // first 还没等到 second，客户端断开
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatalf("ctx 取消应返回 context.Canceled，实际: %v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exchange 未在 ctx 取消后返回（清场逻辑疑似卡死）")
	}
	// 取消后应已清场：新 first 调用应重新登记并继续等待，而非误配对。
	h2 := make(chan []byte, 1)
	go func() {
		p, _ := h.exchange(context.Background(), "code", []byte("hostpub2"))
		h2 <- p
	}()
	select {
	case <-h2:
		t.Fatal("ctx 取消后条目应已清场，不应误配对")
	case <-time.After(100 * time.Millisecond):
		// 期望：新 first 仍在等待 second
	}
}

// TestKeyHubExchangeCtxPairedRace fix52 竞态收口：second 恰好完成配对（paired=true、
// close(done)）的瞬间 first 的 ctx 被取消，first 绝不能当成「被取消」清场后返回错误——
// 配对已成立，必须按成功返回，否则 second 继续走、first 重新登记而两端错位。
func TestKeyHubExchangeCtxPairedRace(t *testing.T) {
	h := newKeyHub()
	ctx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan []byte, 1)
	secondGo := make(chan struct{})

	go func() {
		// first 登记后在后台等待；我们在 second 完成后再取消 ctx。
		p, _ := h.exchange(ctx, "code", []byte("hostpub"))
		firstDone <- p
	}()

	go func() {
		<-secondGo
		// second 到达：取走 first 公钥并唤醒（paired=true + close(done)）。
		peer, err := h.exchange(context.Background(), "code", []byte("viewerpub"))
		if err != nil {
			t.Errorf("second 配对失败: %v", err)
		}
		if string(peer) != "hostpub" {
			t.Errorf("second 拿到的公钥应为 hostpub，实际 %q", peer)
		}
	}()

	time.Sleep(20 * time.Millisecond) // first 已登记
	close(secondGo)
	// second 完成配对后（paired 已置位）再取消 first 的 ctx，制造竞态窗口。
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case p := <-firstDone:
		if string(p) != "viewerpub" {
			t.Fatalf("paired 竞态下 first 应按成功返回 viewerpub，实际 %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first 在 paired 竞态下应成功返回，却卡死")
	}
}

// TestIsRoundAborted fix52：客户端侧超时 / ctx 取消必须被判为「本轮未应答」，
// 以便上层当瞬态重试（不报「公钥交换失败」）。
func TestIsRoundAborted(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"普通错误", errors.New("boom"), false},
		{"进程内取消", context.Canceled, true},
		{"客户端 deadline", context.DeadlineExceeded, true},
		{"包裹的超时", &timeoutErr{}, true},
	}
	for _, c := range cases {
		if got := isRoundAborted(c.err); got != c.want {
			t.Errorf("%s: isRoundAborted=%v want %v", c.name, got, c.want)
		}
	}
}

// timeoutErr 模拟 net.Error.Timeout() 为真（HTTP Client 超时报错形态）。
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "Client.Timeout exceeded while awaiting headers" }
func (timeoutErr) Timeout() bool    { return true }
func (timeoutErr) Temporary() bool  { return true }

// TestCandidateHubExchangeCtxCancel 候选 hub 同样需 ctx 清场（与 keyHub 对称）。
func TestCandidateHubExchangeCtxCancel(t *testing.T) {
	h := newCandidateHub()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, e := h.exchange(ctx, "tok", []net.UDPAddr{mustUDP(t, "1.2.3.4:5")})
		done <- e
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatalf("候选 ctx 取消应返回 context.Canceled，实际: %v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("候选 exchange 未在 ctx 取消后返回")
	}
}
