// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package capture

import (
	"fmt"
	"os"
	"strings"
	"unsafe"

	"open123go/internal/rdcli/win"

	"golang.org/x/sys/windows"
)

// gdiCapturer 通过 GDI（gdi32/user32 syscall，纯 Go 零 CGO）采集**虚拟桌面**
// （全部显示器合并后的整体画面）。相比旧实现（只抓主显示器 + GetDIBits），
// 这里改用 CreateDIBSection 直接拿到像素缓冲，从根上消除两类问题：
//   - “屏幕不全”：虚拟桌面覆盖所有显示器，而非仅首个输出/主屏；
//   - “GetDIBits 失败”（getbit 错误）：不再调用不稳定的 GetDIBits，BitBlt 进
//     DIB 后直接读其 pvBits 即可。
//
// DXGI 桌面复制性能更高（单显示器场景），但因需直调 COM vtable（含尚未在真机
// 校准的索引）且有“只复制首个输出”的多显示器局限，默认关闭；确需在单显示器
// 追求极致性能且已验证 DXGI 可用的环境，可设 RDCLI_CAPTURE=d3d 启用。
type gdiCapturer struct {
	screenDC windows.Handle
	memDC    windows.Handle
	bmp      windows.Handle
	oldObj   windows.Handle
	pvBits   uintptr // CreateDIBSection 分配的像素缓冲（top-down BGRA）
	w, h     int
	originX  int // 虚拟桌面原点 X（通常为 0，副屏在左侧时为负）
	originY  int
}

func newPlatformCapturer() (Capturer, error) {
	// 显式要求 DXGI 时优先它；否则默认走 GDI 虚拟桌面（最稳、覆盖全部显示器）。
	if mode := strings.ToLower(os.Getenv("RDCLI_CAPTURE")); mode == "d3d" || mode == "dxgi" {
		if dxgi, err := newDXGICapturer(); err == nil {
			return dxgi, nil
		}
	}
	if g, err := newGDICapturer(); err == nil {
		return g, nil
	}
	// 最后再尝试 DXGI 兜底（理论上不会走到这里）。
	if dxgi, err := newDXGICapturer(); err == nil {
		return dxgi, nil
	}
	return nil, fmt.Errorf("无法初始化任何屏幕采集器")
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

// newGDICapturer 创建覆盖整个虚拟桌面的 GDI 采集器。
func newGDICapturer() (Capturer, error) {
	user32 := windows.NewLazySystemDLL("user32.dll")
	gdi32 := windows.NewLazySystemDLL("gdi32.dll")

	vx, vy, vw, vh := win.VirtualScreen()
	if vw <= 0 || vh <= 0 {
		// 取不到虚拟桌面尺寸时退用主屏尺寸，至少能抓一屏。
		cx, _, _ := user32.NewProc("GetSystemMetrics").Call(0) // SM_CXSCREEN
		cy, _, _ := user32.NewProc("GetSystemMetrics").Call(1) // SM_CYSCREEN
		vw, vh = int(cx), int(cy)
		vx, vy = 0, 0
	}
	if vw == 0 || vh == 0 {
		return nil, fmt.Errorf("无法获取屏幕尺寸（可能无桌面会话）")
	}

	hdc, _, _ := user32.NewProc("GetDC").Call(0) // 虚拟桌面 DC（覆盖全部显示器）
	if hdc == 0 {
		return nil, fmt.Errorf("GetDC(0) 失败")
	}
	screenDC := windows.Handle(hdc)

	memDCp, _, _ := gdi32.NewProc("CreateCompatibleDC").Call(hdc)
	if memDCp == 0 {
		user32.NewProc("ReleaseDC").Call(0, hdc)
		return nil, fmt.Errorf("CreateCompatibleDC 失败")
	}
	memDC := windows.Handle(memDCp)

	// 用 CreateDIBSection 直接分配带 pvBits 的 DIB（top-down，免去后续 GetDIBits）。
	bih := bitmapInfoHeader{
		Size:     uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:    int32(vw),
		Height:   -int32(vh), // 负高度：top-down，免去行翻转
		Planes:   1,
		BitCount: 32,
		Compression: 0, // BI_RGB
	}
	bmi := make([]byte, int(unsafe.Sizeof(bitmapInfoHeader{}))) // 32bpp BI_RGB 无需调色板/掩码
	*(*bitmapInfoHeader)(unsafe.Pointer(&bmi[0])) = bih

	var pvBits uintptr
	bmpp, _, _ := gdi32.NewProc("CreateDIBSection").Call(
		hdc,
		uintptr(unsafe.Pointer(&bmi[0])),
		0, // DIB_RGB_COLORS
		uintptr(unsafe.Pointer(&pvBits)),
		0, // hSection（NULL：由系统分配）
		0, // offset
	)
	if bmpp == 0 || pvBits == 0 {
		gdi32.NewProc("DeleteDC").Call(memDCp)
		user32.NewProc("ReleaseDC").Call(0, hdc)
		return nil, fmt.Errorf("CreateDIBSection 失败")
	}
	bmp := windows.Handle(bmpp)

	oldp, _, _ := gdi32.NewProc("SelectObject").Call(memDCp, bmpp)
	oldObj := windows.Handle(oldp)

	return &gdiCapturer{
		screenDC: screenDC, memDC: memDC, bmp: bmp, oldObj: oldObj,
		pvBits: pvBits, w: vw, h: vh, originX: vx, originY: vy,
	}, nil
}

func (c *gdiCapturer) Capture() (*Frame, error) {
	gdi32 := windows.NewLazySystemDLL("gdi32.dll")

	// BitBlt 从虚拟桌面 DC 的 (originX,originY) 拷到 DIB：覆盖全部显示器。
	ok, _, _ := gdi32.NewProc("BitBlt").Call(
		uintptr(c.memDC), 0, 0, uintptr(c.w), uintptr(c.h),
		uintptr(c.screenDC), uintptr(c.originX), uintptr(c.originY), 0x00CC0020, // SRCCOPY
	)
	if ok == 0 {
		return nil, fmt.Errorf("BitBlt 失败")
	}

	// 直接读 CreateDIBSection 的 pvBits（top-down BGRA），无需 GetDIBits。
	src := unsafe.Slice((*byte)(unsafe.Pointer(c.pvBits)), c.w*c.h*4)
	rgba := make([]byte, len(src))
	for i := 0; i+4 <= len(src); i += 4 {
		b, g, r, a := src[i], src[i+1], src[i+2], src[i+3]
		rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = r, g, b, a
	}

	return &Frame{Width: c.w, Height: c.h, Stride: c.w * 4, RGBA: rgba}, nil
}

// Size 返回采集输出尺寸（虚拟桌面尺寸）。
//
// 用途：键鼠注入需要知道操作员看到的画面有多大，才能把坐标换算到真实桌面
// 像素（DPI 虚拟化或采集降采样时两者不等，不换算鼠标就会偏）。
func (c *gdiCapturer) Size() (int, int) { return c.w, c.h }

func (c *gdiCapturer) Close() error {
	gdi32 := windows.NewLazySystemDLL("gdi32.dll")
	user32 := windows.NewLazySystemDLL("user32.dll")
	if c.oldObj != 0 {
		gdi32.NewProc("SelectObject").Call(uintptr(c.memDC), uintptr(c.oldObj))
	}
	if c.bmp != 0 {
		gdi32.NewProc("DeleteObject").Call(uintptr(c.bmp))
	}
	if c.memDC != 0 {
		gdi32.NewProc("DeleteDC").Call(uintptr(c.memDC))
	}
	if c.screenDC != 0 {
		user32.NewProc("ReleaseDC").Call(0, uintptr(c.screenDC))
	}
	return nil
}
