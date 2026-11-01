// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !linux

// Package sniwatch 的非 Linux 桩实现：Linux 之外无需 SNI watcher 兜底。
package sniwatch

// Start 在非 Linux 平台为空操作，始终返回 active=false。
func Start() (bool, error) { return false, nil }

// WatcherOnBus 在非 Linux 平台恒为 true（由平台原生托盘机制处理，不走 SNI 兜底判断）。
func WatcherOnBus() bool { return true }
