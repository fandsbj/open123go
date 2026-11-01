// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"open123go/internal/config"
)

// fakeSignal 起一个只实现 /api/enroll 的假信令服务，用于验证客户端的激活转发逻辑。
// enrollStatus/credential 可定制，以便覆盖"码不对"这类失败分支。
func fakeSignal(t *testing.T, wantCode, credential string, status int) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/enroll" {
			http.NotFound(w, r)
			return
		}
		var q struct {
			Code     string `json:"code"`
			DeviceID string `json:"device_id"`
			Name     string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		// 像真实服务端那样做手抄容错（大写、忽略分隔符）：
		// 容错是服务端的职责，这里只是不让假服务端把"小写+空格"误判成错码。
		norm := strings.ToUpper(q.Code)
		norm = strings.NewReplacer("-", "", " ", "", "_", "").Replace(norm)
		if status != http.StatusOK || norm != strings.ReplaceAll(wantCode, "-", "") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"ok":false,"error":"注册码无效"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "credential": credential, "credential_id": "cid-1", "device_id": q.DeviceID,
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func setSignalURL(a *App, url string) {
	a.profilesMu.Lock()
	a.cfg.Rdcli.SignalURL = url
	a.profilesMu.Unlock()
}

// readConfigFileRaw 直接读配置文件（验证"真的落盘了"，而不只是内存里改了）。
func readConfigFileRaw(t *testing.T) (string, error) {
	t.Helper()
	raw, err := os.ReadFile(config.Path())
	return string(raw), err
}

// TestRemoteEnrollStoresCredential 激活主路径：注册码 → 后端转发 → 凭据落盘。
//
// 断言"落盘"而不只是内存，是因为真正会坑用户的是"界面说激活成功、重启后又要激活"。
func TestRemoteEnrollStoresCredential(t *testing.T) {
	a := newTestApp(t)
	const cred = "c1.abcdef0123456789.sOmEsEcReTvalue0123456789abcd"
	fs := fakeSignal(t, "ABCD-EFGH-IJKL-MNPQ", cred, http.StatusOK)
	setSignalURL(a, fs.URL)

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/remote/enroll",
		strings.NewReader(`{"code":"abcd efgh ijkl mnpq"}`))) // 顺带验证手抄容错（小写+空格）
	if rec.Code != http.StatusOK {
		t.Fatalf("激活应成功，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK         bool   `json:"ok"`
		AuthSource string `json:"auth_source"`
		CredID     string `json:"credential_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.AuthSource != AuthSourceDevice || resp.CredID != "cid-1" {
		t.Fatalf("激活响应不对: %s", rec.Body.String())
	}

	// 内存态
	if got := a.rdcliCredential(); got != cred {
		t.Fatalf("rdcliAuth 应返回凭据，实际 %q", got)
	}
	if src := a.rdcliAuthSource(); src != AuthSourceDevice {
		t.Fatalf("鉴权来源应为 device，实际 %q", src)
	}
	// 落盘（新开一次读文件，确认真的写进去了）
	raw, err := readConfigFileRaw(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "auth_token") {
		t.Fatalf("配置里应写入 auth_token: %s", raw)
	}
	if strings.Contains(raw, cred) {
		t.Fatal("凭据不得以明文落盘")
	}
	// 凭据必须优先于共享口令（否则老口令会悄悄盖掉新凭据）
	a.profilesMu.Lock()
	a.cfg.Rdcli.Auth = "老口令"
	a.profilesMu.Unlock()
	if got := a.rdcliCredential(); got != cred {
		t.Fatalf("凭据应优先于共享口令，实际 %q", got)
	}
}

// TestRemoteEnrollErrors 三类失败必须给出不同且可操作的提示。
func TestRemoteEnrollErrors(t *testing.T) {
	a := newTestApp(t)
	setSignalURL(a, "http://127.0.0.1:1") // 必然不可达的地址

	// 没填注册码 → 400，且不该去连服务端
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/remote/enroll",
		strings.NewReader(`{"code":"  "}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "注册码") {
		t.Fatalf("空注册码应 400 并提示注册码，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 码不对 → 400，提示"一次性"（用户最容易误解为"码抄错了"）
	fs := fakeSignal(t, "ZZZZ-ZZZZ-ZZZZ-ZZZZ", "", http.StatusOK)
	setSignalURL(a, fs.URL)
	rec = httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/remote/enroll",
		strings.NewReader(`{"code":"ABCD-EFGH-IJKL-MNPQ"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("错误注册码应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "一次性") || !strings.Contains(body, "服务端日志") {
		t.Fatalf("提示应说明注册码一次性且去哪儿取，实际: %s", body)
	}

	// 信令不可达 → 502，提示指向网络/地址（与凭据无关）
	setSignalURL(a, "http://127.0.0.1:1")
	rec = httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/remote/enroll",
		strings.NewReader(`{"code":"ABCD-EFGH-IJKL-MNPQ"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("不可达应 502，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "信令地址") {
		t.Fatalf("提示应指向信令地址，实际: %s", rec.Body.String())
	}
}

// TestRemoteConfigCredentialField 手填凭据：形态校验 + 来源切换 + 不泄漏明文。
func TestRemoteConfigCredentialField(t *testing.T) {
	a := newTestApp(t)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/remote/config",
			strings.NewReader(body)))
		return rec
	}

	// 不是凭据形态 → 400，并告诉用户共享口令该填哪儿（避免把口令填进凭据栏）
	rec := post(`{"auth_token":"my-shared-secret"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "c1.") {
		t.Fatalf("非凭据形态应 400 并指明前缀，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 正确形态 → 200 + 来源切换
	rec = post(`{"auth_token":"c1.aabbccdd11223344.secretsecretsecretsecretsecret12"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("正确凭据应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"device"`) {
		t.Fatalf("保存后 auth_source 应为 device: %s", body)
	}

	// 读取配置：只回显"是否已设置"，绝不回明文
	rec = httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/remote/config", nil))
	got := rec.Body.String()
	if strings.Contains(got, "secretsecret") {
		t.Fatalf("配置接口不得回显凭据明文: %s", got)
	}
	var cfg struct {
		HasAuthToken struct {
			Set bool `json:"set"`
		} `json:"has_auth_token"`
		AuthSource string `json:"auth_source"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.HasAuthToken.Set || cfg.AuthSource != AuthSourceDevice {
		t.Fatalf("应显示已设置凭据且来源为 device: %s", got)
	}

	// 清空 → 回落共享口令（"" 表示清除）
	rec = post(`{"auth_token":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("清空凭据应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if src := a.rdcliAuthSource(); src != AuthSourceNone {
		t.Fatalf("清空后应为 none，实际 %q", src)
	}
}
