// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package sshtest 提供用于“真机联调”的内置 SSH+SFTP 测试服务器。
//
// 它用 golang.org/x/crypto/ssh 实现真实的 SSH 服务端（密码认证），
// 并用 github.com/pkg/sftp 提供真实的 SFTP 子系统，根目录被限定在
// 一个临时目录。这样可以在不依赖外部 OpenSSH 的前提下，对 123go 的
// 真实客户端代码路径（known_hosts 校验、断线重连、SFTP 操作、剪贴板
// 跨会话拷贝/本机下载）做端到端验证。
//
// 同时被 integration 集成测试与 cmd/testssh（手动联调用）复用。
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"sync"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Server 一个运行中的测试 SSH+SFTP 服务器实例。
type Server struct {
	Addr     string // 形如 127.0.0.1:54321
	Host     string // 解析后的主机
	Port     int    // 解析后的端口
	User     string
	Password string
	HostKey  ssh.PublicKey // 当前主机公钥
	RootDir  string        // SFTP 根目录（真实 OS 目录）

	listener net.Listener
	mu       sync.Mutex
	hostKey  ssh.Signer // 当前主机私钥签名器（可被 RotateHostKey 替换）
	conns    map[net.Conn]bool
	closed   bool
}

// StartServer 在 localhost 随机端口启动一个真实 SSH+SFTP 服务，返回其句柄。
// 调用方结束后应调用 Stop 释放监听与临时目录。
func StartServer() (*Server, error) {
	return StartServerAddr("127.0.0.1:0")
}

// StartServerAddr 在指定地址（如 "127.0.0.1:0" 或 "127.0.0.1:22334"）启动测试服务器。
// 用于需要复用固定端口的回归测试（服务端先停后起、验证客户端持续自动重连）。
func StartServerAddr(addr string) (*Server, error) {
	signer, pub, err := newKey()
	if err != nil {
		return nil, err
	}
	return startServerWithKey(addr, signer, pub)
}

// Restart 在「同一地址 + 同一主机密钥」重新拉起一个等价服务器，
// 用于模拟「服务进程重启但主机身份不变」的断线自动重连场景（避免主机密钥变更被防 MITM 拒绝）。
func (s *Server) Restart() (*Server, error) {
	return startServerWithKey(s.Addr, s.hostKey, s.HostKey)
}

// startServerWithKey 用指定主机密钥在指定地址启动服务器（内部复用）。
func startServerWithKey(addr string, signer ssh.Signer, pub ssh.PublicKey) (*Server, error) {
	root, err := os.MkdirTemp("", "sshtest-root-")
	if err != nil {
		return nil, fmt.Errorf("sshtest: 创建根目录失败: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("sshtest: 监听失败: %w", err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscanf(portStr, "%d", &port)

	s := &Server{
		Addr:     ln.Addr().String(),
		Host:     host,
		Port:     port,
		User:     "testuser",
		Password: "testpass",
		HostKey:  pub,
		RootDir:  root,
		listener: ln,
		hostKey:  signer,
		conns:    map[net.Conn]bool{},
	}
	go s.acceptLoop()
	return s, nil
}

// RotateHostKey 替换主机密钥（模拟运维中更换主机密钥的场景），
// 返回新的主机公钥。此后新连接将使用新密钥，旧连接不受影响。
func (s *Server) RotateHostKey() (ssh.PublicKey, error) {
	signer, pub, err := newKey()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.hostKey = signer
	s.HostKey = pub
	s.mu.Unlock()
	return pub, nil
}

// CloseAllClients 关闭当前所有已接受的客户端连接（模拟网络中断/服务端重启），
// 返回被关闭的连接数。用于验证客户端断线重连。
func (s *Server) CloseAllClients() int {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	return len(conns)
}

// KnownHostsLine 返回应写入 known_hosts 的一行（用于手动联调时核对）。
func (s *Server) KnownHostsLine() string {
	return knownhosts.Line([]string{s.Addr}, s.HostKey)
}

// Stop 停止服务器并清理临时根目录。
func (s *Server) Stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ln := s.listener
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	s.CloseAllClients()
	_ = os.RemoveAll(s.RootDir)
}

// ---- 内部实现 ----

func (s *Server) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return // 监听器已关闭
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			return
		}
		s.conns[conn] = true
		s.mu.Unlock()
		go s.handleConn(conn)
	}
}

func (s *Server) handleConn(nc net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, nc)
		s.mu.Unlock()
		nc.Close()
	}()

	s.mu.Lock()
	hk := s.hostKey
	s.mu.Unlock()

	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == s.User && string(pass) == s.Password {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("sshtest: 密码错误")
		},
		NoClientAuth: false,
	}
	config.AddHostKey(hk)

	sshConn, chans, reqs, err := ssh.NewServerConn(nc, config)
	if err != nil {
		return
	}
	// 处理全局请求（如客户端 keepalive），不回复不阻塞
	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "sshtest: 仅支持 session 通道")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs)
	}
	_ = sshConn.Close()
}

// handleSession 仅服务 sftp 子系统；其余请求一律拒绝。
func (s *Server) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		if req.Type == "subsystem" && len(req.Payload) >= 4 {
			// 负载为 SSH 字符串：uint32 长度 + 名称
			name := string(req.Payload[4:])
			if name == "sftp" {
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.RootDir))
				if err != nil {
					return
				}
				_ = server.Serve()
				return
			}
		}
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
}

// newKey 生成一对 ed25519 密钥，返回签名器与公钥。
func newKey() (ssh.Signer, ssh.PublicKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, nil, err
	}
	return signer, signer.PublicKey(), nil
}
