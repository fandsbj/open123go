// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package main

import (
	"log"
	"os"
	"path/filepath"

	"open123go/internal/config"
	"golang.org/x/sys/windows"
)

// acquireInstanceLock 用文件锁实现本机单实例：在配置目录下创建一个锁文件并对它加
// 排他、非阻塞的 LockFileEx。锁随进程退出自动释放（OS 在进程结束时释放其持有的锁）。
//
// 返回 (release, alreadyRunning)：
//   - alreadyRunning=false 表示本进程成功取得锁，release 释放之；
//   - alreadyRunning=true  表示锁已被其它实例持有，调用方应退出（可先 poke 老实例）。
func acquireInstanceLock() (func(), bool) {
	dir := config.Dir()
	_ = os.MkdirAll(dir, 0o700)
	lockPath := filepath.Join(dir, ".instance.lock")

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Printf("[single] 无法创建实例锁文件 %s: %v，跳过单实例检查", lockPath, err)
		return func() {}, false
	}
	ol := new(windows.Overlapped)
	// LOCKFILE_FAIL_IMMEDIATELY 使锁不可用时立即失败而不是阻塞。
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, ol,
	)
	if err != nil {
		_ = f.Close()
		return func() {}, true
	}
	release := func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
		_ = f.Close()
	}
	return release, false
}
