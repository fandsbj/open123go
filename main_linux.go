// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux && !386

package main

import (
	"log"

	"github.com/crgimenes/glaze"
	"github.com/ebitengine/purego"
)

// bringToFront 将已存在（可能被隐藏）的主窗口显示并置前（Linux/GTK）。
//
// 线程纪律：本函数可能从**托盘线程**被调（tray.Run 在主 goroutine 泵托盘消息，
// 而 glaze 窗口活在 UI goroutine 的 LockOSThread 上）。GTK/WebKit 强制单线程，
// 跨线程直调 gtk_window_present 是未定义行为——轻则置前无效，重则 GDK/Xlib
// 在错误线程上等锁，表现为窗口「未响应」甚至整机卡死。因此所有 GTK 调用必须
// 经 w.Dispatch 封送回 UI 线程（该 Dispatch 已被 HTTP 处理线程安全使用，
// 见 openAuxWindow 的 linux 分支）。
func bringToFront(w glaze.WebView) {
	gtkWin := uintptr(w.Window())
	if gtkWin == 0 {
		return
	}
	w.Dispatch(func() {
		lib := openGtk()
		if lib == 0 {
			return
		}
		// 优先 gtk_window_present（显示并置前），GTK3/GTK4 均提供；失败时回退 gtk_widget_show。
		// RegisterLibFunc 找不到符号会 panic，故用 registerSafe 包裹。
		var present func(window uintptr)
		if registerSafe(&present, lib, "gtk_window_present") {
			present(gtkWin)
			return
		}
		var show func(widget uintptr)
		if registerSafe(&show, lib, "gtk_widget_show") {
			show(gtkWin)
		}
	})
}

// registerSafe 安全地注册 C 函数；找不到符号返回 false（不 panic 外泄）。
func registerSafe(fptr any, handle uintptr, name string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	purego.RegisterLibFunc(fptr, handle, name)
	return true
}

// installCloseToHide 拦截主窗口的 delete-event：点击关闭按钮时隐藏窗口而非销毁，
// 从而保留全部 SSH/SFTP 会话与终端内容（关闭即“最小化到托盘”）。
// 若 GTK 库加载/符号注册失败，则静默回退为 glaze 默认行为（关闭即销毁），不做破坏性拦截。
func installCloseToHide(w glaze.WebView) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[ui] 注入 close→hide 失败，回退默认关闭行为: %v", r)
		}
	}()
	gtkWin := uintptr(w.Window())
	if gtkWin == 0 {
		return
	}
	gtkLib := openGtk()
	gobjLib := openGobject()
	if gtkLib == 0 || gobjLib == 0 {
		return
	}
	var gtkWidgetHide func(widget uintptr)
	if !registerSafe(&gtkWidgetHide, gtkLib, "gtk_widget_hide") {
		return
	}
	var gSignalConnectData func(instance uintptr, detailedSignal string, cHandler uintptr, data uintptr, notify uintptr, flags int) uintptr
	if !registerSafe(&gSignalConnectData, gobjLib, "g_signal_connect_data") {
		return
	}
	// delete-event 回调：返回 1(TRUE) 阻止默认销毁，并隐藏窗口。
	cb := purego.NewCallback(func(widget, _ uintptr, _ uintptr) int {
		gtkWidgetHide(widget)
		return 1
	})
	gSignalConnectData(gtkWin, "delete-event", cb, 0, 0, 0)
}

// openGtk 加载已存在于进程中的 GTK 库（GTK4 优先，回退 GTK3）。
func openGtk() uintptr {
	for _, name := range []string{"libgtk-4.so.1", "libgtk-3.so.0"} {
		if h, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_GLOBAL); err == nil && h != 0 {
			return h
		}
	}
	return 0
}

// openGobject 加载 GObject 库（g_signal_connect_data 定义于此）。
func openGobject() uintptr {
	if h, err := purego.Dlopen("libgobject-2.0.so.0", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err == nil && h != 0 {
		return h
	}
	return 0
}
