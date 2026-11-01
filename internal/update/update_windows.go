// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package update

import (
	"os"
	"os/exec"
	"syscall"
)

// applyAsset 在 Windows 上 detached 启动 InnoSetup 安装包（升级模式）。父进程随后
// 退出（调用方负责 doQuit）以释放被占用的旧 exe，安装包独立完成覆盖升级（相同 AppId）。
func applyAsset(path string) error {
	cmd := exec.Command(path)
	// DETACHED_PROCESS：使安装进程独立于父进程，父进程退出后安装包仍运行。
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Start()
}
