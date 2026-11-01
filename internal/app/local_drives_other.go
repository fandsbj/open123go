//go:build !windows

package app

// localDrives 非 Windows 无盘符概念，返回文件系统根 "/"。
func localDrives() []string { return []string{"/"} }
