// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !linux

package gktray

import "fmt"

// Start 非 Linux 平台不支持 GtkStatusIcon 托盘（托盘由其它机制提供），直接返回错误，
// 由调用方忽略并走各自的原生托盘路径。
func Start(icon []byte, showMain, openHostSettings, openOperator, quit func(), getAutoStart func() bool, setAutoStart func(bool) error, gtkLoopRunning bool) error {
	return fmt.Errorf("非 Linux 平台不支持 GtkStatusIcon 托盘")
}
