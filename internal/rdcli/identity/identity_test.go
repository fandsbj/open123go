// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package identity

import (
	"regexp"
	"testing"
)

// TestMachineCodeStable 验证单机内机器码稳定（多次调用一致）。
func TestMachineCodeStable(t *testing.T) {
	a, err := MachineCode()
	if err != nil {
		t.Fatalf("MachineCode 返回错误: %v", err)
	}
	b, err := MachineCode()
	if err != nil {
		t.Fatalf("MachineCode 二次调用返回错误: %v", err)
	}
	if a != b {
		t.Fatalf("机器码不稳定：第一次 %q，第二次 %q", a, b)
	}
}

// TestMachineCodeFormat 验证机器码格式为 16 位大写十六进制（不带前缀）。
func TestMachineCodeFormat(t *testing.T) {
	code, err := MachineCode()
	if err != nil {
		t.Fatalf("MachineCode 返回错误: %v", err)
	}
	re := regexp.MustCompile(`^[0-9A-F]{16}$`)
	if !re.MatchString(code) {
		t.Fatalf("机器码格式不符预期 16位大写hex，实际: %q", code)
	}
}

// TestNewSessionIDUnique 验证会话 ID 随机、不重复、格式正确。
func TestNewSessionIDUnique(t *testing.T) {
	re := regexp.MustCompile(`^[0-9A-F]{6}$`)
	// 24 bit 空间（约 1677 万）下采样数不能太大，否则生日碰撞（概率≈n²/2N）
	// 会把「格式正确、随机性正常」的实现对成重复失败；500 次碰撞概率 <1%。
	const n = 500
	seen := make(map[string]struct{}, n)
	for i := 0; i < n; i++ {
		id := NewSessionID()
		if !re.MatchString(id) {
			t.Fatalf("会话 ID 格式不符预期 6位大写hex，实际: %q", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("会话 ID 出现重复（%d 次采样内）: %q", n, id)
		}
		seen[id] = struct{}{}
	}
}

// TestNewSessionIDFormat 单独校验长度。
func TestNewSessionIDFormat(t *testing.T) {
	id := NewSessionID()
	if len(id) != 6 {
		t.Fatalf("会话 ID 长度不符：%q（len=%d）", id, len(id))
	}
}

// TestNormalizeCode 验证 NormalizeCode 去掉前缀/空白并转大写。
func TestNormalizeCode(t *testing.T) {
	cases := map[string]string{
		"abc123":          "ABC123",
		" MC-ABC123 ":     "ABC123",
		"rd-DEADBEEF1234": "DEADBEEF1234",
		"MC-0011223344556677": "0011223344556677",
	}
	for in, want := range cases {
		if got := NormalizeCode(in); got != want {
			t.Fatalf("NormalizeCode(%q) = %q，期望 %q", in, got, want)
		}
	}
}
