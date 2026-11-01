//go:build darwin

package main

import (
	"github.com/crgimenes/glaze"
)

// bringToFront 非 Windows 平台窗口本就可见，无需额外处理。
// 真正的置前逻辑见 main_windows.go（依赖 user32.dll，零 CGO 纯 syscall）。
func bringToFront(_ glaze.WebView) {}

// installCloseToHide macOS 端暂为无操作：当前 glaze 在 macOS 上关闭最后一个窗口即终止应用，
// 若在此处拦截 delete 需注入 NSWindow delegate（Objective-C runtime），风险较高且本工程主要目标平台为
// Windows/Linux。保留空实现以维持跨平台编译；macOS 的 close→hide 待后续以 NSWindow delegate 实现。
func installCloseToHide(_ glaze.WebView) {}
