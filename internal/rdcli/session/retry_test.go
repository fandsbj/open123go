// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
)

// stubConn 测试用空连接。
type stubConn struct{ net.Conn }

func (stubConn) Read([]byte) (int, error)         { return 0, nil }
func (stubConn) Write([]byte) (int, error)        { return 0, nil }
func (stubConn) Close() error                     { return nil }
func (stubConn) LocalAddr() net.Addr              { return nil }
func (stubConn) RemoteAddr() net.Addr             { return nil }
func (stubConn) SetDeadline(time.Time) error      { return nil }
func (stubConn) SetReadDeadline(time.Time) error  { return nil }
func (stubConn) SetWriteDeadline(time.Time) error { return nil }

func TestIsTransientRelinkErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"relay rejected (hard)", errors.Join(relay.ErrRelayRejected, errors.New("bad token")), false},
		{"wait timeout", signal.ErrWaitTimeout, false},
		{"connection reset", errors.New("Post keyexchange: read tcp: connection reset by peer"), true},
		{"dial error", errors.New("dial tcp: i/o timeout"), true},
		{"net timeout", &net.DNSError{IsTimeout: true, Err: "no such host"}, true},
		{"generic network", errors.New("read tcp 1.2.3.4:443: EOF"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isTransientRelinkErr(c.err); got != c.want {
				t.Fatalf("isTransientRelinkErr(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// TestDialRelayWithRetryNoRetryOnHardFail 鉴权被拒（relay.ErrRelayRejected）属于硬失败，
// 不应重试，应立刻透传错误（fix24：避免无意义的反复重拨）。
func TestDialRelayWithRetryNoRetryOnHardFail(t *testing.T) {
	old := dialRelayFn
	defer func() { dialRelayFn = old }()
	var calls int32
	dialRelayFn = func(_ context.Context, _ *Config, _ string) (net.Conn, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.Join(relay.ErrRelayRejected, errors.New("bad token"))
	}
	_, err := dialRelayWithRetry(context.Background(), &Config{RelayAddr: "x"}, "tok")
	if !errors.Is(err, relay.ErrRelayRejected) {
		t.Fatalf("期望 ErrRelayRejected，得到 %v", err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("硬失败应只尝试 1 次，实际 %d 次", n)
	}
}

// TestDialRelayWithRetryRetriesTransient 瞬态错误应重试直到成功，fix24 提高联通成功率。
func TestDialRelayWithRetryRetriesTransient(t *testing.T) {
	old := dialRelayFn
	defer func() { dialRelayFn = old }()
	var calls int32
	dialRelayFn = func(_ context.Context, _ *Config, _ string) (net.Conn, error) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			return nil, errors.New("read tcp: connection reset by peer") // 瞬态
		}
		return stubConn{}, nil // 第 3 次成功
	}
	c, err := dialRelayWithRetry(context.Background(), &Config{RelayAddr: "x"}, "tok")
	if err != nil {
		t.Fatalf("期望成功，得到 %v", err)
	}
	if c == nil {
		t.Fatal("期望非 nil 连接")
	}
	if n := atomic.LoadInt32(&calls); n != 3 {
		t.Fatalf("期望第 3 次成功，实际尝试 %d 次", n)
	}
}

// TestDialRelayWithRetryExhaustsOnPersistentTransient 持续瞬态错误应耗尽重试后返回最后错误。
func TestDialRelayWithRetryExhaustsOnPersistentTransient(t *testing.T) {
	old := dialRelayFn
	defer func() { dialRelayFn = old }()
	var calls int32
	dialRelayFn = func(_ context.Context, _ *Config, _ string) (net.Conn, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("i/o timeout")
	}
	start := time.Now()
	_, err := dialRelayWithRetry(context.Background(), &Config{RelayAddr: "x"}, "tok")
	if err == nil {
		t.Fatal("期望返回错误")
	}
	if n := atomic.LoadInt32(&calls); n != relayDialRetries {
		t.Fatalf("期望尝试 %d 次，实际 %d", relayDialRetries, n)
	}
	// 退避总时长应在一个合理范围内（relayDialBackoff 累加：1s+2s=3s）。
	if elapsed := time.Since(start); elapsed < 2*time.Second || elapsed > 6*time.Second {
		t.Fatalf("退避时长异常：%v", elapsed)
	}
}
