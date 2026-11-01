// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows && !386

package main

import (
	"syscall"

	"github.com/crgimenes/glaze"
)

// fixConsoleEncoding 把控制台输出代码页切到 UTF-8（65001）。
//
// 背景：`go build`（不带 -H windowsgui）产出的 exe 双击/命令行运行时会附带控制台窗口，
// 而 Windows 控制台默认代码页是 GBK（936），Go 的 log/fmt 中文日志按 UTF-8 字节直写
// 会显示成乱码（如「杩愮淮鍔╁姪鎵嬫」）。SetConsoleOutputCP(65001) 让控制台按 UTF-8
// 解释输出，中文日志即恢复正常。生产发布用 -H windowsgui 隐藏控制台，不受影响；
// 该修复让开发者直接构建的版本日志也可读。
// 另：Go 1.21+ 会自动读 conout 的 VT 序列，这里仅处理代码页，不重复启用 VT。
func fixConsoleEncoding() {
	const cpUTF8 = 65001
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("SetConsoleOutputCP")
	_, _, _ = proc.Call(cpUTF8)
}

// bringToFront 将已存在的主窗口还原并置前（Windows：ShowWindow + SetForegroundWindow，纯 syscall 零 CGO）。
func bringToFront(w glaze.WebView) {
	hwnd := uintptr(w.Window())
	if hwnd == 0 {
		return
	}
	const swRestore = 9
	_, _, _ = procShowWindow.Call(hwnd, swRestore)
	_, _, _ = procSetForegroundWindow.Call(hwnd)
}

// installCloseToHide 拦截主窗口的 WM_CLOSE：点击关闭按钮时隐藏窗口而非销毁，
// 从而保留全部 SSH/SFTP 会话与终端内容（关闭即“最小化到托盘”）。
// 仅对首个创建的窗口生效；后续关闭都只是隐藏，Run() 不会返回，直到托盘“退出”调用 Terminate()。
func installCloseToHide(w glaze.WebView) {
	hwnd := uintptr(w.Window())
	if hwnd == 0 {
		return
	}
	// 保存 glaze 原始 WndProc，作为子类链的前驱。
	orig, _, _ := procGetWindowLongPtr.Call(hwnd, gwlpWndProc)
	if orig == 0 {
		return
	}
	subclassOrig := orig
	newProc := syscall.NewCallback(func(h, msg uintptr, wp, lp uintptr) uintptr {
		if msg == wmClose {
			// 隐藏而非销毁：返回 0 表示已处理，阻止 glaze 的销毁流程（WM_DESTROY 不会触发）。
			_, _, _ = procShowWindow.Call(h, swHide)
			return 0
		}
		// 其它消息原样转发给 glaze 的 WndProc（保持 WebView2 尺寸/调度等正常）。
		r, _, _ := procCallWindowProc.Call(subclassOrig, h, msg, wp, lp)
		return r
	})
	procSetWindowLongPtr.Call(hwnd, gwlpWndProc, newProc)
}

var (
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procSetWindowLongPtr    = user32.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtr    = user32.NewProc("GetWindowLongPtrW")
	procCallWindowProc      = user32.NewProc("CallWindowProcW")
	modGdi32                = syscall.NewLazyDLL("gdi32.dll")
	procCreateSolidBrush    = modGdi32.NewProc("CreateSolidBrush")
)

const (
	// GWLP_WNDPROC = -4，但 untyped int 常量 -4 无法安全转 uintptr（溢出）。
	// 改用 uintptr 全 1 减 3，在 32/64 位 Windows 下皆为正确补码值。
	gwlpWndProc = ^uintptr(0) - 3
	// GCLP_HBRBACKGROUND = -10：设置窗口类的背景刷。
	gclpHbrBackground = ^uintptr(0) - 9
	swHide            = 0
	wmClose           = 0x0010
)

// applyNoFlashWindowBG 消除 Windows 启动「闪黑窗口」：
// glaze 的窗口类 glaze_webview 注册时 hbrBackground=NULL（见 glaze webview_windows.go
// 的 wndClassExW），窗口在 WebView2 首帧绘制前会以默认黑底短暂显示 → 启动闪黑。
// 这里在窗口首次显示（SetSize 调 ShowWindow）之前把类背景刷设为 App 深蓝（#0f1622），
// 空窗期透出深蓝而非纯黑（与页面底色一致，肉眼不可见差异）。glaze 进程内所有窗口
// 共用同一窗口类，故一次设置全局生效（后续打开的远程协助独立窗口也受益）。
func applyNoFlashWindowBG(w glaze.WebView) {
	hwnd := uintptr(w.Window())
	if hwnd == 0 {
		return
	}
	// #0f1622 → COLORREF = 0x22160F（格式 0xBBGGRR）
	brush, _, _ := procCreateSolidBrush.Call(0x22160f)
	if brush == 0 {
		return
	}
	// 替换窗口类背景刷；原值为 NULL，无需释放旧刷。
	procSetWindowLongPtr.Call(hwnd, gclpHbrBackground, brush)
}
