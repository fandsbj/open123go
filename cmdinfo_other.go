// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package main

import "fmt"

// hasConsole 非 Windows 平台一律可写标准输出（从终端或桌面启动都能看到，
// 桌面启动时可查看启动器的输出）。
func hasConsole() bool { return true }

// showNotice 非 Windows 平台不需要弹窗兜底。
func showNotice(title, text string) {
	fmt.Println(title)
	fmt.Println(text)
}
