//go:build (!windows) && !386

package main

import (
	"github.com/crgimenes/glaze"
)

// applyNoFlashWindowBG 非 Windows 平台无需处理 WebView2 宿主黑闪
// （由各平台原生 WebView 自行处理窗口背景）。
func applyNoFlashWindowBG(_ glaze.WebView) {}
