// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package netx

import (
	"os/exec"
	"syscall"
)

// createNoWindow = CREATE_NO_WINDOW：子进程不创建控制台窗口。
// 与 HideWindow 双保险：HideWindow 隐藏继承/新建的控制台，CREATE_NO_WINDOW
// 直接不为控制台程序分配新控制台（GUI 子系统进程 spawn ping/taskkill 等时，
// 若不加此标志，Windows 会为每个子进程弹出黑色控制台窗口——即启动「闪很多黑窗」）。
const createNoWindow = 0x08000000

// hideConsole 让本进程 spawn 的控制台子程序不弹出黑色控制台窗口。
// 仅 Windows 需要：GUI 子系统（-H windowsgui）进程没有自己的控制台，
// 子控制台程序会触发系统新建一个可见的控制台窗口。
func hideConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
