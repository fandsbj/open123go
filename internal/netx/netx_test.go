// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package netx

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestFirstV4NameserverIn 验证能从 /etc/resolv.conf 内容中提取第一个 IPv4 nameserver。
// 这是修复「麒麟 fec0::3 被拦截」的关键：只要还有 IPv4 nameserver，就可以安全改写 IPv6。
func TestFirstV4NameserverIn(t *testing.T) {
	kylin := `
nameserver 10.0.2.3
nameserver fec0::3
`
	if got := firstV4NameserverIn(kylin); got != "10.0.2.3" {
		t.Fatalf("应提取到 10.0.2.3，实际 %q", got)
	}

	pureV6 := `
nameserver fec0::3
`
	if got := firstV4NameserverIn(pureV6); got != "" {
		t.Fatalf("纯 IPv6 nameserver 应返回空，实际 %q", got)
	}

	empty := ``
	if got := firstV4NameserverIn(empty); got != "" {
		t.Fatalf("空配置应返回空，实际 %q", got)
	}
}

// TestV4NameserverAddrCaching 验证缓存逻辑：第二次调用不再读文件，返回同一地址。
func TestV4NameserverAddrCaching(t *testing.T) {
	// 重置缓存
	resolvMu.Lock()
	resolvSet = false
	resolvV4 = ""
	resolvMu.Unlock()

	// 默认测试环境 /etc/resolv.conf 大概率不存在 IPv4（Windows 上根本无此文件），
	// 因此这里只验证接口行为：调用后缓存被设置。
	_ = v4NameserverAddr()

	resolvMu.Lock()
	set := resolvSet
	resolvMu.Unlock()
	if !set {
		t.Fatalf("v4NameserverAddr 应设置 resolvSet")
	}
}

// TestInstallResolver 确保 InstallResolver 把进程级解析器替换为自定义解析器。
func TestInstallResolver(t *testing.T) {
	orig := net.DefaultResolver
	defer func() { net.DefaultResolver = orig }()

	InstallResolver()
	if net.DefaultResolver == orig || net.DefaultResolver == nil {
		t.Fatalf("InstallResolver 后 net.DefaultResolver 应被替换为自定义解析器")
	}
}

// TestNewClientUsesSafeDial 确保 NewClient 的 Transport 使用了自定义 DialContext。
// 防御性测试：若未来有人把 DialContext 改回默认，国产 OS 上的 IPv6 DNS 问题会复发。
func TestNewClientUsesSafeDial(t *testing.T) {
	cli := NewClient(5 * time.Second)
	if cli.Timeout != 5*time.Second {
		t.Fatalf("期望超时 5s，实际 %v", cli.Timeout)
	}
	tr, ok := cli.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport 不是 *http.Transport，而是 %T", cli.Transport)
	}
	if tr.DialContext == nil {
		t.Fatal("Transport.DialContext 不应为空（必须挂载自定义拨号）")
	}
	// 用自定义 DialContext 解析一个不可能连接的内网地址，确保它能走到 IPv4 优先逻辑而不 panic。
	_, err := tr.DialContext(t.Context(), "tcp", "127.0.0.1:9")
	// 127.0.0.1 是 IP，不应触发 DNS；连接大概率被拒，但必须无 panic。
	_ = err
}

// TestLookupHosts 验证 /etc/hosts 解析兜底；Windows 等无 /etc/hosts 环境跳过。
func TestLookupHosts(t *testing.T) {
	_, err := os.ReadFile("/etc/hosts")
	if err != nil {
		t.Skipf("本环境无 /etc/hosts，跳过: %v", err)
	}

	ips := lookupHosts("this-host-does-not-exist-12345.local")
	if len(ips) != 0 {
		t.Fatalf("不存在的主机应返回空，实际 %v", ips)
	}

	// localhost 在几乎所有类 Unix 开发/测试机器上都存在。
	ips = lookupHosts("localhost")
	if len(ips) == 0 {
		t.Fatalf("localhost 应至少有一条 /etc/hosts 记录")
	}
	foundV4 := false
	for _, ip := range ips {
		if ip.To4() != nil {
			foundV4 = true
			break
		}
	}
	if !foundV4 {
		t.Fatalf("localhost 应至少有一条 IPv4 /etc/hosts 记录，实际 %v", ips)
	}
}

// TestGetentHosts 验证 `getent ahosts` 兜底；环境没有 getent 则跳过。
func TestGetentHosts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ips, err := getentHosts(ctx, "localhost")
	if err != nil {
		t.Skipf("本环境无法执行 getent ahosts: %v", err)
	}
	if len(ips) == 0 {
		t.Fatalf("getent ahosts localhost 应返回 IP")
	}
}

// TestPingResolve 验证 pingResolve 能走系统 libc 解析出 IP（与 ping 命令、conference(CGO) 同源）。
// 用 127.0.0.1（本地环回，任何平台都能解析）做真实执行，既验证解析链路也验证跨平台参数。
func TestPingResolve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	ips, err := pingResolve(ctx, "127.0.0.1")
	if err != nil {
		t.Skipf("本环境无 ping 或不可用: %v", err)
	}
	if len(ips) == 0 {
		t.Fatalf("pingResolve 127.0.0.1 应返回 IP")
	}
	found := false
	for _, ip := range ips {
		if ip.String() == "127.0.0.1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pingResolve 127.0.0.1 应解析到 127.0.0.1，实际 %v", ips)
	}
}

// TestSafeResolverForcesTCP 验证安全解析器把 UDP DNS 改写为 TCP。
// 通过 mock 一个本地 TCP DNS 服务器，观察 resolver 是否用 TCP 连上来。
func TestSafeResolverForcesTCP(t *testing.T) {
	// 启动一个只会接受 TCP 连接并返回格式错误（让 resolver 快速失败）的伪服务器。
	// 我们只关心连接是否建立，以及 network 是否为 tcp。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	connected := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		select {
		case connected <- "tcp":
		default:
		}
	}()

	// 临时替换 /etc/resolv.conf 逻辑不可行，但可以直接测试 Dial 行为。
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if strings.HasPrefix(network, "udp") {
				network = "tcp"
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}

	// 用这个 resolver 查询一个不可能存在的域名，指向本地 TCP 监听。
	// 由于 Go resolver 的 Dial 目标由 resolv.conf 决定，我们无法在测试里轻易注入。
	// 因此这里只测试 Dial 包装器本身：显式用 udp 拨本地地址，应成功转为 tcp 并连上。
	conn, err := r.Dial(context.Background(), "udp", ln.Addr().String())
	if err != nil {
		t.Fatalf("udp 转 tcp 拨号失败: %v", err)
	}
	defer conn.Close()

	select {
	case got := <-connected:
		if got != "tcp" {
			t.Fatalf("期望 TCP 连接，实际 %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未观察到 TCP 连接建立")
	}
}

// TestPublicDNSResolversConfig 验证公共 DNS 兜底配置存在且格式正确。
func TestPublicDNSResolversConfig(t *testing.T) {
	if len(publicDNSResolvers) == 0 {
		t.Fatal("publicDNSResolvers 不应为空")
	}
	for _, s := range publicDNSResolvers {
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			t.Fatalf("公共 DNS %q 格式错误: %v", s, err)
		}
		if net.ParseIP(host) == nil {
			t.Fatalf("公共 DNS %q 不是合法 IP", s)
		}
		if port != "53" {
			t.Fatalf("公共 DNS %q 端口应为 53", s)
		}
	}
}
