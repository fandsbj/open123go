// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// hideConsole 让本进程 spawn 的控制台子程序（taskkill 等）不弹出黑色控制台窗口。
// GUI 子系统（-H windowsgui）进程没有自己的控制台，子控制台程序会触发系统新建
// 一个可见的控制台窗口——必须显式 HideWindow + CREATE_NO_WINDOW 压掉。
func hideConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */}
}

// browserSysProcAttr Windows 下无需独立进程组，返回 nil。
func browserSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// browserAlive 返回浏览器进程是否仍存活（窗口未关）。
// 窗口模式（useBrowserUI）在 Windows 默认关闭，不会走到这里；按 ProcessState 判断即可。
func browserAlive(c *exec.Cmd) bool {
	if c == nil || c.Process == nil {
		return false
	}
	return c.ProcessState == nil
}

// killBrowserCmd 关闭整个浏览器进程树（/T 含子进程）。
//
// 先用不带 /F 的 taskkill 温和关闭（向窗口发 WM_CLOSE，Chromium 正常写盘并留下
// 「正常退出」标记），等 2s；超时仍不退才用 /F 强杀。若直接强杀，下次启动浏览器
// 会弹「是否恢复页面？」并恢复旧会话标签页（指向已死的旧端口，报 Failed to fetch）。
func killBrowserCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	kill := exec.Command("taskkill", "/T", "/PID", pid)
	hideConsole(kill)
	_ = kill.Run() // 温和关闭（WM_CLOSE）
	time.Sleep(2 * time.Second)
	if !browserAlive(cmd) {
		return // 已优雅退出
	}
	killF := exec.Command("taskkill", "/T", "/F", "/PID", pid)
	hideConsole(killF)
	_ = killF.Run() // 兜底强杀
}
