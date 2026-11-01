// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package secret 提供 123go 本地敏感信息（连接密码、私钥、代理密码、
// AI 令牌、计费 API Key 等）的落盘加密与读取时自动解密。
//
// 算法：AES-256-GCM 逐字段封套加密，密文格式为
//
//	enc:v1:<base64(nonce || ciphertext || tag)>
//
// 前缀是自描述的：Seal 对已加密的值直接原样返回（幂等），Open 对未加密的
// 值也原样返回（兼容）。因此「存量明文 → 加密」的迁移、旧版 config.json
// 的一次性导入等路径都可任意重入，不必区分调用顺序。
//
// 主密钥（32 字节随机）不硬编码，按平台以最小权限保护，见 key.go：
//   - Windows：DPAPI（CryptProtectData，绑定当前用户账户，密钥文件拷到别的机器/用户无效）
//   - 其他平台：~/.123go 下 0600 密钥文件
//   - 可选：环境变量 123GO_MASTER_PASSWORD 派生的口令密钥（主密钥完全不落盘）
//
// 设计取舍：本工具是本地单用户运维助手，要求「使用时自动解密」——即启动后
// 无需人工输入口令，因此默认走 DPAPI/密钥文件这两条免交互路径。需要更强
// 保护（例如数据库所在磁盘会被复制）时用 123GO_MASTER_PASSWORD。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	// Prefix 已加密值的前缀（含版本号，便于将来平滑升级算法）。
	Prefix = "enc:v1:"
	// keyLen 主密钥长度（AES-256）。
	keyLen = 32
	// nonceLen AES-GCM 推荐 nonce 长度。
	nonceLen = 12
	// tagLen GCM 认证标签长度。
	tagLen = 16
)

// ErrNotSealed 表示值不是密文（Open 会原样返回，不会返回该错误；
// 供调用方主动判定时使用）。
var ErrNotSealed = errors.New("不是加密值")

// Sealer 字段级封套加密器。零值（nil）表示「未启用加密」：
// Seal/Open 均原样直通，用于主密钥不可用时降级，保证功能可用。
type Sealer struct {
	aead cipher.AEAD
	info Info
}

// NewSealer 用 32 字节主密钥构造加密器。
func NewSealer(key []byte, info Info) (*Sealer, error) {
	if len(key) != keyLen {
		return nil, fmt.Errorf("主密钥长度应为 %d 字节，实际 %d", keyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead, info: info}, nil
}

// Info 描述当前加密后端（供 UI/日志展示）。
func (s *Sealer) Info() Info {
	if s == nil {
		return Info{Backend: BackendNone, Label: "未加密", Err: "加密未启用"}
	}
	return s.info
}

// Enabled 报告加密是否真的生效。
func (s *Sealer) Enabled() bool { return s != nil && s.aead != nil }

// Seal 加密一个字段值。已加密的值原样返回（幂等）；空串原样返回。
func (s *Sealer) Seal(plain string) (string, error) {
	if !s.Enabled() || plain == "" || IsEncrypted(plain) {
		return plain, nil
	}
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("生成随机数失败: %w", err)
	}
	// nonce 作为前缀随密文一起存，GCM 要求同一密钥下 nonce 唯一
	out := s.aead.Seal(nonce, nonce, []byte(plain), aad())
	return Prefix + base64.StdEncoding.EncodeToString(out), nil
}

// Open 解密一个字段值。
// 非密文（历史明文/空串）原样返回，便于平滑兼容；但只要带着本包前缀，
// 就按密文严格要求解开——格式错误、密钥不匹配都返回错误，绝不当成明文放行
// （否则损坏的密文会静默变成"口令"，且调用方无法察觉）。
func (s *Sealer) Open(v string) (string, error) {
	if v == "" || !strings.HasPrefix(v, Prefix) {
		return v, nil
	}
	if !s.Enabled() {
		return v, errors.New("该值已加密，但当前无法取得主密钥（详见加密状态）")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, Prefix))
	if err != nil {
		return v, fmt.Errorf("密文格式错误: %w", err)
	}
	if len(raw) < nonceLen+tagLen {
		return v, errors.New("密文长度不足")
	}
	nonce, ct := raw[:nonceLen], raw[nonceLen:]
	plain, err := s.aead.Open(nil, nonce, ct, aad())
	if err != nil {
		return v, errors.New("解密失败：主密钥与密文不匹配（可能来自其他用户/机器）")
	}
	return string(plain), nil
}

// IsEncrypted 报告字符串是否为本包的密文格式（含格式合法性校验，
// 避免把恰好以 enc:v1: 开头的普通口令误判为密文）。
func IsEncrypted(v string) bool {
	if !strings.HasPrefix(v, Prefix) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, Prefix))
	return err == nil && len(raw) >= nonceLen+tagLen
}

// aad 附加认证数据：绑定应用标识与算法版本，避免密文被跨用途搬运后仍能解开。
func aad() []byte { return []byte("123go-enc-v1") }

// randomBytes 生成 n 字节密码学安全随机数。
func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}
