// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package capture 屏幕采集层（参考 RustDesk scrap 设计）。
//
// 统一 Capturer 接口，平台后端各自用纯 Go 零 CGO 封装原生 API：
//   - Windows：GDI BitBlt（syscall 调 gdi32/user32）；性能升级可用 DXGI（下期）。
//   - Linux：X11（github.com/jezek/xgb，已依赖）；无头/纯控制台可用 DRM（下期）。
//   - 无桌面/测试环境：headless 返回固定尺寸渐变图，便于协议与端到端联调。
//
// Capture 返回 RGBA 像素（每像素 4 字节，行连续、Stride=Width*4）。
package capture

import (
	"fmt"
	"image/color"
	"sync"
)

// Frame 一帧屏幕图像。
type Frame struct {
	Width  int
	Height int
	Stride int // 每行长字节数，通常 = Width*4
	RGBA   []byte
}

// Capturer 屏幕采集器。
type Capturer interface {
	// Capture 返回当前屏幕（或窗口）的一帧 RGBA 图像。
	Capture() (*Frame, error)
	// Close 释放资源。
	Close() error
}

// NewCapturer 返回当前平台的默认采集器。
// Windows → GDI；Linux → X11；其余/无桌面 → 返回错误（调用方改用 NewHeadlessCapturer）。
func NewCapturer() (Capturer, error) {
	return newPlatformCapturer()
}

// ---- headless 实现（测试 / 无桌面回退） ----

// HeadlessCapturer 生成固定尺寸渐变色块，用于协议联调与无桌面环境。
type HeadlessCapturer struct {
	mu     sync.Mutex
	w, h   int
	tick   int
	closed bool
}

// NewHeadlessCapturer 创建指定尺寸的 headless 采集器。
func NewHeadlessCapturer(w, h int) *HeadlessCapturer {
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 720
	}
	return &HeadlessCapturer{w: w, h: h}
}

// Capture 返回一帧随时间缓慢变化的渐变图（便于肉眼/校验区分连续帧）。
func (c *HeadlessCapturer) Capture() (*Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf("采集器已关闭")
	}
	c.tick++
	stride := c.w * 4
	buf := make([]byte, stride*c.h)
	for y := 0; y < c.h; y++ {
		for x := 0; x < c.w; x++ {
			off := y*stride + x*4
			buf[off+0] = byte((x + c.tick) & 0xFF)
			buf[off+1] = byte((y + c.tick) & 0xFF)
			buf[off+2] = byte((x + y + c.tick) & 0xFF)
			buf[off+3] = 0xFF
		}
	}
	return &Frame{Width: c.w, Height: c.h, Stride: stride, RGBA: buf}, nil
}

// Close 释放资源。
// Size 返回采集输出尺寸。
//
// 用途：键鼠注入需要知道操作员看到的画面有多大，才能把坐标换算到真实桌面
// 像素（DPI 虚拟化或采集降采样时两者不等，不换算鼠标就会偏）。
func (c *HeadlessCapturer) Size() (int, int) { return c.w, c.h }

func (c *HeadlessCapturer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

// FillSolid 工具：把一帧填成纯色（测试用）。
func FillSolid(f *Frame, col color.RGBA) {
	for i := 0; i+4 <= len(f.RGBA); i += 4 {
		f.RGBA[i+0] = col.R
		f.RGBA[i+1] = col.G
		f.RGBA[i+2] = col.B
		f.RGBA[i+3] = col.A
	}
}
