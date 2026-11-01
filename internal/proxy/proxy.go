// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package proxy 提供 SSH/SFTP 连接的代理拨号能力。
// 支持 SOCKS5（RFC 1928，含用户名/密码认证）与 HTTP/HTTPS CONNECT 代理，
// 全部基于标准库与 golang.org/x/net 实现，纯 Go、零 CGO。
package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"strconv"

	"golang.org/x/net/proxy"
)

// Spec 代理连接参数。
type Spec struct {
	Type string // none | socks5 | http | https
	Addr string // 代理地址 host:port
	User string // 认证用户名（可空）
	Pass string // 认证密码（可空）
}

// IsEnabled 返回是否启用代理。
func (s Spec) IsEnabled() bool {
	return s.Type != "" && s.Type != "none" && s.Addr != ""
}

// Dial 通过（可选的）代理建立到 target 的连接。
// 未启用代理时等价于 net.Dialer.DialContext。
func Dial(ctx context.Context, s Spec, network, target string) (net.Conn, error) {
	if !s.IsEnabled() {
		var d net.Dialer
		return d.DialContext(ctx, network, target)
	}
	switch s.Type {
	case "socks5":
		return dialSocks5(ctx, s, network, target)
	case "http", "https":
		return dialHTTPConnect(ctx, s, target)
	default:
		return nil, fmt.Errorf("proxy: 不支持的代理类型 %q", s.Type)
	}
}

// dialSocks5 使用 golang.org/x/net/proxy 的 SOCKS5 实现。
func dialSocks5(ctx context.Context, s Spec, network, target string) (net.Conn, error) {
	var auth *proxy.Auth
	if s.User != "" {
		auth = &proxy.Auth{User: s.User, Password: s.Pass}
	}
	d, err := proxy.SOCKS5("tcp", s.Addr, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("proxy: socks5 初始化失败: %w", err)
	}
	if cd, ok := d.(proxy.ContextDialer); ok {
		return cd.DialContext(ctx, network, target)
	}
	// 兜底：不支持的类型回退到无上下文拨号
	return d.Dial(network, target)
}

// dialHTTPConnect 实现 HTTP/HTTPS 代理的 CONNECT 隧道。
func dialHTTPConnect(ctx context.Context, s Spec, target string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", s.Addr)
	if err != nil {
		return nil, fmt.Errorf("proxy: 连接代理 %s 失败: %w", s.Addr, err)
	}

	// HTTPS 代理：先与代理建立 TLS，再在其上发送 CONNECT
	if s.Type == "https" {
		host := hostOnly(s.Addr)
		conn = tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	}

	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if s.User != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(s.User + ":" + s.Pass))
		req += "Proxy-Authorization: Basic " + cred + "\r\n"
	}
	req += "Proxy-Connection: keep-alive\r\n\r\n"

	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy: 发送 CONNECT 失败: %w", err)
	}

	resp, err := httpReadResponse(conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.code != 200 {
		conn.Close()
		return nil, fmt.Errorf("proxy: 代理拒绝 CONNECT: %d %s", resp.code, resp.message)
	}
	return conn, nil
}

// simpleResponse 极简 HTTP 响应头解析结果。
type simpleResponse struct {
	code    int
	message string
}

// httpReadResponse 读取代理对 CONNECT 的响应头（不读 body，CONNECT 成功后字节流归隧道所有）。
func httpReadResponse(conn net.Conn) (*simpleResponse, error) {
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("proxy: 读取代理响应失败: %w", err)
	}
	// 解析 "HTTP/1.1 200 Connection established"
	var ver, message string
	var code int
	if _, err := fmt.Sscanf(line, "%s %d %s", &ver, &code, &message); err != nil {
		return nil, fmt.Errorf("proxy: 代理响应格式异常: %q", line)
	}
	// 丢弃剩余响应头直到空行
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("proxy: 读取代理响应头失败: %w", err)
		}
		if l == "\r\n" || l == "\n" {
			break
		}
	}
	return &simpleResponse{code: code, message: message}, nil
}

// hostOnly 从 host:port 中取出 host（支持 IPv6 字面量）。
func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// NormalizeAddr 补全代理地址缺省端口。
func NormalizeAddr(addr string, defaultPort int) string {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, strconv.Itoa(defaultPort))
	}
	return addr
}

// QuoteURL 用于日志的安全展示（隐藏密码）。
func QuoteURL(s Spec) string {
	u := url.URL{Scheme: s.Type, Host: s.Addr}
	if s.User != "" {
		u.User = url.User(s.User)
	}
	return u.String()
}
