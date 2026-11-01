// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

// Windows 专属：
// GUI 子系统（-H windowsgui）程序从终端/管道启动时能继承标准输出句柄（可直接取值），
// 从资源管理器双击启动时标准输出不可用——此时改用弹窗展示结果，
// 避免 `123go -ai-token` 静默无输出。
var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetStdHandle     = kernel32.NewProc("GetStdHandle")
	procGetFileType      = kernel32.NewProc("GetFileType")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")

	// user32 / procMessageBoxW 放在本文件（构建标签 windows，覆盖 386）：
	// showNotice 在 386 上也用到 MessageBoxW，而 main_windows.go 已限制为 windows && !386，
	// 故把声明移到这里，保证 386 也能链接。main_windows.go 的其它 user32 子过程复用同一变量。
	user32         = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW = user32.NewProc("MessageBoxW")
)

const (
	stdOutputHandle = ^uintptr(0) - 10 // STD_OUTPUT_HANDLE = -11
	fileTypeUnknown = 0
)

// hasConsole 报告标准输出是否可用（控制台 / 管道 / 重定向文件都算可用）。
func hasConsole() bool {
	h, _, _ := procGetStdHandle.Call(stdOutputHandle)
	if h == 0 || h == ^uintptr(0) { // NULL 或 INVALID_HANDLE_VALUE
		return false
	}
	t, _, _ := procGetFileType.Call(h)
	return t != fileTypeUnknown
}

// showNotice 弹出信息框（MB_OK | MB_ICONINFORMATION | MB_SETFOREGROUND）。
func showNotice(title, text string) {
	t, err1 := syscall.UTF16PtrFromString(title)
	m, err2 := syscall.UTF16PtrFromString(text)
	if err1 != nil || err2 != nil {
		return
	}
	const (
		mbOK            = 0x00000000
		mbIconInfo      = 0x00000040
		mbSetForeground = 0x00010000
	)
	_, _, _ = procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)),
		uintptr(mbOK|mbIconInfo|mbSetForeground))
}
