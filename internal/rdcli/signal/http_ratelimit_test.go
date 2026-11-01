// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSignalHandlerRateLimitIP 端到端验证：频控确实挂在服务端 Handler 的配对端点上，
// 而非仅存在于单元逻辑。同一来源 IP 连续打 /api/keyexchange：
//   - 前 1000 次不应被限流（请求体非法会返回 400/500，但状态码不是 429）；
//   - 第 1001 次必须返回 429，且带 Retry-After 头。
// 这直接回应「服务端是否真正生效」——这里用的正是 relay 服务端实际注册的 svc.Handler()。
func TestSignalHandlerRateLimitIP(t *testing.T) {
	svc := NewService("relay.test:18443", nil, "", "relay.test:18443")
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	hit := func() int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/keyexchange", strings.NewReader("{}"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	for i := 0; i < 1000; i++ {
		if code := hit(); code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次配对请求不应被限流（限流阈值应为 1000/min）", i+1)
		}
	}
	// 第 1001 次：触发 IP 维度封禁，必须 429 + Retry-After。
	req, _ := http.NewRequest("POST", srv.URL+"/api/keyexchange", strings.NewReader("{}"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("第 1001 次请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("第 1001 次应被 IP 限流，实际 %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("被限流响应缺少 Retry-After 头")
	}
}

// TestSignalHandlerRateLimitBypass 验证：频控独立于鉴权——
// 即便 auth 为空（完全开放），未授权的高频配对请求仍会被 IP 频控拦截。
// 同时也确认：限流响应不会被 checkAuth 的 401 覆盖（频控在 checkAuth 之前执行）。
func TestSignalHandlerRateLimitBypass(t *testing.T) {
	// auth 非空，强制 RequireAuth；但频控在 checkAuth 之前，
	// 所以前 1000 次即便鉴权通过/失败也不应 429，第 1001 次必定 429。
	svc := NewService("relay.test:18443", nil, "shared-secret", "relay.test:18443")
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	hit := func() int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/session/create", strings.NewReader("{}"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for i := 0; i < 1000; i++ {
		if code := hit(); code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次不应被限流", i+1)
		}
	}
	req, _ := http.NewRequest("POST", srv.URL+"/api/session/create", strings.NewReader("{}"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("第 1001 次请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("鉴权之前的 IP 频控应生效，实际 %d", resp.StatusCode)
	}
}
