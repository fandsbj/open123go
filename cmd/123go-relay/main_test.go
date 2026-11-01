// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

import (
	"crypto/tls"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	rdsignal "open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// testSignal 起一个监听随机端口（127.0.0.1:0）的信令服务，返回基址与清理函数。
// 用真实 socket 而非 httptest，是为了覆盖「监听器由我们自己创建」这条真实路径。
func testSignal(t *testing.T, tlsConf *tls.Config) (base string, plainBase string, srv *http.Server) {
	t.Helper()
	svc := rdsignal.NewService("relay.test:18443", nil, "sec", "relay.test:18443")
	s, ln, err := startSignal("127.0.0.1:0", svc.Handler(), tlsConf)
	if err != nil {
		t.Fatalf("startSignal 失败: %v", err)
	}
	scheme := "http"
	if tlsConf != nil {
		scheme = "https"
	}
	return scheme + "://" + ln.Addr().String(), "http://" + ln.Addr().String(), s
}

// TestSignalServeTLSNonNilListener 守住「配了证书服务端就 panic」的回归。
//
// 旧实现走 http.Server.ServeTLS(nil, "", "")：ServeTLS 不会按 Addr 建监听，
// 而是用 nil 包出 tls.Listener{nil}，首个 Accept 即空指针 panic，进程直接退出
// （实测：中继打印「已启动」后随即 panic，信令端口从未就绪）。本测试真发一个
// HTTPS 请求，只要有人把监听器改回 nil，这里立刻炸。
func TestSignalServeTLSNonNilListener(t *testing.T) {
	cert, err := transport.GenerateSelfSigned("123go-relay")
	if err != nil {
		t.Fatalf("生成自签证书失败: %v", err)
	}
	tlsConf := transport.ServerTLS(cert)

	base, plainBase, srv := testSignal(t, tlsConf)
	defer srv.Close()

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // 自签证书
			MinVersion:         tls.VersionTLS13,
		}},
	}

	// ① 健康检查：不鉴权，应 200
	resp, err := client.Get(base + "/api/health")
	if err != nil {
		t.Fatalf("HTTPS 请求信令失败（监听器是否为 nil？）: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("/api/health 异常: %d %s", resp.StatusCode, body)
	}

	// ② 口令校验：带对的口令 200、不带 401
	req, _ := http.NewRequest(http.MethodGet, base+"/api/verify", nil)
	req.Header.Set("Authorization", "Bearer sec")
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatalf("/api/verify 请求失败: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("带正确口令应 200，得到 %d", resp2.StatusCode)
	}
	resp3, err := client.Get(base + "/api/verify")
	if err != nil {
		t.Fatalf("/api/verify（无口令）请求失败: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无口令应 401，得到 %d", resp3.StatusCode)
	}

	// ③ 明文访问 TLS 端口应被拒（400）——这解释了 nginx 明文反代会 502
	resp4, err := http.Get(plainBase + "/api/health")
	if err == nil {
		defer resp4.Body.Close()
		if resp4.StatusCode == http.StatusOK {
			t.Fatalf("明文 HTTP 不应在 TLS 监听器上成功")
		}
	}
}

// TestSignalServePlainHTTP 无证书时信令走明文 HTTP。
func TestSignalServePlainHTTP(t *testing.T) {
	base, _, srv := testSignal(t, nil)
	defer srv.Close()

	resp, err := http.Get(base + "/api/health")
	if err != nil {
		t.Fatalf("HTTP 请求信令失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("/api/health 异常: %d %s", resp.StatusCode, body)
	}
}

// TestBuildTLSRequiresCertOrSelfSigned 校验 TLS 配置的来源：显式证书优先，
// 需要服务端 TLS 而没给证书时自动自签（QUIC 场景），否则返回 nil。
func TestBuildTLSRequiresCertOrSelfSigned(t *testing.T) {
	if c, err := buildTLS("", "", false); err != nil || c != nil {
		t.Fatalf("不需要 TLS 时应返回 nil，得到 %v / %v", c, err)
	}
	c, err := buildTLS("", "", true)
	if err != nil || c == nil {
		t.Fatalf("需要 TLS 无证书时应自签，得到 %v / %v", c, err)
	}
	if len(c.Certificates) != 1 {
		t.Fatalf("自签配置应含 1 张证书，得到 %d", len(c.Certificates))
	}
	if _, err := buildTLS("/no/such/cert.pem", "/no/such/key.pem", true); err == nil {
		t.Fatalf("证书路径不存在时应报错")
	}
}

// TestEnforceRequireAccount 覆盖强制注册开关（账户令牌门禁）的提升与报错。
func TestEnforceRequireAccount(t *testing.T) {
	// ① 关闭：不改 mode，不报错
	c := &config{AuthMode: authModeOpen}
	if err := enforceRequireAccount(c); err != nil {
		t.Fatalf("关闭时不应报错: %v", err)
	}
	if c.AuthMode != authModeOpen {
		t.Fatalf("关闭时不应改 mode，得到 %s", c.AuthMode)
	}

	// ② 开启 + 未配 jwt_secret：必须报错（无法校验账户令牌）
	c0 := &config{AuthMode: authModeOpen, RequireAccount: true}
	if err := enforceRequireAccount(c0); err == nil {
		t.Fatal("开启但 jwt_secret 为空应报错")
	}

	// ③ 开启 + open + jwt_secret：open 被覆盖（不提升为 device，改为仅账户令牌）
	c2 := &config{AuthMode: authModeOpen, RequireAccount: true, JWTSecret: "secret"}
	if err := enforceRequireAccount(c2); err != nil {
		t.Fatalf("开启+open+jwt 不应报错: %v", err)
	}
	if c2.AuthMode != authModeOpen {
		t.Fatalf("开启时 open 应保留 open（仅账户令牌模式），得到 %s", c2.AuthMode)
	}

	// ④ 开启 + shared + jwt_secret：保持 shared（本测试只验证不崩）
	c3 := &config{AuthMode: authModeShared, RequireAccount: true, JWTSecret: "secret"}
	if err := enforceRequireAccount(c3); err != nil {
		t.Fatalf("开启+shared 不应报错: %v", err)
	}
}
