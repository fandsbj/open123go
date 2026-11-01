// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package sshx

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// checkHostKey 校验并（按需）记录远程主机密钥，策略等同现代 OpenSSH 默认
// （StrictHostKeyChecking=accept-new）：
//   - 主机密钥在 known_hosts 中不存在 → 追加放行，返回 added=true
//   - 主机密钥已知且一致 → 放行，added=false
//   - 主机密钥已知但变更 → 返回错误（疑似中间人攻击）
//
// 调用方（Connect / Reconnect）用返回的 added 标记 Session.HostKeyNew。
// khMu 串行化“读取-判定-追加”，避免并发连接读到半写行。
//
// 注意：本工程使用的 golang.org/x/crypto/ssh/knownhosts 为经典 API——New
// 返回 ssh.HostKeyCallback，且未导出 IsHostKeyNotFound / ErrKeyFileDoesNotExist。
// 因此“未知主机”通过 *knownhosts.KeyError 的 Want 字段为空来判定，对版本无依赖。
func (m *Manager) checkHostKey(hostname string, remote net.Addr, key ssh.PublicKey) (added bool, err error) {
	m.khMu.Lock()
	defer m.khMu.Unlock()

	// 文件不存在 → 首次连接，直接追加放行（accept-new）
	if _, serr := os.Stat(m.knownHostsPath); serr != nil {
		if os.IsNotExist(serr) {
			if werr := appendKnownHost(m.knownHostsPath, hostname, key); werr != nil {
				return false, fmt.Errorf("sshx: 写入 known_hosts 失败: %w", werr)
			}
			return true, nil
		}
		return false, fmt.Errorf("sshx: 检查 known_hosts 失败: %w", serr)
	}

	cb, lerr := knownhosts.New(m.knownHostsPath)
	if lerr != nil {
		return false, fmt.Errorf("sshx: 读取 known_hosts 失败: %w", lerr)
	}

	verr := cb(hostname, remote, key)
	if verr == nil {
		return false, nil // 已知且一致
	}
	if isUnknownHost(verr) { // 已知文件存在但本主机未记录 → 追加放行
		if werr := appendKnownHost(m.knownHostsPath, hostname, key); werr != nil {
			return false, fmt.Errorf("sshx: 追加 known_hosts 失败: %w", werr)
		}
		return true, nil
	}
	// 已知且密钥变更（或解析错误）——拒绝，疑似 MITM
	return false, fmt.Errorf("sshx: 主机密钥校验失败（可能为中间人攻击）: %w", verr)
}

// isUnknownHost 判定错误是否仅为“主机未记录”（而非密钥变更）。
// 经典 knownhosts API 通过 *knownhosts.KeyError.Want 为空表达“未知主机”。
func isUnknownHost(err error) bool {
	var ke *knownhosts.KeyError
	if errors.As(err, &ke) {
		return len(ke.Want) == 0
	}
	return false
}

// appendKnownHost 将一条主机密钥追加到 known_hosts（格式: hostname:port keytype base64key）。
func appendKnownHost(path, hostname string, key ssh.PublicKey) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := hostname + " " + string(ssh.MarshalAuthorizedKey(key))
	if _, err := f.WriteString(line); err != nil {
		return err
	}
	return nil
}
