// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package app

// localDrives 非 Windows 无盘符概念，返回文件系统根 "/"。
func localDrives() []string { return []string{"/"} }
