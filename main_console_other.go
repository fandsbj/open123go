//go:build !windows

package main

// fixConsoleEncoding 非 Windows 平台为空实现：Linux/macOS 终端默认 UTF-8，
// 中文日志无需代码页切换。真实实现见 main_windows.go。
func fixConsoleEncoding() {}
