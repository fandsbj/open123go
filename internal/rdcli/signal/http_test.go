// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestService 起一个进程内的 hbbs HTTP 服务，返回其 base URL。
func newTestService(t *testing.T, auth string) string {
	t.Helper()
	svc := NewService("relay.example.com:18443", nil, auth, "relay.example.com:18443")
	ts := httptest.NewServer(svc.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// newProbeClient 构造带短超时的探测客户端（httptest 场景不需要 20 秒）。
func newProbeClient(base, auth string) *Client {
	c := NewClient(base, auth)
	c.HTTP = &http.Client{Timeout: 5 * time.Second}
	return c
}

// TestVerifyChecksSharedSecret 固定 /api/verify 的核心语义：
// 它是唯一会真正校验共享口令的端点。口令错时必须回 ErrAuthMismatch（可操作），
// 而不是 401 这种要靠人猜的错误。
func TestVerifyChecksSharedSecret(t *testing.T) {
	base := newTestService(t, "s3cret")
	ctx := context.Background()

	required, err := newProbeClient(base, "s3cret").Verify(ctx)
	if err != nil {
		t.Fatalf("口令正确却校验失败: %v", err)
	}
	if !required {
		t.Fatal("服务端设了口令，auth_required 应为 true")
	}

	for _, bad := range []string{"", "wrong"} {
		if _, err := newProbeClient(base, bad).Verify(ctx); !errors.Is(err, ErrAuthMismatch) {
			t.Fatalf("口令 %q 应返回 ErrAuthMismatch，实际 %v", bad, err)
		}
	}
	// 哨兵文案必须可操作：点明"鉴权/凭据"方向（服务端 401 现在还会在
	// JSON body 里附具体原因，经 authErrFromResp 追加在哨兵文案之后）。
	if !strings.Contains(ErrAuthMismatch.Error(), "鉴权") {
		t.Fatalf("错误信息应点明是鉴权问题，实际 %q", ErrAuthMismatch.Error())
	}
}

// TestUnauthorizedCarriesServerReason 固定两层新语义：
//  1. 服务端 401 的 JSON body 必须带**具体拒绝原因**（而不是笼统 "unauthorized"）；
//  2. 客户端把该原因追加进 ErrAuthMismatch 后透出——历史上客户端只会报
//     「共享口令不正确」，把账户令牌失效/凭据被吊销的用户全部引去查口令，方向全错。
func TestUnauthorizedCarriesServerReason(t *testing.T) {
	base := newTestService(t, "s3cret")

	// 带错口令建会话：服务端原因（含"rdcli.auth"指引）应出现在客户端错误里。
	err := newProbeClient(base, "wrong").CreateSession("mc-x", "sess-x", make([]byte, 32))
	if !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("口令错误应返回 ErrAuthMismatch，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "rdcli.auth") {
		t.Fatalf("客户端错误应透出服务端具体原因（含 rdcli.auth 指引），实际 %q", err.Error())
	}

	// 强制账户模式：非令牌凭据应透出"账户"指引，而不是"口令"指引。
	// 挂一个空 CredStore，使 c1.* 凭据走到"查不到→强制账户→需账户"分支（而非"未启用设备凭据"）。
	svc := NewService("relay.example.com:18443", nil, "", "relay.example.com:18443")
	svc.SetAuthPolicy(AuthPolicy{RequireAuth: true, JWTSecret: "k", RequireAccount: true, Creds: newTestStore(t)})
	ts2 := httptest.NewServer(svc.Handler())
	defer ts2.Close()
	err = newProbeClient(ts2.URL, "c1.dead.beef").CreateSession("mc-x", "sess-x", make([]byte, 32))
	if !errors.Is(err, ErrAuthMismatch) || !strings.Contains(err.Error(), "账户") {
		t.Fatalf("强制账户模式下应透出账户指引，实际 %v", err)
	}
}

// TestVerifyWithoutServerAuth 服务端未设口令时任何客户端都通过，且 auth_required=false。
func TestVerifyWithoutServerAuth(t *testing.T) {
	base := newTestService(t, "")
	required, err := newProbeClient(base, "").Verify(context.Background())
	if err != nil {
		t.Fatalf("未设口令时应通过: %v", err)
	}
	if required {
		t.Fatal("服务端未设口令，auth_required 应为 false")
	}
}

// TestHealthNeverRequiresAuth 固定“/api/health 不鉴权”这一**刻意**设计：
// 存活探测与负载均衡要能打它。代价是它只能证明“服务在”，证明不了“口令对”——
// 客户端探活必须打 /api/verify，否则会出现「界面全绿但开会话 401」的误导性绿灯。
func TestHealthNeverRequiresAuth(t *testing.T) {
	base := newTestService(t, "s3cret")
	resp, err := http.Get(base + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("带口令的服务端，/api/health 也应 200（只是不校验口令），实际 %d", resp.StatusCode)
	}
}

// TestVerifyUnsupportedOnOldServer 旧服务端（无 /api/verify）应回 ErrVerifyUnsupported，
// 让调用方降级到只探存活，而不是把 404 误判成“口令不对”。
func TestVerifyUnsupportedOnOldServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	if _, err := newProbeClient(ts.URL, "s3cret").Verify(context.Background()); !errors.Is(err, ErrVerifyUnsupported) {
		t.Fatalf("旧服务端应返回 ErrVerifyUnsupported，实际 %v", err)
	}
}

// TestClientMaps401ToAuthMismatch 任何需鉴权的调用拿到 401 都必须变成可操作错误，
// 而不是笼统的“hbbs 返回 401”——后者会让人去查网络。
func TestClientMaps401ToAuthMismatch(t *testing.T) {
	base := newTestService(t, "s3cret")
	err := newProbeClient(base, "wrong").CreateSession("mc-x", "sess-x", make([]byte, 32))
	if !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("CreateSession 口令错误应返回 ErrAuthMismatch，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "rdcli.auth") {
		t.Fatalf("错误信息应点明去哪儿改（rdcli.auth），实际 %q", err.Error())
	}
	// Pair 走同一条 do()，应当同样被映射
	if _, err := newProbeClient(base, "wrong").Pair("mc-x", "sess-x"); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("Pair 口令错误应返回 ErrAuthMismatch，实际 %v", err)
	}
}
