// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build 386

// 386 平台（windows/386、linux/386 等）glaze 的 WebView2 绑定无 32 位支持，无法编译嵌入
// 窗口，统一走 useBrowserUI() 系统浏览器兜底 UI。本文件提供所有 glaze 相关函数的空实现，
// 确保链接通过——这些函数在实际运行时永远不会被调用（386 下 useBrowserUI 恒为 true）。
package main

import (
	"fmt"
	"net/http"

	"open123go/internal/app"
)

// createMainWindow 386 空实现：浏览器兜底模式下不创建嵌入窗口，永不调用。
func createMainWindow(a *app.App) (any, func(), error) {
	return nil, func() {}, fmt.Errorf("386 客户端使用系统浏览器兜底 UI，不应调用 createMainWindow")
}

// auxWindowEmbedded 386 空实现。
func auxWindowEmbedded(a *app.App, spec app.WindowSpec, target string, srv *http.Server, id uint64) error {
	return nil
}

// dispatchAuxWindowGTK 386 空实现。
func dispatchAuxWindowGTK(id uint64, spec app.WindowSpec, target string, srv *http.Server) bool {
	return false
}

// closeAuxWindow 386 空实现。
func closeAuxWindow(id uint64) error { return nil }

// toggleAuxFullscreen 386 空实现。
func toggleAuxFullscreen(id uint64, on bool) error { return nil }

// setAuxWindowTitle 386 空实现。
func setAuxWindowTitle(id uint64, title string) error { return nil }

// runMainWindowEmbedded 386 空实现：浏览器兜底模式下主窗口由 runWindowBrowser 处理。
func runMainWindowEmbedded(a *app.App) {}

// openMainWindowEmbedded 386 空实现。
func openMainWindowEmbedded(a *app.App) {}

// terminateWindow 386 空实现。
func terminateWindow(w any) {}

// bringToFrontWindow 386 空实现。
func bringToFrontWindow(w any) {}
