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
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"open123go/internal/config"
	rdsignal "open123go/internal/rdcli/signal"
)

// postJSONRaw 用指定 method 发一个请求，便于断言“旧路由已彻底下线”。
func postJSONRaw(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// TestRemoteCapabilitiesRoute 能力接口已注册在 HTTP 路由上。
func TestRemoteCapabilitiesRoute(t *testing.T) {
	a := newTestApp(t)
	rec := getJSON(a.Handler(), "/api/remote/capabilities")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if _, ok := resp["inject_supported"]; !ok {
		t.Fatalf("缺少 inject_supported 字段: %v", resp)
	}
	if _, ok := resp["encoders"]; !ok {
		t.Fatalf("缺少 encoders 字段: %v", resp)
	}
}

// TestRemoteShareStatusRoute 受助机状态查询端点返回 active 与 error 字段。
func TestRemoteShareStatusRoute(t *testing.T) {
	a := newTestApp(t)
	rec := getJSON(a.Handler(), "/api/remote/share/status?code=nonexistent")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if _, ok := resp["active"]; !ok {
		t.Fatalf("缺少 active 字段: %v", resp)
	}
	if _, ok := resp["error"]; !ok {
		t.Fatalf("缺少 error 字段: %v", resp)
	}
}

// TestRemoteShareStartRouteWithoutSignal 未配置信令地址时，共享端点必须明确报错
// 而不是返回一个永远连不上的会话码。
func TestRemoteShareStartRouteWithoutSignal(t *testing.T) {
	a := newTestApp(t)
	rec := postJSON(a.Handler(), "/api/remote/share", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("期望 400，得到 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestRemoteRelayCheck 信令健康检查：指向不可达地址时返回 ok=false 与错误原因。
func TestRemoteRelayCheck(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Rdcli.SignalURL = "http://127.0.0.1:1" // 无效地址，必然连不上
	rec := getJSON(a.Handler(), "/api/remote/relaycheck")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != false {
		t.Fatalf("无效信令地址应返回 ok=false，得到 %v", resp)
	}
	if msg, _ := resp["error"].(string); msg == "" {
		t.Fatal("错误原因为空")
	}
}

// TestRemoteFileHostRouteValidatesRoot 文件共享端点已注册，且会校验目录存在。
func TestRemoteFileHostRouteValidatesRoot(t *testing.T) {
	a := newTestApp(t)
	rec := postJSON(a.Handler(), "/api/remote/file/host", map[string]any{
		"code": "abcd1234", "root": t.TempDir() + "/nope",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("不存在的目录应 400，得到 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestRemoteFileRouteRequiresCode 文件通道缺 code 时拒绝。
func TestRemoteFileRouteRequiresCode(t *testing.T) {
	a := newTestApp(t)
	rec := getJSON(a.Handler(), "/api/remote/file")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 code 应 400，得到 %d", rec.Code)
	}
}

// TestLegacyVNCRDPRoutesGone 确认 VNC/RDP/noVNC 旧路由已彻底下线
// （/api/remote/* 下除本文件覆盖的新端点外不应再响应）。
func TestLegacyVNCRDPRoutesGone(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	for _, path := range []string{
		"/api/remote/host", "/api/remote/join", "/api/remote/novnc", "/api/remote/rdp",
		"/api/remote/sessionstatus", "/api/rdcli/host", "/api/rdcli/viewer/ws", "/api/rdcli/backend",
	} {
		method := http.MethodGet
		if path == "/api/remote/host" || path == "/api/remote/join" || path == "/api/rdcli/host" {
			method = http.MethodPost
		}
		rec := postJSONRaw(h, method, path, "{}")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("旧路由 %s 应已下线（期望 404），实际 %d", path, rec.Code)
		}
	}
}

// TestRemoteConfigRoute 信令/中继地址可就地读写：读出官方缺省，写入做规范化与校验。
func TestRemoteConfigRoute(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()

	// ① 读：暴露官方缺省值（前端「填官方默认」用）
	rec := getJSON(h, "/api/remote/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 状态码 %d", rec.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["default_signal_url"] != config.DefaultSignalURL || got["default_relay_url"] != config.DefaultRdcliRelayURL {
		t.Fatalf("未暴露官方缺省值: %v", got)
	}
	if got["config_path"] == "" {
		t.Fatal("缺少 config_path")
	}
	if s, _ := got["has_auth"].(map[string]any); s["set"] != false {
		t.Fatalf("初始应标记口令未设置: %v", got["has_auth"])
	}

	// ② 写：缺 scheme 自动补 http://、末尾斜杠去掉、口令不回显明文
	rec = postJSON(h, "/api/remote/config", map[string]any{
		"signal_url": "127.0.0.1:18080/", "relay_url": "127.0.0.1:18443",
		"auth": "relay-secret", "transport": "tcp",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["signal_url"] != "http://127.0.0.1:18080" || got["relay_url"] != "127.0.0.1:18443" {
		t.Fatalf("规范化结果不符: %v", got)
	}
	if s, _ := got["has_auth"].(map[string]any); s["set"] != true {
		t.Fatalf("has_auth 应标记已设置: %v", got["has_auth"])
	}
	if strings.Contains(rec.Body.String(), "relay-secret") {
		t.Fatal("响应不得回显口令明文")
	}
	// 内存配置同步更新（下次会话直接用它构造信令客户端）
	if a.cfg.Rdcli.SignalURL != "http://127.0.0.1:18080" || a.cfg.Rdcli.Auth != "relay-secret" {
		t.Fatalf("内存配置未更新: %+v", a.cfg.Rdcli)
	}

	// ③ 非法输入必须 400，且不能悄悄写进去
	bad := []map[string]any{
		{"signal_url": "ftp://relay.example.com"},
		// 路径前缀本身是允许的（见 TestRemoteConfigSignalPathPrefix），
		// 但下面这些形态会让客户端拼出错误地址，必须拒收
		{"signal_url": "https://relay.example.com/a//b"},   // 空段
		{"signal_url": "https://relay.example.com/a/../b"}, // 相对段
		{"signal_url": "https://relay.example.com/x?y=1"},  // 查询串
		{"signal_url": "https://relay.example.com/x#y"},    // 片段
		{"relay_url": "https://relay.example.com:18443"},   // 只填 host:port
		{"relay_url": "relay.example.com"},                 // 缺端口
		{"relay_url": "relay.example.com:70000"},           // 端口越界
		{"transport": "udp"},
	}
	for _, b := range bad {
		rec := postJSON(h, "/api/remote/config", b)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%v 应被拒（400），得到 %d: %s", b, rec.Code, rec.Body.String())
		}
	}
	if a.cfg.Rdcli.SignalURL != "http://127.0.0.1:18080" {
		t.Fatalf("被拒的请求不应改动配置: %q", a.cfg.Rdcli.SignalURL)
	}

	// ④ 空请求体：明确报错，避免用户以为“保存成功”了
	if rec := postJSON(h, "/api/remote/config", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("空请求体应 400，得到 %d", rec.Code)
	}

	// ⑤ 传空串 = 恢复官方缺省
	rec = postJSON(h, "/api/remote/config", map[string]any{"signal_url": "", "relay_url": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复默认应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["signal_url"] != config.DefaultSignalURL || got["relay_url"] != config.DefaultRdcliRelayURL {
		t.Fatalf("空串应回落官方缺省，得到 %v / %v", got["signal_url"], got["relay_url"])
	}
}

// TestRemoteConfigSignalPathPrefix 信令地址允许带**路径前缀**。
//
// 场景：云主机 443 已被别的站点占用，不想再签子域证书时，可以在既有 server 块里
// 加 `location /relay/ { proxy_pass http://127.0.0.1:18080; }`，客户端地址填
// `https://域名/relay`。这里守住「能填、能被规范化、尾部斜杠不会拼出 //api/verify」。
func TestRemoteConfigSignalPathPrefix(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()

	for _, tc := range []struct{ in, want string }{
		{"https://relay.example.com/relay", "https://relay.example.com/relay"},
		{"https://relay.example.com/relay/", "https://relay.example.com/relay"}, // 尾部斜杠去掉，避免拼出 //api/verify
		{"relay.example.com/relay", "http://relay.example.com/relay"},           // 缺 scheme 自动补
		{"https://relay.example.com/", "https://relay.example.com"},             // 只有根路径等于无前缀
		{"https://relay.example.com/a/b", "https://relay.example.com/a/b"},      // 多级前缀也允许
	} {
		rec := postJSON(h, "/api/remote/config", map[string]any{"signal_url": tc.in})
		if rec.Code != http.StatusOK {
			t.Fatalf("%q 应被接受，得到 %d: %s", tc.in, rec.Code, rec.Body.String())
		}
		var got map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got["signal_url"] != tc.want {
			t.Fatalf("%q 规范化应为 %q，得到 %v", tc.in, tc.want, got["signal_url"])
		}
		if a.cfg.Rdcli.SignalURL != tc.want {
			t.Fatalf("内存配置未同步: %q", a.cfg.Rdcli.SignalURL)
		}
	}
}

// TestRemoteRelayCheckThroughPathPrefixProxy 端到端复现「443 已被别的站点占用」的场景。
//
// 结构完全对应文档方案 A2：真实 hbbs 挂在 127.0.0.1:18080，
// 前面是一个模拟 nginx 的反向代理——
//
//	location /relay/ { proxy_pass … }   → 转发到 hbbs
//	location /        { … }             → 由**同域名的其它站点**应答（这里返回它自己的 JSON）
//
// 断言两件事：
//
//	① 地址带路径前缀（https://域名/relay）→ 探活转绿（口令也校验过）；
//	② 地址漏写前缀（https://域名）→ 必须报 not_signal，而不是把别的站点的 200 当绿灯。
func TestRemoteRelayCheckThroughPathPrefixProxy(t *testing.T) {
	const secret = "s3cret"
	backend := httptest.NewServer(rdsignal.NewService("relay.example.com:18443", nil, secret, "relay.example.com:18443").Handler())
	defer backend.Close()
	bu, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	rp := httputil.NewSingleHostReverseProxy(bu)
	mux := http.NewServeMux()
	mux.Handle("/relay/", http.StripPrefix("/relay", rp)) // 模拟 location /relay/
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// 同域名上的另一个站点：它也有 /api/ 路由，但响应里没有 auth_required
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"site":"example"}`)
	})
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	a := newTestApp(t)
	a.cfg.Rdcli.Auth = secret

	// ① 带前缀：正常转绿
	a.cfg.Rdcli.SignalURL = proxy.URL + "/relay"
	rec := getJSON(a.Handler(), "/api/remote/relaycheck")
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != true || resp["verified"] != true {
		t.Fatalf("带路径前缀应探活成功，得到 %v", resp)
	}
	if resp["auth_required"] != true {
		t.Fatalf("口令已校验应报 auth_required=true，得到 %v", resp["auth_required"])
	}

	// ② 漏写前缀：字节上「连得通」，但应答不是本服务 —— 必须明确指出来
	a.cfg.Rdcli.SignalURL = proxy.URL
	rec = getJSON(a.Handler(), "/api/remote/relaycheck")
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != false {
		t.Fatalf("漏写前缀时不得报绿灯，得到 %v", resp)
	}
	if resp["not_signal"] != true {
		t.Fatalf("应标记 not_signal=true，得到 %v", resp)
	}
	if hint, _ := resp["hint"].(string); !strings.Contains(hint, "/relay") {
		t.Fatalf("提示里应给出带前缀的写法，得到 %q", hint)
	}
}

// TestRemoteRelayCheckAgainstInprocSignal 把 signal_url 指向真实 hbbs（进程内服务）时
// 探活必须转绿——验证「地址填对就能用」，而不是只会报错。
func TestRemoteRelayCheckAgainstInprocSignal(t *testing.T) {
	svc := rdsignal.NewService("relay.example.com:18443", nil, "", "relay.example.com:18443")
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()

	a := newTestApp(t)
	a.cfg.Rdcli.SignalURL = ts.URL
	rec := getJSON(a.Handler(), "/api/remote/relaycheck")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != true {
		t.Fatalf("指向可用 hbbs 时应 ok=true，得到 %v", resp)
	}
	if resp["signal_url"] != ts.URL {
		t.Fatalf("回显的信令地址不符: %v", resp["signal_url"])
	}
	// 探活打的是需鉴权的 /api/verify，所以应如实标记“已校验口令”；
	// 该服务端未设口令，auth_required 应为 false。
	if resp["verified"] != true || resp["auth_required"] != false {
		t.Fatalf("应标记 verified=true/auth_required=false，得到 %v", resp)
	}

	// 服务在但不是我们的 hbbs（例如 nginx 直连返 404）：要给出返回码，
	// 而不是笼统的「不可达」——两者排查方向完全不同。
	a.cfg.Rdcli.SignalURL = ts.URL + "/nope"
	rec = getJSON(a.Handler(), "/api/remote/relaycheck")
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != false {
		t.Fatalf("非 200 应 ok=false，得到 %v", resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "404") {
		t.Fatalf("错误原因应包含返回码，实际 %q", msg)
	}
}

// TestRemoteRelayCheckAuthStates 探活必须区分三种状态：
// 口令正确（绿）/ 口令缺失或不符（红，且指明是口令问题）/ 服务端未设口令（绿）。
//
// 这条用例守的是一个真实存在的坑：探活原先只打**不鉴权**的 /api/health，于是服务端
// 设了 -auth 而本机口令写错时界面照样显示“已连接”（误导性绿灯），直到真正开会话才
// 在 /api/register 上 401，用户会先去查网络和防火墙。
func TestRemoteRelayCheckAuthStates(t *testing.T) {
	svc := rdsignal.NewService("relay.example.com:18443", nil, "s3cret", "relay.example.com:18443")
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()

	a := newTestApp(t)
	a.cfg.Rdcli.SignalURL = ts.URL
	h := a.Handler()
	var resp map[string]any

	// ① 本机没填口令，而服务端要求 → 必须红，并且明确指到口令
	a.cfg.Rdcli.Auth = ""
	_ = json.Unmarshal(getJSON(h, "/api/remote/relaycheck").Body.Bytes(), &resp)
	if resp["ok"] != false || resp["auth_mismatch"] != true {
		t.Fatalf("口令缺失应报 auth_mismatch 且 ok=false: %v", resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "口令") {
		t.Fatalf("错误应点明是口令问题，实际 %q", msg)
	}
	if hint, _ := resp["hint"].(string); !strings.Contains(hint, "口令") {
		t.Fatalf("应给出可操作的修改提示，实际 %q", hint)
	}

	// ② 填对口令 → 绿，且标记“口令已校验”“服务端要求口令”
	a.cfg.Rdcli.Auth = "s3cret"
	_ = json.Unmarshal(getJSON(h, "/api/remote/relaycheck").Body.Bytes(), &resp)
	if resp["ok"] != true || resp["verified"] != true || resp["auth_required"] != true {
		t.Fatalf("口令正确应 ok/verified/auth_required 全为真: %v", resp)
	}

	// ③ 服务端未设口令 → 绿，并如实说明服务端没设口令（而不是假装校验过）
	ts2 := httptest.NewServer(rdsignal.NewService("relay.example.com:18443", nil, "", "relay.example.com:18443").Handler())
	defer ts2.Close()
	a.cfg.Rdcli.SignalURL, a.cfg.Rdcli.Auth = ts2.URL, ""
	_ = json.Unmarshal(getJSON(h, "/api/remote/relaycheck").Body.Bytes(), &resp)
	if resp["ok"] != true || resp["verified"] != true || resp["auth_required"] != false {
		t.Fatalf("服务端未设口令应 ok=true/auth_required=false: %v", resp)
	}
}
