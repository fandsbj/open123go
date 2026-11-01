// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"testing"

	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/codec"
)

func TestContainSize(t *testing.T) {
	cases := []struct {
		fw, fh, maxW, maxH, dw, dh int
	}{
		{1920, 1080, 1366, 768, 1365, 768}, // 高度比更窄 → 高度受限，宽取整到 1365
		{1920, 1080, 800, 800, 800, 450},   // 受限于宽（更扁）
		{100, 100, 200, 200, 100, 100},     // 已放得下：原样
		{1920, 1080, 0, 0, 1920, 1080},     // 不限制
		{0, 0, 100, 100, 0, 0},             // 非法源
	}
	for _, c := range cases {
		dw, dh := ContainSize(c.fw, c.fh, c.maxW, c.maxH)
		if dw != c.dw || dh != c.dh {
			t.Errorf("ContainSize(%d,%d,%d,%d)=(%d,%d) want (%d,%d)", c.fw, c.fh, c.maxW, c.maxH, dw, dh, c.dw, c.dh)
		}
	}
}

func TestResampleRGBA_identity(t *testing.T) {
	src := make([]byte, 4*4*4) // 4x4
	for i := range src {
		src[i] = byte(i % 256)
	}
	out := ResampleRGBA(src, 4, 4, 16, 4, 4)
	if len(out) != len(src) {
		t.Fatalf("identity resample changed length: %d != %d", len(out), len(src))
	}
	for i := range src {
		if out[i] != src[i] {
			t.Fatalf("identity resample altered pixel at %d", i)
		}
	}
}

func TestResampleRGBA_upscaleNearest(t *testing.T) {
	// 2x2 源：四角各一纯色，放大到 4x4（最近邻，角应等于源角）。
	src := []byte{
		255, 0, 0, 255, 0, 255, 0, 255,
		0, 0, 255, 255, 255, 255, 0, 255,
	}
	out := ResampleRGBA(src, 2, 2, 8, 4, 4)
	if len(out) != 4*4*4 {
		t.Fatalf("bad length %d", len(out))
	}
	// 左上角 (0,0) 应来自源 (0,0)=红
	eq := func(x, y int, r, g, b, a byte) {
		i := (y*4 + x) * 4
		if out[i] != r || out[i+1] != g || out[i+2] != b || out[i+3] != a {
			t.Errorf("pixel(%d,%d)=%v want %v", x, y, out[i:i+4], []byte{r, g, b, a})
		}
	}
	eq(0, 0, 255, 0, 0, 255)
	eq(3, 0, 0, 255, 0, 255)
	eq(0, 3, 0, 0, 255, 255)
	eq(3, 3, 255, 255, 0, 255)
}

func TestResampleRGBA_downscaleBilinear(t *testing.T) {
	// 4x4 全红 → 2x2 应仍接近全红（双线性不偏离纯色）。
	src := make([]byte, 4*4*4)
	for i := 0; i+3 < len(src); i += 4 {
		src[i], src[i+1], src[i+2], src[i+3] = 200, 10, 10, 255
	}
	out := ResampleRGBA(src, 4, 4, 16, 2, 2)
	for i := 0; i+3 < len(out); i += 4 {
		if out[i] != 200 || out[i+1] != 10 || out[i+2] != 10 || out[i+3] != 255 {
			t.Errorf("downscale pure color drifted: %v", out[i:i+4])
		}
	}
}

func TestHostAdaptiveSizing(t *testing.T) {
	h := &HostSession{autoFit: true, differ: codec.NewDiffer(64, 64)}
	// 原生 1920x1080，尚无操作员画布尺寸 → 目标应为原生。
	dw, dh := h.targetSize(1920, 1080)
	if dw != 1920 || dh != 1080 {
		t.Fatalf("no viewer size → native, got %dx%d", dw, dh)
	}
	// 操作员画布 1366x768 → 目标应缩放到 ≤ 画布（保持比例）。
	h.ApplyViewerSize(1366, 768)
	dw, dh = h.targetSize(1920, 1080)
	if dw > 1366 || dh > 768 {
		t.Fatalf("adaptive should shrink to fit viewer, got %dx%d", dw, dh)
	}
	if dw != 1365 { // 1920/1080 vs 1366/768：高度比更窄 → 高度受限，宽取整到 1365
		t.Fatalf("expected width 1365, got %d", dw)
	}
	// 切到手动固定 800x600 → 目标应等于固定值（即便小于画布）。
	h.SetOutputSize(800, 600)
	dw, dh = h.targetSize(1920, 1080)
	if dw != 800 || dh != 600 {
		t.Fatalf("manual fixed → %dx%d want 800x600", dw, dh)
	}
	// 手动固定 0x0（原生）→ 目标应为原生。
	h.SetOutputSize(0, 0)
	dw, dh = h.targetSize(1920, 1080)
	if dw != 1920 || dh != 1080 {
		t.Fatalf("manual native → %dx%d want native", dw, dh)
	}
	// 重新开自适应。
	h.SetAutoFit(true)
	h.ApplyViewerSize(1366, 768)
	dw, dh = h.targetSize(1920, 1080)
	if dw != 1365 || dh != 768 {
		t.Fatalf("re-enable auto → %dx%d want 1365x768", dw, dh)
	}
}

func TestHostAdaptiveSizingLegibility(t *testing.T) {
	// 清晰优先级下，即便操作员画布远小于受控端，输出也恒为受控端原生：
	// “分辨率绝不降”的承诺不能被“跟随操作员窗口”破坏。
	h := &HostSession{autoFit: true, differ: codec.NewDiffer(64, 64), rate: NewController()}
	h.rate.SetLegibility(true)
	h.ApplyViewerSize(800, 600)
	dw, dh := h.targetSize(1920, 1080)
	if dw != 1920 || dh != 1080 {
		t.Fatalf("legibility should lock native resolution, got %dx%d", dw, dh)
	}
	// 关闭清晰优先后恢复“软上限”收缩（受控端高于操作员画布才向下缩）。
	h.rate.SetLegibility(false)
	dw, dh = h.targetSize(1920, 1080)
	if dw > 800 || dh > 600 {
		t.Fatalf("non-legibility soft cap should shrink to viewer, got %dx%d", dw, dh)
	}
	if dw != 800 {
		t.Fatalf("expected width 800 (height-bound), got %d", dw)
	}
}

func TestHostAdaptiveSizingDPRCeiling(t *testing.T) {
	// 模拟高分屏操作员：CSS 1366×768、devicePixelRatio=2 → 上报物理 2732×1536。
	// 受控端 1920×1080 低于此物理画布 → 应发原生（不再被 CSS 像素砍糊）。
	h := &HostSession{autoFit: true, differ: codec.NewDiffer(64, 64)}
	h.ApplyViewerSize(2732, 1536)
	dw, dh := h.targetSize(1920, 1080)
	if dw != 1920 || dh != 1080 {
		t.Fatalf("HiDPI viewer should get native (not CSS-capped), got %dx%d", dw, dh)
	}
}

func TestHostFitFrame(t *testing.T) {
	h := &HostSession{autoFit: true, differ: codec.NewDiffer(64, 64), curOutW: 0, curOutH: 0}
	src := make([]byte, 1920*1080*4)
	f := &capture.Frame{Width: 1920, Height: 1080, Stride: 1920 * 4, RGBA: src}
	h.ApplyViewerSize(960, 540)
	g := h.fitFrame(f)
	if g.Width != 960 || g.Height != 540 {
		t.Fatalf("fitFrame should resample to 960x540, got %dx%d", g.Width, g.Height)
	}
	if len(g.RGBA) != 960*540*4 {
		t.Fatalf("resampled buffer length wrong: %d", len(g.RGBA))
	}
	// 目标不变 → 再次调用不应重建（仍返回缩放后的尺寸）。
	g2 := h.fitFrame(f)
	if g2.Width != 960 || g2.Height != 540 {
		t.Fatalf("fitFrame second call should keep size, got %dx%d", g2.Width, g2.Height)
	}
}

func TestHostFitFrameNotifiesOutputSize(t *testing.T) {
	h := &HostSession{autoFit: true, differ: codec.NewDiffer(64, 64), curOutW: 0, curOutH: 0}
	var gotW, gotH int
	called := 0
	h.OnOutputSize = func(w, hh int) { called++; gotW, gotH = w, hh }
	src := make([]byte, 1920*1080*4)
	f := &capture.Frame{Width: 1920, Height: 1080, Stride: 1920 * 4, RGBA: src}
	h.ApplyViewerSize(960, 540)
	h.fitFrame(f)
	if called != 1 {
		t.Fatalf("OnOutputSize should fire once on size change, got %d", called)
	}
	if gotW != 960 || gotH != 540 {
		t.Fatalf("OnOutputSize dims = %dx%d want 960x540", gotW, gotH)
	}
	// 再次 fitFrame（尺寸未变）不应再次回调。
	h.fitFrame(f)
	if called != 1 {
		t.Fatalf("OnOutputSize should not refire on unchanged size, got %d", called)
	}
}
