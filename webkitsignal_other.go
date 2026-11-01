// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !linux || !arm64

package main

// initWebKitSignalWorkaround 空实现。
// 仅 linux/arm64 上的 glaze(purego) 嵌入 WebKitGTK 需要修复 JSC 的 SIGUSR1 GC 信号
// 在普通 Go 线程上污染上下文导致的 GC 解栈崩溃（见 webkitsignal_linux_arm64.go）。
// 其他平台（Windows/macOS 用系统 WebView，或 linux 非 arm64 架构）无需处理。
func initWebKitSignalWorkaround() {}

// SetUIThreadID 空实现：仅 linux/arm64 需要记录 UI 线程 TID 供信号拦截器判断。
func SetUIThreadID() {}
