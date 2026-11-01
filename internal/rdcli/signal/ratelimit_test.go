// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRateLimiterSlidingWindow 验证滑动窗口「窗口内不超过 max 次」的精确语义：
// 窗口外旧时间戳会被裁剪从而放行；窗口内累计达上限则封禁。
func TestRateLimiterSlidingWindow(t *testing.T) {
	l := newRateLimiter(time.Minute, 3, 5*time.Minute)
	key := "ipA"
	t0 := time.Now()

	// 前两次放行（未满），第 3 次(t0+30s)使窗口内累计达到 3（满）。
	if ok, _ := l.allow(key, t0); !ok {
		t.Fatal("第 1 次应放行")
	}
	if ok, _ := l.allow(key, t0); !ok {
		t.Fatal("第 2 次应放行")
	}
	if ok, _ := l.allow(key, t0.Add(30*time.Second)); !ok {
		t.Fatal("第 3 次应放行")
	}
	// t0+61s：最早的两次(t0)已滑出 1 分钟窗口，窗口内只剩 1 次 + 本次 = 2 < 3 → 放行。
	if ok, _ := l.allow(key, t0.Add(61*time.Second)); !ok {
		t.Fatal("滑动窗口裁剪后旧计数应被丢弃，应放行")
	}
	// 紧接着再两次(t0+61s)：第 5 次使窗口内累计满额(3)，第 6 次超限封禁。
	if ok, _ := l.allow(key, t0.Add(61*time.Second)); !ok {
		t.Fatal("第 5 次应放行（窗口内满额）")
	}
	ok, wait := l.allow(key, t0.Add(61*time.Second))
	if ok || wait < 5*time.Minute {
		t.Fatalf("窗口满额后第 6 次应封禁，got ok=%v wait=%v", ok, wait)
	}
}

// TestRateLimiterIPBan 验证 IP 维度（1 分钟 1000 次 / 超封 5 分钟）的真实阈值。
func TestRateLimiterIPBan(t *testing.T) {
	l := newRateLimiter(time.Minute, 1000, 5*time.Minute)
	key := "203.0.113.9"
	t0 := time.Now()

	for i := 0; i < 1000; i++ {
		if ok, _ := l.allow(key, t0); !ok {
			t.Fatalf("第 %d 次应仍在限额内", i+1)
		}
	}
	// 第 1001 次：触发封禁。
	ok, wait := l.allow(key, t0)
	if ok || wait < 5*time.Minute {
		t.Fatalf("IP 超 1000 次应封禁 5 分钟，got ok=%v wait=%v", ok, wait)
	}
	// 封禁期内（t0+1min，仍在 5min 封禁内）直接拒绝。
	if ok, _ = l.allow(key, t0.Add(time.Minute)); ok {
		t.Fatal("封禁期内任何请求都应被拒")
	}
	// 封禁到期（t0+5min+1s，且 1min 窗口已滑出）恢复。
	if ok, _ = l.allow(key, t0.Add(5*time.Minute+time.Second)); !ok {
		t.Fatal("封禁到期且窗口滑出后应恢复放行")
	}
}

// TestRateLimiterMachineBan 验证机器码维度（1 小时 120 次 / 超封 5 分钟）。
func TestRateLimiterMachineBan(t *testing.T) {
	l := newRateLimiter(time.Hour, 120, 5*time.Minute)
	mc := "ABC123DEF456"
	t0 := time.Now()

	for i := 0; i < 120; i++ {
		if ok, _ := l.allow(mc, t0); !ok {
			t.Fatalf("第 %d 次应仍在限额内", i+1)
		}
	}
	ok, wait := l.allow(mc, t0)
	if ok || wait < 5*time.Minute {
		t.Fatalf("机器码超 120 次应封禁 5 分钟，got ok=%v wait=%v", ok, wait)
	}
	// 封禁期内（t0+1min，仍在 5min 封禁内）拒绝。
	if ok, _ = l.allow(mc, t0.Add(time.Minute)); ok {
		t.Fatal("封禁期内应拒绝")
	}
	// 5 分钟封禁解除后：封禁是「干净冷却期」——触发封禁时已清空窗口计数（fix53），
	// 故封禁期满即开启全新计数窗口，本次请求应放行（而非「连续被封一整小时」）。
	if ok, _ = l.allow(mc, t0.Add(5*time.Minute+time.Second)); !ok {
		t.Fatal("封禁到期且已清空窗口计数，应恢复放行（干净冷却期语义）")
	}
	// 重置窗口后，再连续打满 120 次才会再次封禁（同一小时内，但计数已重置）。
	for i := 0; i < 119; i++ {
		if ok, _ = l.allow(mc, t0.Add(5*time.Minute+time.Second)); !ok {
			t.Fatalf("封禁后重置窗口，第 %d 次应放行", i+1)
		}
	}
	ok, wait = l.allow(mc, t0.Add(5*time.Minute+time.Second))
	if ok || wait < 5*time.Minute {
		t.Fatalf("重置窗口再次打满后应再次封禁，got ok=%v wait=%v", ok, wait)
	}
	// 该次封禁到期后，窗口再次清空，恢复放行（验证「干净冷却期」可重复）。
	if ok, _ = l.allow(mc, t0.Add(10*time.Minute+time.Second)); !ok {
		t.Fatal("第二次封禁到期后应恢复放行")
	}
}

// TestRateLimiterDistinctKeys 验证不同 key 互不干扰（IP 与机器码是独立桶）。
func TestRateLimiterDistinctKeys(t *testing.T) {
	l := newRateLimiter(time.Minute, 2, 5*time.Minute)
	t0 := time.Now()
	// ip1 打满封禁。
	if ok, _ := l.allow("ip1", t0); !ok {
		t.Fatal("ip1 第1次应放行")
	}
	if ok, _ := l.allow("ip1", t0); !ok {
		t.Fatal("ip1 第2次应放行")
	}
	if ok, _ := l.allow("ip1", t0); ok {
		t.Fatal("ip1 第3次应封禁")
	}
	// ip2 不应受 ip1 封禁影响。
	if ok, _ := l.allow("ip2", t0); !ok {
		t.Fatal("ip2 不应被 ip1 的封禁牵连")
	}
}

// TestClientIP 验证 clientIP 的提取优先级：X-Forwarded-For 最左 > X-Real-IP > RemoteAddr。
func TestClientIP(t *testing.T) {
	cases := []struct {
		name       string
		xff        string
		xrip       string
		remoteAddr string
		want       string
	}{
		{"xff 多层取首个", "198.51.100.23, 10.0.0.1", "", "192.0.2.5:54321", "198.51.100.23"},
		{"xff 单层", "203.0.113.7", "", "192.0.2.5:54321", "203.0.113.7"},
		{"无 xff 用 xrealip", "", "198.51.100.9", "192.0.2.5:54321", "198.51.100.9"},
		{"仅 remoteaddr 带端口", "", "", "192.0.2.5:54321", "192.0.2.5"},
		{"仅 remoteaddr 纯 IP", "", "", "192.0.2.9", "192.0.2.9"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/api/pair", nil)
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.xrip != "" {
			r.Header.Set("X-Real-IP", c.xrip)
		}
		r.RemoteAddr = c.remoteAddr
		if got := clientIP(r); got != c.want {
			t.Errorf("%s: clientIP=%q, want %q", c.name, got, c.want)
		}
	}
}
