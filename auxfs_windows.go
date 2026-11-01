// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package main

// 独立窗口的 Windows 原生全屏：user32 边框式全屏（borderless fullscreen）。
//
// 为什么不用页面 requestFullscreen：WebView2 的元素全屏只作用于 WebView 控件
// 本身，除非宿主处理 ContainsFullScreenElementChanged 并自己缩放外层窗口——
// glaze 没有做这件事，用户点「全屏」看不到任何变化。于是由 Go 侧直接改 HWND：
// 去掉标题栏/边框，铺满所在显示器；还原时恢复原样式与原位置。
//
// 全部走 syscall 直调（纯 Go 零 CGO），与本项目其它 Windows 交互的做法一致。

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

var (
	user32Fs           = syscall.NewLazyDLL("user32.dll")
	procGetWindowLong  = user32Fs.NewProc("GetWindowLongPtrW")
	procSetWindowLong  = user32Fs.NewProc("SetWindowLongPtrW")
	procSetWindowPosFs = user32Fs.NewProc("SetWindowPos")
	procGetWindowRect  = user32Fs.NewProc("GetWindowRect")
	procMonitorFromWin = user32Fs.NewProc("MonitorFromWindow")
	procGetMonitorInfo = user32Fs.NewProc("GetMonitorInfoW")
)

// GetWindowLongPtrW 的索引常量（winuser.h）。
const (
	// gwlStyleFs = GWL_STYLE(-16)。写成 ^uintptr(15)（即按位取反）：
	// uintptr 无符号，直接写 -16 常量会在转换时溢出编译失败。
	gwlStyleFs = ^uintptr(15)

	wsCaptionFs    = 0x00C00000
	wsThickframeFs = 0x00040000
	wsSysmenuFs    = 0x00080000
	wsMinimizeFs   = 0x00020000
	wsMaximizeFs   = 0x00010000

	hwndTopFs = 0

	swpNosizeFs        = 0x0001
	swpNomoveFs        = 0x0002
	swpNoredrawFs      = 0x0008
	swpNoactivateFs    = 0x0010
	swpFramechangedFs  = 0x0020
	swpNoownerzorderFs = 0x0200

	monitorDefaultToNearest = 2
)

// rect 与 Windows RECT 等价。
type rectFs struct {
	Left, Top, Right, Bottom int32
}

// monitorInfo 与 Windows MONITORINFO 等价（40 字节）。
type monitorInfoFs struct {
	CbSize    uint32
	RcMonitor rectFs
	RcWork    rectFs
	DwFlags   uint32
}

// savedWndState 进入全屏前的窗口样式与位置（还原用）。
type savedWndState struct {
	style   uintptr
	wndRect rectFs
}

// fsMu 保护 savedFs；HWND → 进全屏前的状态。
var (
	savedFs = map[uintptr]savedWndState{}
	fsMu    sync.Mutex
)

// auxWndFullscreen 把 hwnd 切换为无边框铺满所在显示器（on=true）或还原（on=false）。
func auxWndFullscreen(hwnd unsafe.Pointer, on bool) error {
	if hwnd == nil {
		return fmt.Errorf("窗口句柄为空")
	}
	h := uintptr(hwnd)

	if on {
		// 已在全屏则幂等返回
		fsMu.Lock()
		_, already := savedFs[h]
		fsMu.Unlock()
		if already {
			return nil
		}
		style, _, _ := procGetWindowLong.Call(h, uintptr(gwlStyleFs))
		var rc rectFs
		r1, _, _ := procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc)))
		if r1 == 0 {
			return fmt.Errorf("GetWindowRect 失败")
		}
		fsMu.Lock()
		savedFs[h] = savedWndState{style: style, wndRect: rc}
		fsMu.Unlock()

		// 去掉标题栏/可缩放边框/系统菜单，保留 WS_POPUP 形态（style 里本就有 POPUP 位之外的位不动）
		popup := style &^ (wsCaptionFs | wsThickframeFs | wsSysmenuFs | wsMinimizeFs | wsMaximizeFs)
		procSetWindowLong.Call(h, uintptr(gwlStyleFs), popup)

		var mi monitorInfoFs
		mi.CbSize = uint32(unsafe.Sizeof(mi))
		mon, _, _ := procMonitorFromWin.Call(h, uintptr(monitorDefaultToNearest))
		if mon == 0 {
			return fmt.Errorf("MonitorFromWindow 失败")
		}
		if r1, _, _ := procGetMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&mi))); r1 == 0 {
			return fmt.Errorf("GetMonitorInfo 失败")
		}
		m := mi.RcMonitor
		procSetWindowPosFs.Call(
			h, uintptr(hwndTopFs),
			uintptr(m.Left), uintptr(m.Top),
			uintptr(m.Right-m.Left), uintptr(m.Bottom-m.Top),
			uintptr(swpFramechangedFs|swpNoownerzorderFs|swpNoactivateFs),
		)
		return nil
	}

	// 还原
	fsMu.Lock()
	saved, ok := savedFs[h]
	if ok {
		delete(savedFs, h)
	}
	fsMu.Unlock()
	if !ok {
		return nil // 本来就不在全屏：幂等
	}
	procSetWindowLong.Call(h, uintptr(gwlStyleFs), saved.style)
	r := saved.wndRect
	procSetWindowPosFs.Call(
		h, uintptr(hwndTopFs),
		uintptr(r.Left), uintptr(r.Top),
		uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
		uintptr(swpFramechangedFs|swpNoownerzorderFs|swpNoactivateFs|swpNoredrawFs),
	)
	return nil
}
