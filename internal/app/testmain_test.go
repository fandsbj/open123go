// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"os"
	"path/filepath"
	"testing"

	"open123go/internal/config"
)

// realHomeDirInTests 记录被 TestMain 覆盖前的真实用户主目录（供 TestHomeIsolation 判定）。
var realHomeDirInTests string

// TestMain 为整个包建立「测试绝不动真实用户目录」的护栏。
//
// 背景：Windows 上 os.UserHomeDir 读 USERPROFILE、POSIX 读 HOME。只设其中一个时，
// 另一个仍指向真实主目录，于是 config.Dir() / clientdb.Open("") 会落到真实的 ~/.123go。
// 曾因此把测试夹具（profiles=[db1] 指向 10.0.0.2）写进真实 config.json，并清掉
// local_path 与 theme —— 用户看到的现象是「本机栏再也不记得上次目录」。
//
// 这里把两个变量都指向临时目录，使任何测试都无法触及真实配置/数据库；
// TestHomeIsolation 会守住这条不变量。
func TestMain(m *testing.M) {
	if h, err := os.UserHomeDir(); err == nil {
		realHomeDirInTests = h
	}
	home, err := os.MkdirTemp("", "123go-app-test-home-")
	if err != nil {
		panic("创建测试用主目录失败: " + err.Error())
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home) // Windows：os.UserHomeDir 读取 USERPROFILE

	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// isolateHome 把本次测试的「用户主目录」指向专属临时目录。
// 需要独立配置/数据库的测试都应调用它（HOME 与 USERPROFILE 都要设）。
func isolateHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir) // Windows：os.UserHomeDir 读取 USERPROFILE
	return dir
}

// TestHomeIsolation 断言测试运行时的配置目录不是真实用户目录。
// 一旦有人删掉 TestMain 的隔离（或只隔离 HOME 而漏了 USERPROFILE），这条会立刻失败，
// 避免再次静默污染开发机的 ~/.123go。
func TestHomeIsolation(t *testing.T) {
	got := filepath.Clean(config.Dir())
	if realHomeDirInTests == "" {
		t.Skip("无法取得真实主目录，跳过")
	}
	want := filepath.Join(filepath.Clean(realHomeDirInTests), ".123go")
	if got == want {
		t.Fatalf("测试运行时的配置目录落在真实用户目录里（%s）：HOME/USERPROFILE 未被隔离", got)
	}
	// 顺带确认两个环境变量一致（漏设一个正是历史缺陷的成因）
	if os.Getenv("HOME") != os.Getenv("USERPROFILE") {
		t.Fatalf("HOME(%q) 与 USERPROFILE(%q) 指向不同目录：Windows 上以 USERPROFILE 为准，漏设会让测试写到真实主目录",
			os.Getenv("HOME"), os.Getenv("USERPROFILE"))
	}
}
