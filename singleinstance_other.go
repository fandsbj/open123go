// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !linux && !darwin && !windows

package main

// acquireInstanceLock 其它平台（理论上不可达）的占位实现：不施加单实例限制。
func acquireInstanceLock() (func(), bool) {
	return func() {}, false
}
