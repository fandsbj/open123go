// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package crypto

import (
	"bytes"
	"testing"
)

func TestKeyPairGenerate(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("生成密钥对失败: %v", err)
	}
	if bytes.Equal(kp.Public[:], kp.Private[:]) {
		t.Fatal("公钥与私钥不应相同")
	}
	if len(kp.PublicBytes()) != KeySize {
		t.Fatalf("公钥长度错误: %d", len(kp.PublicBytes()))
	}
}

func TestSessionRoundTrip(t *testing.T) {
	a, _ := GenerateKeyPair()
	b, _ := GenerateKeyPair()

	// a 用 b 的公钥加密，b 用 a 的公钥解密
	sa, err := NewSession(a, b.PublicBytes())
	if err != nil {
		t.Fatal(err)
	}
	sb, err := NewSession(b, a.PublicBytes())
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("hello rdcli 中文测试 🔧")
	ct, err := sa.Seal(msg)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := sb.Open(ct)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if !bytes.Equal(pt, msg) {
		t.Fatalf("往返不一致: got %q want %q", pt, msg)
	}
}

func TestSessionTamperDetected(t *testing.T) {
	a, _ := GenerateKeyPair()
	b, _ := GenerateKeyPair()
	sa, _ := NewSession(a, b.PublicBytes())
	sb, _ := NewSession(b, a.PublicBytes())

	ct, _ := sa.Seal([]byte("secret"))
	ct[len(ct)-1] ^= 0xFF // 篡改密文
	if _, err := sb.Open(ct); err == nil {
		t.Fatal("篡改密文应被检出")
	}
}

func TestSessionWrongKeyFails(t *testing.T) {
	a, _ := GenerateKeyPair()
	b, _ := GenerateKeyPair()
	c, _ := GenerateKeyPair() // 第三方
	sa, _ := NewSession(a, b.PublicBytes())
	sc, _ := NewSession(c, a.PublicBytes())

	ct, _ := sa.Seal([]byte("secret"))
	if _, err := sc.Open(ct); err == nil {
		t.Fatal("用错误公钥应解密失败")
	}
}
