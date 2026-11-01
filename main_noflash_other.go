// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build (!windows) && !386

package main

import (
	"github.com/crgimenes/glaze"
)

// applyNoFlashWindowBG 非 Windows 平台无需处理 WebView2 宿主黑闪
// （由各平台原生 WebView 自行处理窗口背景）。
func applyNoFlashWindowBG(_ glaze.WebView) {}
