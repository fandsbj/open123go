// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// 自适应输出分辨率用到的纯几何 / 重采样工具（与平台无关，便于单测）。

// ContainSize 把 (fw,fh) 等比缩放到能放进 (maxW,maxH) 的最大尺寸，保持纵横比。
// 用于“自适应”：操作员画布比受助机屏幕小的时候，受助机只传接近画布大小的画面，
// 既不浪费带宽也不拉伸变形。maxW/maxH 任一 ≤0 视为不限制（返回原尺寸）。
func ContainSize(fw, fh, maxW, maxH int) (dw, dh int) {
	if fw <= 0 || fh <= 0 {
		return fw, fh
	}
	if maxW <= 0 || maxH <= 0 {
		return fw, fh
	}
	// 已经放得下：原样返回（不放大，避免无意义插值糊化）。
	if fw <= maxW && fh <= maxH {
		return fw, fh
	}
	// 用浮点算比例再取整，避免整数除法把“恰好放得下”误判成需要缩小。
	rs := float64(maxW) / float64(fw)
	cs := float64(maxH) / float64(fh)
	s := rs
	if cs < s {
		s = cs
	}
	dw = int(float64(fw) * s)
	dh = int(float64(fh) * s)
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	return dw, dh
}

// ResampleRGBA 把连续 RGBA（行连续、stride=sw*4）从 (sw,sh) 重采样到 (dw,dh)。
// 缩小用双线性（文字更平滑），放大用最近邻（保持像素锐利，避免模糊）。
// 返回长度为 dw*dh*4 的新缓冲，调用方负责复用 / 释放。
func ResampleRGBA(src []byte, sw, sh, stride, dw, dh int) []byte {
	if dw <= 0 || dh <= 0 || sw <= 0 || sh <= 0 {
		return nil
	}
	if dw == sw && dh == sh {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	out := make([]byte, dw*dh*4)
	upscale := dw >= sw && dh >= sh
	for y := 0; y < dh; y++ {
		var sy float64
		if upscale {
			sy = float64(y) * float64(sh) / float64(dh)
		} else {
			sy = (float64(y) + 0.5) * float64(sh) / float64(dh) - 0.5
		}
		y0 := int(sy)
		if y0 < 0 {
			y0 = 0
		}
		if y0 > sh-1 {
			y0 = sh - 1
		}
		y1 := y0 + 1
		if y1 > sh-1 {
			y1 = sh - 1
		}
		wy1 := sy - float64(y0)
		if wy1 < 0 {
			wy1 = 0
		}
		wy0 := 1 - wy1
		for x := 0; x < dw; x++ {
			var sx float64
			if upscale {
				sx = float64(x) * float64(sw) / float64(dw)
			} else {
				sx = (float64(x) + 0.5) * float64(sw) / float64(dw) - 0.5
			}
			x0 := int(sx)
			if x0 < 0 {
				x0 = 0
			}
			if x0 > sw-1 {
				x0 = sw - 1
			}
			x1 := x0 + 1
			if x1 > sw-1 {
				x1 = sw - 1
			}
			wx1 := sx - float64(x0)
			if wx1 < 0 {
				wx1 = 0
			}
			wx0 := 1 - wx1
			si0 := y0*stride + x0*4
			si1 := y0*stride + x1*4
			si2 := y1*stride + x0*4
			si3 := y1*stride + x1*4
			oi := (y*dw + x) * 4
			for c := 0; c < 4; c++ {
				v := float64(src[si0+c])*wx0*wy0 +
					float64(src[si1+c])*wx1*wy0 +
					float64(src[si2+c])*wx0*wy1 +
					float64(src[si3+c])*wx1*wy1
				out[oi+c] = uint8(v + 0.5)
			}
		}
	}
	return out
}
