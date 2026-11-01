// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package netx

import "os/exec"

// hideConsole 非 Windows 平台无「GUI 进程 spawn 控制台程序弹黑窗」问题，
// 无需处理（macOS/Linux spawn 控制台工具不会显示窗口）。
func hideConsole(_ *exec.Cmd) {}
