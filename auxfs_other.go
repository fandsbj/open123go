// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package main

import (
	"fmt"
	"unsafe"
)

// auxWndFullscreen 非 Windows 平台的桩：原生无边框全屏只在 Windows 实现
// （user32 改窗口样式，见 auxfs_windows.go）。main 的 toggleAuxFullscreen
// 在调用前已按 runtime.GOOS 拦截，本函数仅为满足跨平台编译而存在；
// 万一被调到，返回明确错误让前端回退浏览器 Fullscreen API。
func auxWndFullscreen(_ unsafe.Pointer, _ bool) error {
	return fmt.Errorf("当前平台不支持原生窗口全屏（由页面浏览器处理）")
}
