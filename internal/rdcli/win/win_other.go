//go:build !windows

// Package win 的非 Windows 占位实现。capture / inject 的 Windows 专用文件不会在本
// 平台编译，故这里只提供不会被选用的零值，保证包在任意平台都能编译通过。
package win

// VirtualScreen 非 Windows 平台无意义，返回零值。
func VirtualScreen() (int, int, int, int) { return 0, 0, 0, 0 }

// MonitorCount 非 Windows 平台返回 1（单一逻辑屏）。
func MonitorCount() int { return 1 }
