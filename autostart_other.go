// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows && !linux && !darwin

package main

// 其他平台暂不支持系统级开机自启，提供空实现以避免编译错误。
// 仍保留托盘菜单项（点击后静默失败，由调用方记录日志）。

func autoStartEnabled() bool { return false }

func setAutoStart(enable bool) error { return nil }
