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

// TestLocalCopyModeWindows 固化「Windows 的权限位不可信」这一约定：
// Go 在 Windows 上把 Mode().Perm() 合成为 0666（普通）/0444（只读），
// 照搬到远端会把文件变成人人可写，因此必须返回 ok=false（不套用）。
func TestLocalCopyModeWindows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := localCopyMode(fi)
	if runtime.GOOS == "windows" {
		if ok {
			t.Fatalf("Windows 源不应套用权限位，实际得到 %04o", m.Perm())
		}
		return
	}
	if !ok || m.Perm() != 0o644 {
		t.Fatalf("POSIX 源应给出 0644，实际 %04o ok=%v", m.Perm(), ok)
	}
}

// TestChmodLocal 校验本机权限恢复：POSIX 精确，Windows 只映射只读位。
func TestChmodLocal(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	// 不可写 → 落只读（Windows 上表现为清除 owner 写位）
	if err := chmodLocal(p, 0o444); err != nil {
		t.Fatalf("chmodLocal 0444 失败: %v", err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o200 != 0 {
		t.Fatalf("源不可写时目标应为只读，实际 %04o", fi.Mode().Perm())
	}
	// 可写 → 清除只读
	if err := chmodLocal(p, 0o644); err != nil {
		t.Fatalf("chmodLocal 0644 失败: %v", err)
	}
	fi, err = os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o200 == 0 {
		t.Fatalf("源可写时目标应可写，实际 %04o", fi.Mode().Perm())
	}
	if runtime.GOOS != "windows" {
		if err := chmodLocal(p, 0o600); err != nil {
			t.Fatal(err)
		}
		if fi, err = os.Stat(p); err != nil {
			t.Fatal(err)
		} else if fi.Mode().Perm() != 0o600 {
			t.Fatalf("POSIX 下应精确恢复 0600，实际 %04o", fi.Mode().Perm())
		}
	}
}

// TestApplyLocalPermZeroMode 权限未知（Mode=0）时必须完全不动目标。
func TestApplyLocalPermZeroMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	applyLocalPerm(p, 0, "测试")
	after, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() {
		t.Fatalf("Mode=0 不应改动目标权限: %v → %v", before.Mode(), after.Mode())
	}
}

// TestApplyDirPermsDeepestFirst 目录权限必须按「深→浅」倒序恢复：
// 源目录可能是 0500/0555，先收紧会让随后写文件失败（perm.go 约束 1）。
// Mode=0 的条目（未知权限）必须被跳过。
func TestApplyDirPermsDeepestFirst(t *testing.T) {
	items := []permItem{
		{Path: "/dst/top", Mode: 0o500},
		{Path: "/dst/top/a/b/c", Mode: 0o500},
		{Path: "/dst/top/a", Mode: 0o500},
		{Path: "/dst/unknown", Mode: 0}, // 未知权限：跳过
		{Path: "/dst/top/a/b", Mode: 0o500},
	}
	var order []string
	applyDirPerms(items, func(p string, m os.FileMode) { order = append(order, p) }, "测试")
	want := []string{
		"/dst/top/a/b/c",
		"/dst/top/a/b",
		"/dst/top/a",
		"/dst/top",
	}
	if len(order) != len(want) {
		t.Fatalf("应用次数不符（Mode=0 应被跳过）: %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("恢复顺序应为深度倒序，第 %d 项得到 %s，期望 %s（完整顺序 %v）", i, order[i], want[i], order)
		}
	}
	// 不修改入参顺序（调用方可能复用切片）
	if items[0].Path != "/dst/top" {
		t.Fatalf("applyDirPerms 不应改动入参顺序: %v", items)
	}
}

// TestPathDepth 层级计数要同时认 "/" 与 "\"（远端用前者、本机 Windows 用后者）。
func TestPathDepth(t *testing.T) {
	if pathDepth("/a/b/c") <= pathDepth("/a/b") {
		t.Fatal("路径越深层级应越大")
	}
	if pathDepth(`C:\a\b`) != pathDepth("/a/b") {
		t.Fatalf("两种分隔符应等价: %d vs %d", pathDepth(`C:\a\b`), pathDepth("/a/b"))
	}
}
