// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package remote 123go 远程协助的“文件传输”通道。
//
// 屏幕协助（采集 / 帧差分 / 编码 / 传输 / 端到端加密 / 键鼠注入）已完全迁至
// internal/rdcli；本包不再包含 VNC / RDP 等外部协议隧道代码，只保留在既有中继
// （internal/relay）之上搬运文件的子通道，供“文件传输”标签页使用。
//
// 拓扑：
//
//	受助机 HostFile(本机目录 root) ──中继(code+"-file")──▶ 操作员 ServeFileWS(浏览器)
//
// 与屏幕通道分开命名空间（code+"-file"），因此可以并行存在、互不干扰。
package remote

import (
	"crypto/rand"
	"encoding/hex"
)

// GenerateCode 生成随机会话码（8 位十六进制），供文件传输两端共享。
func GenerateCode() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
