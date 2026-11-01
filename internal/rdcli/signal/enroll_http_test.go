// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newEnrollService 起一个启用了设备凭据的信令服务，返回 base URL、凭据表与注册码。
func newEnrollService(t *testing.T, policy func(*CredStore) AuthPolicy) (base string, store *CredStore, code string) {
	t.Helper()
	store, err := OpenCredStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	code, _, err = store.EnsureEnrollCode("", 0)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService("relay.example.com:18443", nil, "", "relay.example.com:18443")
	svc.SetAuthPolicy(policy(store))
	ts := httptest.NewServer(svc.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, store, code
}

// credsOnly / credsAndShared 两种常见策略。
func credsOnly(c *CredStore) AuthPolicy {
	return AuthPolicy{RequireAuth: true, Creds: c}
}
func credsAndShared(c *CredStore) AuthPolicy {
	return AuthPolicy{RequireAuth: true, SharedSecret: "s3cret", Creds: c}
}

// TestEnrollEndpointIssuesUsableCredential 端到端：注册码 → 凭据 → 凭据可访问业务接口。
//
// 这是本方案的主路径。若它坏了，用户会卡在"激活成功但一开会话就 401"，
// 而那是最难自查的一类故障（界面说成功、业务说未授权）。
func TestEnrollEndpointIssuesUsableCredential(t *testing.T) {
	base, store, code := newEnrollService(t, credsOnly)
	ctx := context.Background()

	res, err := newProbeClient(base, "").Enroll(ctx, code, "dev-1", "我的电脑")
	if err != nil {
		t.Fatalf("激活失败: %v", err)
	}
	if !strings.HasPrefix(res.Credential, CredPrefix) || res.CredentialID == "" {
		t.Fatalf("返回的凭据不完整: %+v", res)
	}
	if len(store.List()) != 1 {
		t.Fatalf("凭据表应有一条: %+v", store.List())
	}

	// 凭据必须能真正打通业务接口
	cli := newProbeClient(base, res.Credential)
	required, err := cli.Verify(ctx)
	if err != nil {
		t.Fatalf("用凭据校验失败: %v", err)
	}
	if !required {
		t.Fatal("启用了凭据的服务端 auth_required 应为 true（否则客户端会误判成别的站点）")
	}
	if err := cli.CreateSession("machine-1", "session-1", make([]byte, 32)); err != nil {
		t.Fatalf("用凭据建立会话失败: %v", err)
	}

	// 同一串注册码不能再用
	if _, err := newProbeClient(base, "").Enroll(ctx, code, "dev-2", "另一台"); !errors.Is(err, ErrEnrollCodeInvalid) {
		t.Fatalf("注册码应已作废，实际 %v", err)
	}
	// 伪造凭据必须被拒
	if _, err := newProbeClient(base, "c1.deadbeefdeadbeef.badsecret").Verify(ctx); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("伪造凭据应被拒，实际 %v", err)
	}
}

// TestEnrollEndpointRejectsBadCode 注册码不对时报 401。
func TestEnrollEndpointRejectsBadCode(t *testing.T) {
	base, _, _ := newEnrollService(t, credsOnly)
	ctx := context.Background()
	for _, bad := range []string{"", "ABCD-EFGH-IJKL-MNPQ", "短"} {
		if _, err := newProbeClient(base, "").Enroll(ctx, bad, "d", "n"); !errors.Is(err, ErrEnrollCodeInvalid) {
			t.Fatalf("注册码 %q 应被拒，实际 %v", bad, err)
		}
	}
}

// TestSharedSecretStillWorksWhenCredsEnabled 双模：启用凭据后老口令照样能用。
//
// 这是"老部署一个配置项都不用改"的保证。破坏它的代价是：升级服务端的那天，
// 所有还没激活的历史客户端集体失联。
func TestSharedSecretStillWorksWhenCredsEnabled(t *testing.T) {
	base, _, _ := newEnrollService(t, credsAndShared)
	ctx := context.Background()
	old := newProbeClient(base, "s3cret")
	if _, err := old.Verify(ctx); err != nil {
		t.Fatalf("共享口令应仍可用: %v", err)
	}
	if err := old.CreateSession("machine-2", "session-2", make([]byte, 32)); err != nil {
		t.Fatalf("共享口令应能建立会话: %v", err)
	}
	if _, err := newProbeClient(base, "wrong").Verify(ctx); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("错误口令应被拒，实际 %v", err)
	}
}

// TestEnrollDisabledReturns404 服务端没启用凭据时，注册端点明确 404（客户端据此提示改用口令）。
func TestEnrollDisabledReturns404(t *testing.T) {
	base := newTestService(t, "s3cret")
	_, err := newProbeClient(base, "s3cret").Enroll(context.Background(), "ABCD-EFGH-IJKL-MNPQ", "d", "n")
	if !errors.Is(err, ErrEnrollDisabled) {
		t.Fatalf("未启用凭据应回 ErrEnrollDisabled，实际 %v", err)
	}
}

// TestCredentialAdminEndpoints 管理端点：必须鉴权，且能列出/吊销设备、重签注册码。
func TestCredentialAdminEndpoints(t *testing.T) {
	base, store, code := newEnrollService(t, credsAndShared)
	res, err := newProbeClient(base, "s3cret").Enroll(context.Background(), code, "dev-1", "受助机")
	if err != nil {
		t.Fatal(err)
	}

	// 未鉴权 → 401
	if code := httpDo(t, http.MethodGet, base+"/api/credentials", "", "").status; code != http.StatusUnauthorized {
		t.Fatalf("未鉴权访问 /api/credentials 应 401，实际 %d", code)
	}

	// 带口令 → 能列出设备
	list := httpDo(t, http.MethodGet, base+"/api/credentials", "s3cret", "").body
	if !strings.Contains(list, res.CredentialID) {
		t.Fatalf("设备列表应含刚激活的凭据: %s", list)
	}

	// 重签注册码（管理员给新设备开门）
	issue := httpDo(t, http.MethodGet, base+"/api/enroll/issue", "s3cret", "").body
	if !strings.Contains(issue, "code") {
		t.Fatalf("重签应返回新码: %s", issue)
	}

	// 吊销后凭据立即失效
	httpDo(t, http.MethodPost, base+"/api/credentials/revoke", "s3cret", `{"id":"`+res.CredentialID+`"}`)
	if _, err := newProbeClient(base, res.Credential).Verify(context.Background()); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("吊销后应失效，实际 %v", err)
	}
	if len(store.List()) != 0 {
		t.Fatalf("吊销后凭据表应为空: %+v", store.List())
	}
}

// TestAuthRequiredAdvertisedOnBothEndpoints /api/health 与 /api/verify 都必须如实上报
// "需要鉴权"。
//
// 这条看着琐碎，守的却是客户端的身份校验：响应里缺 auth_required 字段，客户端会判定
// "应答不是本服务"（ErrNotSignalService），在完全正常的部署上报假红（"./docs 0.13 坑"）。
func TestAuthRequiredAdvertisedOnBothEndpoints(t *testing.T) {
	base, _, code := newEnrollService(t, credsOnly)
	res, err := newProbeClient(base, "").Enroll(context.Background(), code, "dev", "d")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path string
		auth string
	}{
		{"/api/health", ""},
		{"/api/verify", res.Credential},
	}
	for _, c := range cases {
		got := httpDo(t, http.MethodGet, base+c.path, c.auth, "")
		if got.status != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d（%s）", c.path, got.status, got.body)
		}
		var v struct {
			AuthRequired *bool `json:"auth_required"`
		}
		if err := json.Unmarshal([]byte(got.body), &v); err != nil || v.AuthRequired == nil {
			t.Fatalf("%s 响应必须带 auth_required 字段: %s", c.path, got.body)
		}
		if !*v.AuthRequired {
			t.Fatalf("%s 启用了凭据，auth_required 应为 true: %s", c.path, got.body)
		}
	}
}

// ---- 小工具 ----

type httpResult struct {
	status int
	body   string
}

func httpDo(t *testing.T, method, url, auth, body string) httpResult {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	c := &http.Client{Timeout: 5 * time.Second}
	r, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 65536))
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{status: r.StatusCode, body: string(raw)}
}

// TestSelfEnrollWithSharedSecret 自助注册：持共享口令的客户端无需注册码即可拿凭据。
//
// 这是「每个客户端自己生成 ID 拿凭据」的主路径：管理员只分发共享口令一次，
// 客户端首次使用时自助换凭据。破坏它，用户就得回到"每台机器找管理员要一次性码"的老路。
func TestSelfEnrollWithSharedSecret(t *testing.T) {
	base, store, _ := newEnrollService(t, credsAndShared)
	ctx := context.Background()

	// 用共享口令自助注册，不带注册码。
	res, err := newProbeClient(base, "s3cret").SelfEnroll(ctx, "dev-1", "我的电脑")
	if err != nil {
		t.Fatalf("自助注册失败: %v", err)
	}
	if !strings.HasPrefix(res.Credential, CredPrefix) || res.CredentialID == "" {
		t.Fatalf("返回的凭据不完整: %+v", res)
	}
	if res.DeviceID != "dev-1" {
		t.Fatalf("device_id 应原样回显: %q", res.DeviceID)
	}
	if len(store.List()) != 1 {
		t.Fatalf("凭据表应有一条: %+v", store.List())
	}

	// 自助注册的凭据必须能打通业务接口。
	cli := newProbeClient(base, res.Credential)
	if _, err := cli.Verify(ctx); err != nil {
		t.Fatalf("用自助注册凭据校验失败: %v", err)
	}
	if err := cli.CreateSession("machine-1", "session-1", make([]byte, 32)); err != nil {
		t.Fatalf("用凭据建立会话失败: %v", err)
	}

	// 没有共享口令的客户端（匿名）必须被拒（401）。
	if _, err := newProbeClient(base, "").SelfEnroll(ctx, "dev-x", "匿名"); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("匿名自助注册应被拒，实际 %v", err)
	}
	// 口令写错也必须被拒。
	if _, err := newProbeClient(base, "wrong").SelfEnroll(ctx, "dev-y", "错口令"); !errors.Is(err, ErrAuthMismatch) {
		t.Fatalf("错口令自助注册应被拒，实际 %v", err)
	}
}

// TestSelfEnrollRequiresCredsEnabled 服务端没启用凭据时，自助注册明确 404。
func TestSelfEnrollRequiresCredsEnabled(t *testing.T) {
	base := newTestService(t, "s3cret")
	_, err := newProbeClient(base, "s3cret").SelfEnroll(context.Background(), "dev", "n")
	if !errors.Is(err, ErrEnrollDisabled) {
		t.Fatalf("未启用凭据应回 ErrEnrollDisabled，实际 %v", err)
	}
}
