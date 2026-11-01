// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build darwin

package inject

import "testing"

// TestMacKeycodeCoversFrontendTable 用前端**真实**的 SCAN 表做覆盖守卫（macOS 版）。
//
// 与 Linux 的 TestXKeycodeCoversFrontendTable 同理：前端每加一个键位（新 e.code），
// macOS 后端如果忘了补 macKeycode，表现是“按这个键远程毫无反应”。这里直接读
// web/remote.html 的 SCAN 表，逐个验证都有合法的 kVK 映射，把漂移挡在提交前。
func TestMacKeycodeCoversFrontendTable(t *testing.T) {
	scans, err := frontendScans()
	if err != nil {
		t.Skipf("跳过：读不到前端页面（%v）", err)
	}
	if len(scans) < 60 {
		t.Fatalf("从前端解析到的键位只有 %d 个，SCAN 表可能被改动或解析失效", len(scans))
	}
	for code, sc := range scans {
		kc, ok := macKeycode[sc]
		if !ok {
			t.Errorf("前端会上报 %s(0x%02x)，但 macOS 映射表里没有它（远程按这个键会毫无反应）", code, sc)
			continue
		}
		if kc == 0 {
			t.Errorf("%s(0x%02x) 映射到了非法 kVK 0", code, sc)
		}
	}
}

// TestMacKeycodeF11F12 锁死 F11/F12 的正确映射（曾误写成 F17/F18）。
func TestMacKeycodeF11F12(t *testing.T) {
	if macKeycode[0x57] != 0x67 { // kVK_F11
		t.Fatalf("F11(0x57) 应映射到 kVK_F11(0x67)，实际 0x%02x", macKeycode[0x57])
	}
	if macKeycode[0x58] != 0x6F { // kVK_F12
		t.Fatalf("F12(0x58) 应映射到 kVK_F12(0x6F)，实际 0x%02x", macKeycode[0x58])
	}
}
