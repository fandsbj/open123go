// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

// testKey 生成一把临时 ed25519 公钥（每次调用都不同，用于“密钥变更”判定）。
func testKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 ed25519 失败: %v", err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("构造 ssh 公钥失败: %v", err)
	}
	return k
}

// TestCheckHostKey_AcceptNew 首次连接（文件不存在）→ 追加并 added=true。
func TestCheckHostKey_AcceptNew(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	m := NewManager(kh)
	key := testKey(t)
	added, err := m.checkHostKey("example.com:22", &net.TCPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 22}, key)
	if err != nil {
		t.Fatalf("首次连接不应报错: %v", err)
	}
	if !added {
		t.Fatalf("首次连接应 added=true")
	}
	data, rerr := os.ReadFile(kh)
	if rerr != nil || len(data) == 0 {
		t.Fatalf("known_hosts 应已写入: %v", rerr)
	}
}

// TestCheckHostKey_KnownConsistent 已知且一致 → added=false, 无错误。
func TestCheckHostKey_KnownConsistent(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	m := NewManager(kh)
	key := testKey(t)
	addr := &net.TCPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 22}

	if _, err := m.checkHostKey("example.com:22", addr, key); err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}
	added, err := m.checkHostKey("example.com:22", addr, key)
	if err != nil {
		t.Fatalf("已知一致不应报错: %v", err)
	}
	if added {
		t.Fatalf("已知主机不应再次 added")
	}
}

// TestCheckHostKey_Mismatch 已知但密钥变更 → 拒绝（MITM）。
func TestCheckHostKey_Mismatch(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	m := NewManager(kh)
	addr := &net.TCPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 22}
	if _, err := m.checkHostKey("example.com:22", addr, testKey(t)); err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}
	// 第二次用不同密钥 → 应拒绝
	_, err := m.checkHostKey("example.com:22", addr, testKey2(t))
	if err == nil {
		t.Fatalf("密钥变更应被拒绝（防 MITM）")
	}
}

// testKey2 另一把测试公钥（与 testKey 不同，用于“密钥变更”判定）。
func testKey2(t *testing.T) ssh.PublicKey {
	t.Helper()
	return testKey(t)
}
