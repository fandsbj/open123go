// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package secret

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fixedKey 构造一个确定性的测试主密钥。
func fixedKey(b byte) []byte {
	k := make([]byte, keyLen)
	for i := range k {
		k[i] = b + byte(i)
	}
	return k
}

func TestSealOpenRoundTrip(t *testing.T) {
	s, err := NewSealer(fixedKey(1), Info{Backend: BackendKeyFile})
	if err != nil {
		t.Fatalf("构造加密器失败: %v", err)
	}
	cases := []string{
		"p@ssw0rd",
		"中文密码·带符号!@#$%^&*()",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----",
		strings.Repeat("长", 1024),
		" trailing space ",
		`{"json":"看起来像结构化数据"}`,
	}
	for _, plain := range cases {
		sealed, err := s.Seal(plain)
		if err != nil {
			t.Fatalf("加密 %q 失败: %v", plain, err)
		}
		if !IsEncrypted(sealed) {
			t.Fatalf("密文应带 %s 前缀: %q", Prefix, sealed)
		}
		if strings.Contains(sealed, plain) && plain != "" {
			t.Fatalf("密文不应包含明文: %q", sealed)
		}
		got, err := s.Open(sealed)
		if err != nil {
			t.Fatalf("解密 %q 失败: %v", sealed, err)
		}
		if got != plain {
			t.Fatalf("往返不一致: 期望 %q，实际 %q", plain, got)
		}
	}
}

// TestSealIdempotent 已加密值不二次加密、空串直通，且同一明文两次加密密文不同
// （每次使用随机 nonce）。幂等性是「存量明文一次性迁移」与「旧配置导入」可重入的前提。
func TestSealIdempotent(t *testing.T) {
	s, _ := NewSealer(fixedKey(2), Info{})
	once, err := s.Seal("hello")
	if err != nil {
		t.Fatal(err)
	}
	twice, err := s.Seal(once)
	if err != nil {
		t.Fatal(err)
	}
	if twice != once {
		t.Fatalf("对密文再次 Seal 应原样返回: %q != %q", twice, once)
	}
	if v, _ := s.Seal(""); v != "" {
		t.Fatalf("空串应直通，实际 %q", v)
	}
	other, _ := s.Seal("hello")
	if other == once {
		t.Fatal("相同明文两次加密应因随机 nonce 而不同")
	}
	if got, _ := s.Open(other); got != "hello" {
		t.Fatalf("第二次密文解密失败: %q", got)
	}
}

// TestOpenCompat 非密文（历史明文/空串）原样返回，保证旧数据平滑可用；
// 而带加密前缀的值必须能解开，否则报错（见 TestOpenTamper）。
func TestOpenCompat(t *testing.T) {
	s, _ := NewSealer(fixedKey(3), Info{})
	for _, v := range []string{"", "plain-password", " 带空格的口令 ", "encrypted-looking-but-not"} {
		got, err := s.Open(v)
		if err != nil {
			t.Fatalf("Open(%q) 不应报错: %v", v, err)
		}
		if got != v {
			t.Fatalf("非密文应原样返回: %q -> %q", v, got)
		}
	}
}

// TestOpenTamper 密文被篡改（nonce、正文、认证标签）必须失败。
//
// 篡改点在**解码后的字节**上取，再重新 base64 编码，而不是直接在 base64 串上改字符：
// 末组只有 1 个明文字节时，该组第 2 个 base64 字符的低 4 位是**填充位**，不参与解码
// （`…w==` 与 `…A==` 解出的字节可能完全相同）——在填充位上"改字符"根本改不到载荷，
// 于是 Open 照常成功，测试随机失败（实测约 1/4 概率）。改字符的位置恰好落在填充位上
// 时只有「高 2 位参与解码」，A…P 之间的字符互改同样无效果。
func TestOpenTamper(t *testing.T) {
	s, _ := NewSealer(fixedKey(4), Info{})
	sealed, _ := s.Seal("s3cret")
	raw, err := base64.StdEncoding.DecodeString(sealed[len(Prefix):])
	if err != nil {
		t.Fatalf("密文主体不是合法 base64: %v", err)
	}
	// 布局：nonce(12) + 正文(len("s3cret")) + 认证标签(16)
	if want := 12 + len("s3cret") + 16; len(raw) != want {
		t.Fatalf("密文主体长度异常: %d（期望 %d）", len(raw), want)
	}
	tagAt := len(raw) - 16
	for _, i := range []int{0, 11, 12, 17, tagAt, len(raw) - 1} {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 0x01
		if _, err := s.Open(Prefix + base64.StdEncoding.EncodeToString(bad)); err == nil {
			t.Fatalf("被篡改的密文（字节 %d）应解密失败", i)
		}
	}
	// 带前缀但格式非法：必须报错，不能当成明文放行
	for _, v := range []string{Prefix + "###", Prefix + "AAAA", Prefix} {
		if _, err := s.Open(v); err == nil {
			t.Fatalf("%q 应报错（带加密前缀的值必须能解开）", v)
		}
	}
}

// TestWrongKeyFails 换一把主密钥后无法解密（模拟密钥文件被替换/跨机拷贝）。
func TestWrongKeyFails(t *testing.T) {
	a, _ := NewSealer(fixedKey(5), Info{})
	b, _ := NewSealer(fixedKey(6), Info{})
	sealed, _ := a.Seal("secret")
	if _, err := b.Open(sealed); err == nil {
		t.Fatal("不同主密钥应无法解密")
	}
}

// TestNilSealerDegrade 未启用加密时明文直通；对已有密文给出明确错误。
func TestNilSealerDegrade(t *testing.T) {
	var s *Sealer // 零值：主密钥不可用时的降级形态
	if s.Enabled() {
		t.Fatal("nil Sealer 不应报告已启用")
	}
	if v, err := s.Seal("plain"); err != nil || v != "plain" {
		t.Fatalf("nil Sealer 应明文直通，实际 (%q, %v)", v, err)
	}
	real, _ := NewSealer(fixedKey(7), Info{})
	sealed, _ := real.Seal("x")
	if _, err := s.Open(sealed); err == nil {
		t.Fatal("无主密钥时解密已有密文应报错，而不是静默返回密文")
	}
	if info := s.Info(); info.Backend != BackendNone || info.Err == "" {
		t.Fatalf("降级信息不完整: %+v", info)
	}
}

func TestIsEncrypted(t *testing.T) {
	s, _ := NewSealer(fixedKey(8), Info{})
	sealed, _ := s.Seal("v")
	if !IsEncrypted(sealed) {
		t.Fatal("合法密文应判为已加密")
	}
	for _, v := range []string{"", "v", "enc:v1:", "enc:v1:###", "enc:v2:AAAA", "ENC:V1:AAAA"} {
		if IsEncrypted(v) {
			t.Fatalf("%q 不应判为已加密", v)
		}
	}
}

// TestForDirBackend 验证按平台选择的主密钥后端、密钥文件权限与目录隔离。
func TestForDirBackend(t *testing.T) {
	Reset()
	defer Reset()

	dir := t.TempDir()
	s, info := ForDir(dir)
	if !s.Enabled() {
		t.Fatalf("加密应可用，实际降级: %+v", info)
	}
	if info.KeyID == "" {
		t.Fatal("应给出主密钥短指纹")
	}
	switch runtime.GOOS {
	case "windows":
		if info.Backend != BackendDPAPI {
			t.Fatalf("Windows 应使用 DPAPI，实际 %q（%s）", info.Backend, info.Err)
		}
		if info.Path != filepath.Join(dir, dpapiFileName) {
			t.Fatalf("DPAPI 密钥文件路径异常: %s", info.Path)
		}
		if _, err := os.Stat(info.Path); err != nil {
			t.Fatalf("DPAPI 密钥文件未生成: %v", err)
		}
	default:
		if info.Backend != BackendKeyFile {
			t.Fatalf("非 Windows 应使用密钥文件，实际 %q（%s）", info.Backend, info.Err)
		}
		fi, err := os.Stat(info.Path)
		if err != nil {
			t.Fatalf("密钥文件未生成: %v", err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("密钥文件权限过宽: %o", perm)
		}
	}

	// 同目录重复获取应命中缓存，密钥一致
	sealed, _ := s.Seal("pw")
	Reset()
	s2, _ := ForDir(dir)
	if got, err := s2.Open(sealed); err != nil || got != "pw" {
		t.Fatalf("同一目录重建加密器后应能解密: (%q, %v)", got, err)
	}

	// 不同目录密钥不同：另一目录的加密器解不开本目录的密文
	s3, _ := ForDir(t.TempDir())
	if !s3.Enabled() {
		t.Skip("第二目录加密不可用，跳过跨目录断言")
	}
	if _, err := s3.Open(sealed); err == nil {
		t.Fatal("不同配置目录的主密钥应互不通用")
	}
}

// TestForDirCorruptKeyFile 密钥文件损坏时降级为明文，且不自动重建（避免密文失配）。
func TestForDirCorruptKeyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 使用 DPAPI，另见 TestForDirDPAPIBlobCorrupt")
	}
	Reset()
	defer Reset()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, keyFileName), []byte("太短"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, info := ForDir(dir)
	if s.Enabled() {
		t.Fatal("密钥文件损坏时不应启用加密")
	}
	if info.Err == "" || info.Note == "" {
		t.Fatalf("降级信息应包含原因与提示: %+v", info)
	}
	// 文件内容不得被覆盖
	raw, _ := os.ReadFile(filepath.Join(dir, keyFileName))
	if string(raw) != "太短" {
		t.Fatal("损坏的密钥文件不应被自动重建")
	}
}

// TestForDirDPAPIBlobCorrupt Windows 下 DPAPI 密文损坏同样只降级、不重建。
func TestForDirDPAPIBlobCorrupt(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}
	Reset()
	defer Reset()
	dir := t.TempDir()
	bad := []byte("not-a-dpapi-blob")
	if err := os.WriteFile(filepath.Join(dir, dpapiFileName), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	s, info := ForDir(dir)
	if s.Enabled() {
		t.Fatal("DPAPI 密文损坏时不应启用加密")
	}
	if !strings.Contains(info.Err, "DPAPI") {
		t.Fatalf("错误信息应指明 DPAPI: %+v", info)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, dpapiFileName)); string(raw) != string(bad) {
		t.Fatal("损坏的 DPAPI 密钥文件不应被覆盖")
	}
}

// TestPassphraseBackend 环境口令模式：主密钥不落盘、盐文件生成、跨进程可复现。
func TestPassphraseBackend(t *testing.T) {
	Reset()
	defer Reset()
	dir := t.TempDir()
	t.Setenv(envPassphrase, "  correct horse battery staple  ") // 首尾空白应被裁剪

	s, info := ForDir(dir)
	if !s.Enabled() || info.Backend != BackendPassphrase {
		t.Fatalf("应启用手令后端，实际 %+v", info)
	}
	if !info.Secure {
		t.Fatal("口令派生应标记为不可迁移（Secure=true）")
	}
	if _, err := os.Stat(filepath.Join(dir, saltFileName)); err != nil {
		t.Fatalf("应生成 scrypt 盐文件: %v", err)
	}
	// 口令模式不应留下裸密钥文件
	for _, f := range []string{keyFileName, dpapiFileName} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("口令模式不应生成 %s", f)
		}
	}
	sealed, _ := s.Seal("pw")
	Reset()
	if s2, _ := ForDir(dir); mustOpen(t, s2, sealed) != "pw" {
		t.Fatal("同口令重新加载应能解密")
	}

	// 换口令 → 不同主密钥 → 解不开旧密文
	t.Setenv(envPassphrase, "another-pass")
	Reset()
	s3, _ := ForDir(dir)
	if _, err := s3.Open(sealed); err == nil {
		t.Fatal("口令变更后不应能解密旧密文")
	}
}

func mustOpen(t *testing.T, s *Sealer, sealed string) string {
	t.Helper()
	v, err := s.Open(sealed)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	return v
}

// TestConcurrentAccess 并发封套/解套（HTTP 处理器会并发调用）。
func TestConcurrentAccess(t *testing.T) {
	s, _ := NewSealer(fixedKey(9), Info{})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				plain := "pw-" + strings.Repeat("x", n)
				sealed, err := s.Seal(plain)
				if err != nil {
					t.Errorf("并发加密失败: %v", err)
					return
				}
				if got, err := s.Open(sealed); err != nil || got != plain {
					t.Errorf("并发往返失败: (%q, %v)", got, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}
