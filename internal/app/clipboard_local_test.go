// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLocalToLocalCopy 验证程序内剪贴板 本地→本地 复制：
// 文件内容一致、目录递归完整、目标已存在时拒绝自拷贝（防无限递归/自截断）。
func TestLocalToLocalCopy(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	// 单文件：内容一致
	srcFile := filepath.Join(srcDir, "a.txt")
	if err := os.WriteFile(srcFile, []byte("hello clipboard"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := localToLocalCopy(srcFile, dstDir); err != nil {
		t.Fatalf("复制文件失败: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dstDir, "a.txt"))
	if err != nil || string(data) != "hello clipboard" {
		t.Fatalf("文件内容不一致: %q, err=%v", data, err)
	}

	// 目录递归：嵌套文件与空目录都要落位
	srcTree := filepath.Join(srcDir, "tree")
	if err := os.MkdirAll(filepath.Join(srcTree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcTree, "f1.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcTree, "sub", "f2.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(srcTree, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := localToLocalCopy(srcTree, dstDir); err != nil {
		t.Fatalf("复制目录失败: %v", err)
	}
	for _, p := range []string{"tree/f1.txt", "tree/sub/f2.txt", "tree/empty"} {
		if _, err := os.Stat(filepath.Join(dstDir, filepath.FromSlash(p))); err != nil {
			t.Fatalf("目录拷贝缺少 %s: %v", p, err)
		}
	}

	// 自拷贝守卫：把目录复制进其自身内部必须报错（否则无限递归）
	if err := localToLocalCopy(srcTree, srcTree); err == nil {
		t.Fatal("把目录复制到其自身内部应报错，却成功了")
	}
	// 自拷贝守卫：文件复制到其所在目录（目标=源，os.Create 会截断源文件）必须报错
	if err := localToLocalCopy(srcFile, srcDir); err == nil {
		t.Fatal("把文件复制到其所在目录应报错，却成功了")
	} else if data, e := os.ReadFile(srcFile); e != nil || string(data) != "hello clipboard" {
		t.Fatalf("自拷贝拒绝后源文件内容被破坏: %q, err=%v", data, e)
	}

	// POSIX 平台附带验证普通权限位保留（Windows 权限位是合成值，不验证）
	if runtime.GOOS != "windows" {
		fi, e := os.Stat(filepath.Join(dstDir, "tree", "sub"))
		if e != nil {
			t.Fatal(e)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("目录权限未保留: %v", fi.Mode().Perm())
		}
	}
}
