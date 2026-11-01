// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux || darwin

package main

import (
	"os/exec"
	"syscall"
	"time"
)

// browserSysProcAttr 让浏览器子进程成为独立进程组首领（pgid == 自身 pid），
// 这样程序退出时可用 kill(-pid) 整组杀掉，覆盖浏览器 fork 出的渲染/zygote 子进程。
func browserSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// browserAlive 返回浏览器进程是否仍存活（窗口未关）。
// 调用方需在启动后 go c.Wait() 回收——退出后 ProcessState 非 nil 即判死。
// 再用 Signal(0) 二次确认，避免 Go 尚未回收但进程已退出的情况。
func browserAlive(c *exec.Cmd) bool {
	if c == nil || c.Process == nil {
		return false
	}
	if c.ProcessState != nil {
		return false
	}
	return c.Process.Signal(syscall.Signal(0)) == nil
}

// killBrowserCmd 关闭浏览器进程及其整个进程组（覆盖渲染/zygote 子进程）。
//
// 先发 SIGTERM 让 Chromium 优雅退出（正常写盘、在 Preferences 里留下「正常退出」
// 标记），最多等 4s；超时仍不退才 SIGKILL 强杀。若直接强杀，下次启动浏览器会弹
// 「是否恢复页面？」并恢复旧会话标签页（指向已死的旧端口，报 Failed to fetch）。
func killBrowserCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM) // 整组温和关闭
	_ = cmd.Process.Signal(syscall.SIGTERM) // 进程本身兜底（若非组长）
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !browserAlive(cmd) {
			return // 已优雅退出，无需强杀
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill() // 兜底
}
