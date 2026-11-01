// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRateLimiterBanClearsWindow 精确验证 fix53 的核心语义：触发封禁时**清空窗口计数**，
// 使封禁成为「干净的冷却期」。封禁到期后立即恢复放行，而非因旧计数仍在窗口内而立即再封。
//
// 对比旧实现（不清空）：机器码 1 小时窗口内累计仍 ≥max，封禁到期会立刻再次封禁，
// 实际被封时间可逼近 1 小时，与「封禁 5 分钟」文案严重不符，造成「越重试越被封」。
func TestRateLimiterBanClearsWindow(t *testing.T) {
	l := newRateLimiter(time.Hour, 3, 5*time.Minute)
	key := "mc-clear"
	t0 := time.Now()

	for i := 0; i < 3; i++ {
		if ok, _ := l.allow(key, t0); !ok {
			t.Fatalf("前 3 次应放行，第 %d 次被拒", i+1)
		}
	}
	// 第 4 次触发封禁。
	if ok, _ := l.allow(key, t0); ok {
		t.Fatal("满额后第 4 次应封禁")
	}
	// 封禁期内拒绝。
	if ok, _ := l.allow(key, t0.Add(time.Minute)); ok {
		t.Fatal("封禁期内应拒绝")
	}
	// 封禁到期（5min+1s）：旧计数已被清空，窗口全新，立即放行。
	if ok, _ := l.allow(key, t0.Add(5*time.Minute+time.Second)); !ok {
		t.Fatal("封禁到期且窗口已清空，应立即恢复放行")
	}
}

// TestDefaultRateLimitConfig 验证出厂默认阈值：建立类 120/小时、等待轮询类 1000/小时。
// 这两个值是「正常长期使用 + 容忍多轮重试」与「挡住纯 DoS」之间的平衡（fix53 拆分桶）。
func TestDefaultRateLimitConfig(t *testing.T) {
	c := DefaultRateLimitConfig()
	if c.MCPairMax != 120 || c.MCPairWindow != time.Hour {
		t.Fatalf("建立类默认应为 120/小时，got %d/%v", c.MCPairMax, c.MCPairWindow)
	}
	if c.MCWaitMax != 1000 || c.MCWaitWindow != time.Hour {
		t.Fatalf("等待轮询类默认应为 1000/小时，got %d/%v", c.MCWaitMax, c.MCWaitWindow)
	}
	if c.IPMax != 1000 || c.IPWindow != time.Minute {
		t.Fatalf("IP 默认应为 1000/分钟，got %d/%v", c.IPMax, c.IPWindow)
	}
}

// TestGuardMachineSplitBuckets 验证「建立类」与「等待轮询类」是**独立桶**：
// 受助机首连的多轮 keyexchange 只消耗「等待类」桶（mcWaitLimit），不应波及
// /api/session/create、/api/pair 使用的「建立类」桶（mcLimit）。否则正常多轮重试就能
// 把 120/小时 的建立额度打满，导致操作员配对即被 429 误封（fix53 修复的根因）。
func TestGuardMachineSplitBuckets(t *testing.T) {
	svc := NewService("relay.test:18443", nil, "", "relay.test:18443")
	svc.SetRateLimits(RateLimitConfig{
		IPWindow:     time.Minute, IPMax: 1 << 30, IPBlock: time.Minute,
		MCPairWindow: time.Hour, MCPairMax: 2, MCPairBlock: 5 * time.Minute,
		MCWaitWindow: time.Hour, MCWaitMax: 5, MCWaitBlock: 5 * time.Minute,
	})
	mc := "MC-split"

	// 同一机器码打满「等待类」桶（keyexchange/candidate 用 guardMachineWait）。
	for i := 0; i < 5; i++ {
		if !svc.guardMachineWait(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc) {
			t.Fatalf("等待类第 %d 次应放行", i+1)
		}
	}
	if svc.guardMachineWait(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc) {
		t.Fatal("等待类第 6 次应被限流")
	}
	// 但「建立类」桶是独立的：同一机器码仍可正常放行（不会被等待类的封禁牵连）。
	if !svc.guardMachine(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc) {
		t.Fatal("等待类被打满不应波及建立类桶")
	}
	// 反向也成立：建立类打满不影响等待类（用新机器码隔离 IP 桶，仅验证两机器码桶互不串）。
	mc2 := "MC-split-2"
	for i := 0; i < 2; i++ {
		if !svc.guardMachine(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc2) {
			t.Fatalf("建立类第 %d 次应放行", i+1)
		}
	}
	if svc.guardMachine(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc2) {
		t.Fatal("建立类第 3 次应被限流")
	}
	if !svc.guardMachineWait(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), mc2) {
		t.Fatal("建立类被打满不应波及等待类桶")
	}
}

// TestClientRateLimitedError 验证客户端 doCtx 把 429 解析成 *RateLimitedError：
// 优先读响应头 Retry-After，JSON 的 retry_after 作为兜底；携带的原因文本被保留，
// 且 errors.Is(err, ErrRateLimited) 命中，便于上层 errors.As/Is 识别（fix53）。
func TestClientRateLimitedError(t *testing.T) {
	const reason = "该机器码配对轮询过于频繁，已临时禁用 5 分钟，请稍后重试"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "137")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": false, "rate_limited": true, "retry_after": 137, "error": reason,
		})
	}))
	defer ts.Close()

	c := NewClient(ts.URL, "")
	err := c.doCtx(context.Background(), "/api/keyexchange", map[string]string{"token": "x"}, nil)
	if err == nil {
		t.Fatal("429 应返回错误")
	}
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("429 应返回 *RateLimitedError，实际 %v", err)
	}
	if rl.RetryAfter != 137 {
		t.Fatalf("RetryAfter 应为 137，got %d", rl.RetryAfter)
	}
	if !errors.Is(err, ErrRateLimited) {
		t.Fatal("errors.Is(err, ErrRateLimited) 应命中")
	}
	if rl.Reason != reason {
		t.Fatalf("原因文本应被保留，got %q", rl.Reason)
	}
}

// TestClientRateLimitedErrorNoHeader 验证无 Retry-After 头时，从 JSON 的 retry_after 兜底解析。
func TestClientRateLimitedErrorNoHeader(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": false, "retry_after": 42, "error": "限流",
		})
	}))
	defer ts.Close()

	c := NewClient(ts.URL, "")
	err := c.doCtx(context.Background(), "/api/keyexchange", map[string]string{"token": "x"}, nil)
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("无头时也应返回 *RateLimitedError，实际 %v", err)
	}
	if rl.RetryAfter != 42 {
		t.Fatalf("应从 JSON retry_after 取 42，got %d", rl.RetryAfter)
	}
}
