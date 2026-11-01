// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"open123go/internal/clientdb"
	"open123go/internal/config"
	"open123go/internal/secret"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	// 隔离：HOME/USERPROFILE 指向临时目录，使配置、本地库与主密钥都落在
	// 临时目录，避免测试污染真实的 ~/.123go（也不复用真实主密钥）。
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("123GO_MASTER_PASSWORD", "")
	t.Setenv("123GO_MASTER_PASSPHRASE", "")
	// 走真实装配路径：New 会打开 ~/.123go/123go.db（此时已在临时 HOME 下）
	// 并注入凭据加密器。
	a := New(&config.Config{}, nil)
	if a.db == nil {
		t.Fatal("本地数据库不可用")
	}
	if !a.SecretInfo().Secure && a.SecretInfo().Backend == secret.BackendNone {
		t.Fatalf("测试环境应能启用凭据加密: %+v", a.SecretInfo())
	}
	t.Cleanup(func() { _ = a.db.Close() }) // Windows 上不关闭会锁住临时目录
	return a
}

func postJSON(h http.Handler, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
	return rec
}

func getJSON(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestConnSessionAPI(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()

	rec := postJSON(h, "/api/connsessions", map[string]any{"name": "prod", "host": "10.0.0.1", "port": 22, "user": "root", "auth_type": "password", "password": "x"})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	rec = getJSON(h, "/api/connsessions")
	if rec.Code != http.StatusOK {
		t.Fatalf("list 状态码 %d", rec.Code)
	}
	var list struct {
		Sessions []clientdb.ConnSession `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].Name != "prod" {
		t.Fatalf("列表异常: %+v", list.Sessions)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/connsessions/prod", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete 状态码 %d", rec.Code)
	}
	rec = getJSON(h, "/api/connsessions")
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Sessions) != 0 {
		t.Fatalf("删除未生效: %d", len(list.Sessions))
	}
}

func TestRemoteSessionAPI(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	postJSON(h, "/api/remotesessions", map[string]any{"name": "desk1", "relay_url": "https://relay.x", "role": "host", "code": "ABCD"})
	rec := getJSON(h, "/api/remotesessions")
	var list struct {
		Sessions []clientdb.RemoteSession `json:"sessions"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Sessions) != 1 {
		t.Fatalf("列表异常: %+v", list.Sessions)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/remotesessions/desk1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete 状态码 %d", rec.Code)
	}
}

func TestAuditAPI(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	a.audit("connect", "10.0.0.1", "root", "ok", "prod")
	a.audit("upload", "/a.txt", "a.txt", "ok", "prod")
	rec := getJSON(h, "/api/audit")
	var out struct {
		Entries []clientdb.AuditEntry `json:"entries"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Entries) != 2 {
		t.Fatalf("审计条目数异常: %d", len(out.Entries))
	}
	rec = getJSON(h, "/api/audit?type=connect")
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Entries) != 1 {
		t.Fatalf("类型过滤异常: %d", len(out.Entries))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/audit", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear 状态码 %d", rec.Code)
	}
	rec = getJSON(h, "/api/audit")
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Entries) != 0 {
		t.Fatalf("清空未生效: %d", len(out.Entries))
	}
}

// ===== 凭据加密：接口层不回传明文 =====

// connSessionViewResp 解析 /api/connsessions 的响应（凭据只有 *_set 布尔位）。
type connSessionViewResp struct {
	Sessions []struct {
		Name         string `json:"name"`
		Host         string `json:"host"`
		User         string `json:"user"`
		Password     string `json:"password"`
		PrivateKey   string `json:"private_key"`
		ProxyPass    string `json:"proxy_pass"`
		PasswordSet  bool   `json:"password_set"`
		KeySet       bool   `json:"private_key_set"`
		ProxyPassSet bool   `json:"proxy_pass_set"`
	} `json:"sessions"`
}

// TestConnSessionAPISecretsNotLeaked 列表/保存接口都不得回传明文凭据，
// 只回 password_set 之类的布尔位；明文只在后端内存与连接时刻出现。
func TestConnSessionAPISecretsNotLeaked(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()

	const pw, key, proxy = "s3cret-P@ss", "test-private-key-material", "proxy-pw"
	rec := postJSON(h, "/api/connsessions", map[string]any{
		"name": "prod", "host": "10.0.0.1", "port": 22, "user": "root", "auth_type": "password",
		"password": pw, "private_key": key, "proxy_type": "socks5", "proxy_addr": "127.0.0.1:1080",
		"proxy_user": "pu", "proxy_pass": proxy,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	// 保存响应本身也不得含明文
	for _, plain := range []string{pw, key, proxy} {
		if strings.Contains(rec.Body.String(), plain) {
			t.Fatalf("保存响应泄露明文: %s", rec.Body.String())
		}
	}

	// 列表：无明文，但要有 *_set 标记
	rec = getJSON(h, "/api/connsessions")
	body := rec.Body.String()
	for _, plain := range []string{pw, key, proxy} {
		if strings.Contains(body, plain) {
			t.Fatalf("列表接口泄露明文凭据 %q:\n%s", plain, body)
		}
	}
	var out connSessionViewResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Sessions) != 1 {
		t.Fatalf("列表异常: %+v", out.Sessions)
	}
	s := out.Sessions[0]
	if s.Password != "" || s.PrivateKey != "" || s.ProxyPass != "" {
		t.Fatalf("列表不应包含凭据字段值: %+v", s)
	}
	if !s.PasswordSet || !s.KeySet || !s.ProxyPassSet {
		t.Fatalf("应标记已保存的凭据: %+v", s)
	}
	// 非敏感字段照常回传（表单需要）
	if s.Host != "10.0.0.1" || s.User != "root" {
		t.Fatalf("非敏感字段应正常回传: %+v", s)
	}
	// 后端内存里仍是明文，可解密取用
	stored, err := a.db.GetConn("prod")
	if err != nil || stored.Password != pw || stored.ProxyPass != proxy {
		t.Fatalf("本地库应能解密取回明文: %v %+v", err, stored)
	}
}

// TestConnSessionUpsertSecretSemantics 「留空即不修改」的三态语义：
// 字段缺失=保留、空串=清空、clear_secrets=全清。
func TestConnSessionUpsertSecretSemantics(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	post := func(body map[string]any) {
		t.Helper()
		if rec := postJSON(h, "/api/connsessions", body); rec.Code != http.StatusOK {
			t.Fatalf("upsert 失败 %d: %s", rec.Code, rec.Body.String())
		}
	}
	post(map[string]any{"name": "prod", "host": "h1", "port": 22, "user": "root", "password": "pw1", "proxy_pass": "pp1"})

	// 只改主机，不带凭据字段 → 凭据保持
	post(map[string]any{"name": "prod", "host": "h2", "port": 22, "user": "root"})
	if s, _ := a.db.GetConn("prod"); s.Password != "pw1" || s.ProxyPass != "pp1" || s.Host != "h2" {
		t.Fatalf("字段缺失时应保留原凭据: %+v", s)
	}

	// 显式空串 → 清空该字段，其它字段不受影响
	post(map[string]any{"name": "prod", "host": "h2", "port": 22, "user": "root", "password": ""})
	if s, _ := a.db.GetConn("prod"); s.Password != "" {
		t.Fatalf("显式空串应清空密码: %+v", s)
	} else if s.ProxyPass != "pp1" {
		t.Fatalf("未提供的字段不应被清空: %+v", s)
	}

	// 新密码覆盖
	post(map[string]any{"name": "prod", "host": "h2", "port": 22, "user": "root", "password": "pw2"})
	if s, _ := a.db.GetConn("prod"); s.Password != "pw2" {
		t.Fatalf("新密码应生效: %+v", s)
	}

	// clear_secrets → 全部清空
	post(map[string]any{"name": "prod", "host": "h2", "port": 22, "user": "root", "clear_secrets": true})
	if s, _ := a.db.GetConn("prod"); s.Password != "" || s.ProxyPass != "" || s.PrivateKey != "" {
		t.Fatalf("clear_secrets 应清空全部凭据: %+v", s)
	}
	rec := getJSON(h, "/api/connsessions")
	if strings.Contains(rec.Body.String(), `"password_set":true`) {
		t.Fatalf("清空后不应再标记已保存: %s", rec.Body.String())
	}
}

// TestLookupCredsFillFrom 连接时按书签名解密取用（用户只点书名，不带密码）。
func TestLookupCredsFillFrom(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.db.UpsertConn(&clientdb.ConnSession{
		Name: "prod", Host: "10.0.0.1", Port: 2222, User: "deploy", AuthType: "password",
		Password: "pw-from-store", ProxyType: "socks5",
		ProxyAddr: "127.0.0.1:1080", ProxyUser: "pu", ProxyPass: "pp",
	}); err != nil {
		t.Fatal(err)
	}

	req := createSessionReq{Name: "prod"}
	stored, err := a.lookupCreds(req.Name)
	if err != nil {
		t.Fatalf("取凭据失败: %v", err)
	}
	if stored == nil {
		t.Fatal("应找到书签")
	}
	req.fillFrom(stored)
	if req.Host != "10.0.0.1" || req.Port != 2222 || req.User != "deploy" {
		t.Fatalf("应按书签补齐连接信息: %+v", req)
	}
	if req.Password != "pw-from-store" || req.ProxyPass != "pp" || req.ProxyType != "socks5" {
		t.Fatalf("应解密取用凭据: %+v", req)
	}

	// 调用方显式提供的字段优先（不被书签覆盖）
	req2 := createSessionReq{Name: "prod", Host: "other.host", Password: "explicit"}
	req2.fillFrom(stored)
	if req2.Host != "other.host" || req2.Password != "explicit" {
		t.Fatalf("显式提供的字段不应被覆盖: %+v", req2)
	}

	// 不存在的书签：返回 (nil, nil)，由调用方按自带凭据继续
	if s, err := a.lookupCreds("nope"); s != nil || err != nil {
		t.Fatalf("不存在的书签应返回 (nil, nil)，实际 (%+v, %v)", s, err)
	}
}

// TestLookupCredsLocked 密文无法解密时给出明确提示，而不是静默用空密码去连。
func TestLookupCredsLocked(t *testing.T) {
	a := newTestApp(t)
	// 用另一把主密钥写入（模拟数据库来自其他电脑/用户）
	other, err := secret.NewSealer(bytes.Repeat([]byte{0x5a}, 32), secret.Info{Backend: secret.BackendKeyFile})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.UseSealer(other); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.UpsertConn(&clientdb.ConnSession{Name: "foreign", Host: "h", Port: 22, Password: "pw-x"}); err != nil {
		t.Fatal(err)
	}
	// 换回本机密钥
	orig, _ := config.Sealer()
	if err := a.db.UseSealer(orig); err != nil {
		t.Fatal(err)
	}

	_, err = a.lookupCreds("foreign")
	if err == nil {
		t.Fatal("密钥不匹配时应报错")
	}
	if !strings.Contains(err.Error(), "无法解密") || !strings.Contains(err.Error(), "连接密码") {
		t.Fatalf("错误信息应说明是哪个字段无法解密: %v", err)
	}
	// 经 HTTP 连接该书名 → 400 且提示明确
	rec := postJSON(a.Handler(), "/api/sessions", map[string]any{"name": "foreign"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "无法解密") {
		t.Fatalf("HTTP 错误信息应可读: %s", rec.Body.String())
	}
}

// TestSettingsExposesSecretStatus 设置接口暴露加密后端与落盘位置（UI 展示/排障）。
func TestSettingsExposesSecretStatus(t *testing.T) {
	a := newTestApp(t)
	rec := getJSON(a.Handler(), "/api/settings")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var out struct {
		Secret struct {
			Backend string `json:"backend"`
			Label   string `json:"label"`
			KeyID   string `json:"key_id"`
		} `json:"secret"`
		ConfigPath string `json:"config_path"`
		DBPath     string `json:"db_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Secret.Backend == "" || out.Secret.Backend == secret.BackendNone {
		t.Fatalf("应报告加密后端: %+v", out.Secret)
	}
	if out.Secret.KeyID == "" || out.Secret.Label == "" {
		t.Fatalf("后端信息不完整: %+v", out.Secret)
	}
	if out.ConfigPath == "" || out.DBPath == "" {
		t.Fatalf("应报告落盘位置: %+v", out)
	}
	if !strings.Contains(out.ConfigPath, "config.json") {
		t.Fatalf("config_path 异常: %s", out.ConfigPath)
	}
}
