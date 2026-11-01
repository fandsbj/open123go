// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package crypto 实现 RustDesk 线风格的端到端加密通道：基于 NaCl crypto_box
// （Curve25519 密钥交换 + XSalsa20 流密码 + Poly1305 MAC），纯 Go 零 CGO
// （依赖 golang.org/x/crypto/nacl/box）。
//
// 设计要点：
//   - 每个对等体持有 NaCl 密钥对（公钥可公开，私钥保密）。
//   - 配对后双方用对端公钥 + 自身私钥构造共享密钥，对每条消息用随机 24 字节
//     nonce 做 Seal/Open。nonce 随密文一起发送（首 24 字节），无需额外同步计数。
//   - 中继（hbbr）只转发密文，无法解密；密钥永不离开两端。
package crypto

import (
	"crypto/rand"
	"errors"

	"golang.org/x/crypto/nacl/box"
)

// KeySize 公钥/私钥长度（Curve25519，32 字节）。
const KeySize = 32

// KeyPair 一对 NaCl 密钥。
type KeyPair struct {
	Public  [KeySize]byte
	Private [KeySize]byte
}

// GenerateKeyPair 生成新的 Curve25519 密钥对。
func GenerateKeyPair() (*KeyPair, error) {
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeyPair{Public: *pub, Private: *priv}, nil
}

// PublicBytes 返回公钥的切片拷贝（用于网络传输）。
func (k *KeyPair) PublicBytes() []byte {
	b := make([]byte, KeySize)
	copy(b, k.Public[:])
	return b
}

// Session 封装与某一对端的加密会话。
type Session struct {
	localPriv [KeySize]byte
	remotePub [KeySize]byte
}

// NewSession 用本地私钥与对端公钥构造会话。
func NewSession(local *KeyPair, remotePub []byte) (*Session, error) {
	if len(remotePub) != KeySize {
		return nil, errors.New("对端公钥长度错误")
	}
	s := &Session{localPriv: local.Private}
	copy(s.remotePub[:], remotePub)
	return s, nil
}

// Seal 加密明文，返回“nonce(24) || ciphertext”，可直接走传输层发送。
func (s *Session) Seal(plaintext []byte) ([]byte, error) {
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	sealed := box.Seal(nil, plaintext, &nonce, &s.remotePub, &s.localPriv)
	out := make([]byte, 0, 24+len(sealed))
	out = append(out, nonce[:]...)
	out = append(out, sealed...)
	return out, nil
}

// Open 解密“nonce(24) || ciphertext”，返回明文。
func (s *Session) Open(packet []byte) ([]byte, error) {
	if len(packet) < 24 {
		return nil, errors.New("密文过短，缺少 nonce")
	}
	var nonce [24]byte
	copy(nonce[:], packet[:24])
	plaintext, ok := box.Open(nil, packet[24:], &nonce, &s.remotePub, &s.localPriv)
	if !ok {
		return nil, errors.New("解密失败（密钥不符或被篡改）")
	}
	return plaintext, nil
}
