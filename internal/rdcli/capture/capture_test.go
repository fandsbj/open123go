// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package capture

import (
	"image/color"
	"testing"
)

func TestHeadlessCapture(t *testing.T) {
	c := NewHeadlessCapturer(64, 48)
	defer c.Close()

	f1, err := c.Capture()
	if err != nil {
		t.Fatal(err)
	}
	if f1.Width != 64 || f1.Height != 48 {
		t.Fatalf("尺寸错误: %dx%d", f1.Width, f1.Height)
	}
	if f1.Stride != 64*4 {
		t.Fatalf("Stride 错误: %d", f1.Stride)
	}
	if len(f1.RGBA) != 64*48*4 {
		t.Fatalf("像素字节数错误: %d", len(f1.RGBA))
	}
	// 校验连续两帧随时间变化（tick 递增）
	f2, err := c.Capture()
	if err != nil {
		t.Fatal(err)
	}
	if f1.RGBA[0] == f2.RGBA[0] && f1.RGBA[1] == f2.RGBA[1] {
		t.Fatal("连续两帧应随时间变化")
	}
}

func TestFillSolid(t *testing.T) {
	c := NewHeadlessCapturer(8, 8)
	f, _ := c.Capture()
	FillSolid(f, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	for i := 0; i < len(f.RGBA); i += 4 {
		if f.RGBA[i] != 10 || f.RGBA[i+1] != 20 || f.RGBA[i+2] != 30 || f.RGBA[i+3] != 255 {
			t.Fatalf("FillSolid 不一致，offset=%d", i)
		}
	}
}

// TestPlatformCapturerCompile 仅验证非测试平台回退逻辑存在（Windows/Linux 平台实现
// 需在真实桌面环境人工验证，CI 通过 GOOS 交叉编译保证可编译）。
func TestPlatformCapturerCompile(t *testing.T) {
	// 此处不直接调用 newPlatformCapturer（在无桌面环境会失败），
	// 仅确保接口契约存在：实现必须提供 Capture/Close。
	var _ Capturer = NewHeadlessCapturer(1, 1)
}
