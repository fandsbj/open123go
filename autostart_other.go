//go:build !windows && !linux && !darwin

package main

// 其他平台暂不支持系统级开机自启，提供空实现以避免编译错误。
// 仍保留托盘菜单项（点击后静默失败，由调用方记录日志）。

func autoStartEnabled() bool { return false }

func setAutoStart(enable bool) error { return nil }
