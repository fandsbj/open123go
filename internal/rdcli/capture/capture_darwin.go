// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build darwin

package capture

// macOS 屏幕采集：经 purego 调 CoreGraphics 采集主屏（CGDisplayCreateImage + 位图上下文转 RGBA）。
//
// 纯 Go 零 CGO：与 inject_darwin.go 同理，经 dyld 在运行时解析 CoreGraphics 符号并手工拼
// ABI（含浮点寄存器），从而让「纯 Go、在 Windows 上交叉编译」的栈也能产出可用的 macOS
// 远程协助二进制——即「从 Mac 被控端看到 Mac 屏幕」这一最后缺口被补齐。
//
// 关键前提（macOS 安全设计）：屏幕采集要求「系统设置 → 隐私与安全性 → 屏幕录制」把本程序
// 加入白名单，否则 CGDisplayCreateImage 返回的图像是**全黑/空**（函数本身不报错），远程端会
// 看到黑屏。因此 newPlatformCapturer 会预检权限，未授权则如实返回原因并自动打开设置页引导。
//
// 坐标：采集取主屏（CGMainDisplayID），与 inject_darwin.go 注入侧的主屏坐标系一致，鼠标
// 换算恒等，不会偏。多显示器仅采主屏（后续可叠加 CGGetOnlineDisplayList 合成）。

import (
	"fmt"
	"os/exec"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// cgCapturer 经 purego 调 CoreGraphics 采集主屏。
type cgCapturer struct {
	mu     sync.Mutex
	w, h   int
	stride int
	buf    []byte
	ctx    uintptr // CGBitmapContextRef（缓存复用，尺寸变化才重建）
	cs     uintptr // CGColorSpaceRef（创建一次，Close 释放）
	disp   uint32  // 主屏 display id
	closed bool
}

// CoreGraphics 符号（经 purego 在运行时解析；纯 Go 零 CGO）。
var (
	cgMainDisplayID             func() uint32
	cgDisplayCreateImage        func(display uint32) uintptr
	cgImageGetWidth             func(img uintptr) uint64
	cgImageGetHeight            func(img uintptr) uint64
	cgColorSpaceCreateDeviceRGB func() uintptr
	cgBitmapContextCreate       func(data unsafe.Pointer, w, h, bpc, bpr, cs uintptr, info uint32) uintptr
	// CGContextDrawImage(CGContextRef, CGRect, CGImageRef)：CGRect 是 {double x,y,w,h}，
	// 在 darwin amd64/arm64 下作为 4 个浮点寄存器传递，这里用 4 个 float64 冒充，与 C 的
	// 按值 CGRect 在 ABI 上等价（purego 在 darwin 支持浮点参数；inject 的 CGPoint 也用此招）。
	cgContextDrawImage func(ctx uintptr, x, y, w, h float64, img uintptr)
	cgContextRelease   func(ctx uintptr)
	cgImageRelease     func(img uintptr)
	cgColorSpaceRelease func(cs uintptr)
	// 屏幕录制权限（macOS 10.15+ 才有；老系统无符号则跳过，靠运行时 NULL 兜底）。
	cgPreflightScreenCapture func() bool
	cgRequestScreenCapture   func()
)

// 位图信息：premultipliedFirst + 小端 → 上下文内存布局为 B,G,R,A，绘制后交换 R/B 即得本项目约定的 R,G,B,A。
const (
	kCGImageAlphaPremultipliedFirst = 2
	kCGBitmapByteOrder32Little      = 0x2000
	cgBitmapInfoRGBA                = kCGImageAlphaPremultipliedFirst | kCGBitmapByteOrder32Little // 0x2002
)

// newPlatformCapturer 返回 macOS 原生采集器（主屏）。
func newPlatformCapturer() (Capturer, error) {
	h, e := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if e != nil {
		return nil, fmt.Errorf("加载 CoreGraphics 失败: %v", e)
	}
	// 核心符号缺失即视为框架异常，recover 兜住 panic 转成错误。
	func() {
		defer func() { recover() }()
		purego.RegisterLibFunc(&cgMainDisplayID, h, "CGMainDisplayID")
		purego.RegisterLibFunc(&cgDisplayCreateImage, h, "CGDisplayCreateImage")
		purego.RegisterLibFunc(&cgImageGetWidth, h, "CGImageGetWidth")
		purego.RegisterLibFunc(&cgImageGetHeight, h, "CGImageGetHeight")
		purego.RegisterLibFunc(&cgColorSpaceCreateDeviceRGB, h, "CGColorSpaceCreateDeviceRGB")
		purego.RegisterLibFunc(&cgBitmapContextCreate, h, "CGBitmapContextCreate")
		purego.RegisterLibFunc(&cgContextDrawImage, h, "CGContextDrawImage")
		purego.RegisterLibFunc(&cgContextRelease, h, "CGContextRelease")
		purego.RegisterLibFunc(&cgImageRelease, h, "CGImageRelease")
		purego.RegisterLibFunc(&cgColorSpaceRelease, h, "CGColorSpaceRelease")
	}()
	if cgDisplayCreateImage == nil || cgBitmapContextCreate == nil || cgContextDrawImage == nil {
		return nil, fmt.Errorf("解析 CoreGraphics 采集符号失败")
	}

	c := &cgCapturer{disp: cgMainDisplayID()}
	// 屏幕录制权限预检（macOS 10.15+；老系统无符号则跳过，靠运行时 NULL 兜底）。
	if loadScreenCaptureAccess(h) && cgPreflightScreenCapture != nil && !cgPreflightScreenCapture() {
		if cgRequestScreenCapture != nil {
			cgRequestScreenCapture()
		}
		openScreenRecordingSettings()
		return nil, fmt.Errorf("需要「屏幕录制」权限：已在系统设置中打开对应页面，请勾选本程序后完全退出并重新打开")
	}

	cs := cgColorSpaceCreateDeviceRGB()
	if cs == 0 {
		return nil, fmt.Errorf("CGColorSpaceCreateDeviceRGB 失败")
	}
	c.cs = cs
	return c, nil
}

// loadScreenCaptureAccess 注册屏幕录制权限符号；缺失（老 macOS）则静默跳过（recover 兜住 panic）。
func loadScreenCaptureAccess(h uintptr) bool {
	ok := false
	func() {
		defer func() { recover() }()
		purego.RegisterLibFunc(&cgPreflightScreenCapture, h, "CGPreflightScreenCaptureAccess")
		purego.RegisterLibFunc(&cgRequestScreenCapture, h, "CGRequestScreenCaptureAccess")
		ok = true
	}()
	return ok
}

// Capture 采集当前主屏一帧 RGBA 图像。
func (c *cgCapturer) Capture() (*Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf("采集器已关闭")
	}
	if c.cs == 0 {
		return nil, fmt.Errorf("CoreGraphics 未初始化")
	}
	img := cgDisplayCreateImage(c.disp)
	if img == 0 {
		return nil, fmt.Errorf("CGDisplayCreateImage 返回空（可能未授权「屏幕录制」或当前无图形会话）")
	}
	defer cgImageRelease(img)

	w := int(cgImageGetWidth(img))
	h := int(cgImageGetHeight(img))
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("显示器尺寸无效 %dx%d", w, h)
	}
	// 尺寸变化（分辨率/显示器切换）时重建位图上下文与缓冲（行字节 16 字节对齐，CoreGraphics 友好）。
	if w != c.w || h != c.h {
		if c.ctx != 0 {
			cgContextRelease(c.ctx)
			c.ctx = 0
		}
		c.w, c.h = w, h
		c.stride = (w*4 + 15) &^ 15
		c.buf = make([]byte, c.stride*h)
	}
	if c.ctx == 0 {
		ctx := cgBitmapContextCreate(unsafe.Pointer(&c.buf[0]), uintptr(w), uintptr(h),
			8, uintptr(c.stride), c.cs, cgBitmapInfoRGBA)
		if ctx == 0 {
			return nil, fmt.Errorf("CGBitmapContextCreate 失败")
		}
		c.ctx = ctx
	}
	// 整屏绘制到上下文（覆盖上帧），再转成本项目约定的 R,G,B,A。
	cgContextDrawImage(c.ctx, 0, 0, float64(w), float64(h), img)
	rgba := c.buf
	for i := 0; i+4 <= len(rgba); i += 4 {
		rgba[i], rgba[i+2] = rgba[i+2], rgba[i] // B,G,R,A → R,G,B,A
		rgba[i+3] = 0xFF
	}
	return &Frame{Width: w, Height: h, Stride: c.stride, RGBA: rgba}, nil
}

// Size 返回采集输出尺寸（供键鼠注入换算坐标）。
func (c *cgCapturer) Size() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.w, c.h
}

// Close 释放位图上下文与颜色空间。
func (c *cgCapturer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx != 0 {
		cgContextRelease(c.ctx)
		c.ctx = 0
	}
	if c.cs != 0 {
		cgColorSpaceRelease(c.cs)
		c.cs = 0
	}
	c.closed = true
	return nil
}

// openScreenRecordingSettings 打开“隐私与安全性 → 屏幕录制”设置页，引导用户把本程序加入白名单。
func openScreenRecordingSettings() {
	_ = exec.Command("open",
		"x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture").Start()
}
