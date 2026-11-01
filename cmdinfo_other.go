//go:build !windows

package main

import "fmt"

// hasConsole 非 Windows 平台一律可写标准输出（从终端或桌面启动都能看到，
// 桌面启动时可查看启动器的输出）。
func hasConsole() bool { return true }

// showNotice 非 Windows 平台不需要弹窗兜底。
func showNotice(title, text string) {
	fmt.Println(title)
	fmt.Println(text)
}
