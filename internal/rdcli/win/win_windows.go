// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

// Package win 把 rdcli 在 Windows 上需要的少量系统度量封装成纯 Go 零 CGO 调用，
// 供 capture（采集）与 inject（注入）两个包共享，避免坐标空间各算各的导致鼠标偏移。
//
// 关键点：多显示器下要用“虚拟桌面”（virtual screen）而非“主显示器”（primary）。
// 虚拟桌面是包含所有显示器的整体边界，坐标原点可能是负数（某显示器位于主屏左侧时）。
// 采集与注入都基于同一个虚拟桌面坐标系，鼠标才不会在副屏上偏。
package win

import "syscall"

var user32 = syscall.NewLazyDLL("user32.dll")

// GetSystemMetrics 指标索引（winuser.h）。
const (
	SM_XVIRTUALSCREEN  = 76 // 虚拟桌面左边界
	SM_YVIRTUALSCREEN  = 77 // 虚拟桌面上边界（可能为负数）
	SM_CXVIRTUALSCREEN = 78 // 虚拟桌面宽度（全部显示器合并）
	SM_CYVIRTUALSCREEN = 79 // 虚拟桌面高度
	SM_CMONITORS       = 80 // 显示器数量
)

func metrics(idx int) int {
	r, _, _ := user32.NewProc("GetSystemMetrics").Call(uintptr(idx))
	return int(int32(r))
}

// VirtualScreen 返回虚拟桌面（全部显示器合并）的边界与尺寸。
// 单显示器时退化为该显示器本身（左上为 0,0）。
func VirtualScreen() (x, y, w, h int) {
	return metrics(SM_XVIRTUALSCREEN), metrics(SM_YVIRTUALSCREEN),
		metrics(SM_CXVIRTUALSCREEN), metrics(SM_CYVIRTUALSCREEN)
}

// MonitorCount 返回当前系统显示器数量。
func MonitorCount() int { return metrics(SM_CMONITORS) }

// ensureDPIAware 让进程声明 DPI 感知，根除 Windows 下鼠标定位系统性偏移。
//
// 根因：Windows 进程默认 PROCESS_DPI_UNAWARE，此时 GetSystemMetrics 返回的是
// DPI 虚拟化的「逻辑像素」（例如 3840×2160@150% 被报成 2560×1440）；而 SendInput
// 的 MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK 绝对坐标实际落在真实物理虚拟桌面。
// 采集端（GDI/DXGI）与注入端 win.VirtualScreen() 都来自 GetSystemMetrics，于是
// 逻辑像素经 0..65535 归一化后被映射到物理像素，产生「越往右下越偏」的偏移——
// Linux 无 DPI 虚拟化、直接发物理像素，故不受影响。
//
// 声明感知后 GetSystemMetrics 恢复返回真实物理像素，采集端与注入端坐标系重新对齐，
// 鼠标偏移消除。必须在最早时机执行（本包 init），早于任何 GetSystemMetrics 调用。
func init() { ensureDPIAware() }

func ensureDPIAware() {
	const (
		// shcore!SetProcessDpiAwareness（Win8.1+），值 2 = PROCESS_PER_MONITOR_DPI_AWARE
		pmAware = 2
	)
	// 首选：每显示器 v2 感知（对多显示器不同 DPI + WebView 最友好）。
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 在 Win32 里是 (HANDLE)-4，
	// 即 uintptr 全 1 仅最低 2 位为 0，用 ^uintptr(3) 表达（直接写 -4 会溢出 uintptr）。
	if p, _, _ := user32.NewProc("SetProcessDpiAwarenessContext").Call(^uintptr(3)); p != 0 {
		return
	}
	// 回退：shcore 的每显示器感知（Win8.1+）。
	if shcore := syscall.NewLazyDLL("shcore.dll"); shcore != nil {
		if p, _, _ := shcore.NewProc("SetProcessDpiAwareness").Call(pmAware); p == 0 {
			return
		}
	}
	// 最后回退：user32!SetProcessDPIAware（Vista+，系统级 DPI 感知，足以消除虚拟化）。
	user32.NewProc("SetProcessDPIAware").Call()
}
