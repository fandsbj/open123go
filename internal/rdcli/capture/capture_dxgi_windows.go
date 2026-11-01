// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package capture

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DXGI 相关 GUID（用于 QueryInterface 与工厂创建）。
var (
	iidIDXGIFactory1          = makeGUID(0x7b7166ec, 0x21c7, 0x44ae, [8]byte{0xb2, 0x1a, 0xc9, 0xae, 0x32, 0x1a, 0xe3, 0x69})
	iidIDXGIAdapter1          = makeGUID(0x29038f61, 0x3839, 0x4626, [8]byte{0x91, 0xfd, 0x08, 0x98, 0x79, 0x01, 0x1a, 0x05})
	iidIDXGIOutput1           = makeGUID(0x00cd0e13, 0x8cd5, 0x4b4a, [8]byte{0x9c, 0x05, 0x2b, 0xd8, 0x65, 0xf4, 0x7a, 0x6e})
	iidID3D11Device           = makeGUID(0xdb6f6ddb, 0xac77, 0x4e88, [8]byte{0x82, 0x53, 0x81, 0x9d, 0xf9, 0xbb, 0xf1, 0x40})
	iidID3D11Texture2D        = makeGUID(0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c})
	iidIDXGIOutputDuplication = makeGUID(0x191cfac3, 0xa341, 0x470d, [8]byte{0xb2, 0x6e, 0xa8, 0x64, 0xf4, 0x28, 0x31, 0x9c})
)

// COM vtable 方法索引（基于 DXGI / D3D11 公开头文件；如某方法失败需在真机校准）。
const (
	idxFactoryEnumAdapters1  = 13 // IDXGIFactory1
	idxAdapterEnumOutputs    = 7  // IDXGIAdapter1
	idxOutputDuplicateOutput = 19 // IDXGIOutput1
	idxDuplAcquireNextFrame  = 8  // IDXGIOutputDuplication
	idxDuplReleaseFrame      = 14 // IDXGIOutputDuplication
	idxDuplGetDesc           = 7  // IDXGIOutputDuplication
	idxDeviceCreateTexture2D = 5  // ID3D11Device
	idxDeviceGetImmediateCtx = 30 // ID3D11Device
	idxTexMap                = 8  // ID3D11Texture2D
	idxTexUnmap              = 9  // ID3D11Texture2D
	idxCtxCopyResource       = 48 // ID3D11DeviceContext —— 候选值，真机需校准
)

const (
	d3d11SDKVersion      = 7
	d3d11UsageStaging    = 3
	d3d11CpuAccessRead   = 0x20000
	d3d11MapRead         = 1
	formatB8G8R8A8_UNORM = 87
	coinitMultithreaded  = 0x0
)

// dxgiModeDesc / outduplDesc / tex2dDesc / mappedSubres 为 DXGI/D3D11 结构的 Go 镜像，
// 字段顺序与对齐严格对应原生布局（64 位）。
type dxgiModeDesc struct {
	Width      uint32
	Height     uint32
	RefreshNum uint32
	RefreshDen uint32
	Format     uint32
	Scanline   uint32
	Scaling    uint32
}

type dxgiOutduplDesc struct {
	ModeDesc                dxgiModeDesc
	Rotation                uint32
	DesktopImageInSystemMem uint32 // BOOL
}

type d3d11Tex2DDesc struct {
	Width         uint32
	Height        uint32
	MipLevels     uint32
	ArraySize     uint32
	Format        uint32
	SampleCount   uint32
	SampleQuality uint32
	Usage         uint32
	BindFlags     uint32
	CPUAccess     uint32
	MiscFlags     uint32
}

type d3d11MappedSubres struct {
	PData      uintptr
	RowPitch   uint32
	DepthPitch uint32
}

// dxgiCapturer 基于 DXGI Desktop Duplication（性能远超 GDI）。
// 链路：D3D11CreateDevice → CreateDXGIFactory1 → EnumAdapters1 → EnumOutputs →
// IDXGIOutput1::DuplicateOutput → AcquireNextFrame → 复制至 staging 纹理 → Map 读取。
type dxgiCapturer struct {
	device  uintptr
	context uintptr
	dupl    uintptr
	staging uintptr
	w, h    int
	closed  bool
}

// newDXGICapturer 尝试初始化 DXGI 桌面复制；任何一步失败都返回错误（调用方回退 GDI）。
func newDXGICapturer() (Capturer, error) {
	if _, err := syscall.LoadDLL("d3d11.dll"); err != nil {
		return nil, fmt.Errorf("缺少 d3d11.dll: %w", err)
	}
	// 1) COM 初始化（多线程模型）
	windows.NewLazySystemDLL("ole32.dll").NewProc("CoInitializeEx").Call(0, coinitMultithreaded)

	// 2) 创建 D3D11 设备（使用默认适配器）
	var device, context uintptr
	fl := [6]uint32{0xB000, 0xA100, 0xA000, 0x9300, 0x9200, 0x9100} // 11_0..9_1
	d3d11 := windows.NewLazySystemDLL("d3d11.dll")
	r, _, _ := d3d11.NewProc("D3D11CreateDevice").Call(
		0, // pAdapter（用默认）
		0, // D3D_DRIVER_TYPE_UNKNOWN
		0, // Software
		0, // Flags
		uintptr(unsafe.Pointer(&fl[0])),
		uintptr(len(fl)),
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&device)),
		0,
		uintptr(unsafe.Pointer(&context)),
	)
	if r != 0 || device == 0 {
		return nil, fmt.Errorf("D3D11CreateDevice 失败 (hr=0x%x)", r)
	}

	// 3) 创建 DXGI 工厂
	var factory uintptr
	dxgi := windows.NewLazySystemDLL("dxgi.dll")
	if hr, _, _ := dxgi.NewProc("CreateDXGIFactory1").Call(
		uintptr(unsafe.Pointer(&iidIDXGIFactory1)),
		uintptr(unsafe.Pointer(&factory)),
	); hr != 0 || factory == 0 {
		release(device)
		return nil, fmt.Errorf("CreateDXGIFactory1 失败 (hr=0x%x)", hr)
	}

	// 4) 枚举第一个适配器
	var adapter uintptr
	if hr, _, _ := comCall(vmethod(factory, idxFactoryEnumAdapters1), factory, uintptr(0), uintptr(unsafe.Pointer(&adapter))); hr != 0 || adapter == 0 {
		release(factory)
		release(device)
		return nil, fmt.Errorf("EnumAdapters1 失败 (hr=0x%x)", hr)
	}

	// 5) 枚举第一个输出
	var output uintptr
	if hr, _, _ := comCall(vmethod(adapter, idxAdapterEnumOutputs), adapter, uintptr(0), uintptr(unsafe.Pointer(&output))); hr != 0 || output == 0 {
		release(adapter)
		release(factory)
		release(device)
		return nil, fmt.Errorf("EnumOutputs 失败 (hr=0x%x)", hr)
	}

	// 6) 取 IDXGIOutput1 并启动 Desktop Duplication
	var output1 uintptr
	if hr := queryInterface(output, &iidIDXGIOutput1, &output1); hr != 0 || output1 == 0 {
		release(output)
		release(adapter)
		release(factory)
		release(device)
		return nil, fmt.Errorf("QueryInterface(IDXGIOutput1) 失败 (hr=0x%x)", hr)
	}
	var dupl uintptr
	if hr, _, _ := comCall(vmethod(output1, idxOutputDuplicateOutput), output1, device, uintptr(unsafe.Pointer(&dupl))); hr != 0 || dupl == 0 {
		release(output1)
		release(output)
		release(adapter)
		release(factory)
		release(device)
		return nil, fmt.Errorf("DuplicateOutput 失败（可能不支持或已独占）(hr=0x%x)", hr)
	}

	// 7) 读取桌面尺寸
	var dd dxgiOutduplDesc
	comCall(vmethod(dupl, idxDuplGetDesc), dupl, uintptr(unsafe.Pointer(&dd)))
	w, h := int(dd.ModeDesc.Width), int(dd.ModeDesc.Height)
	if w == 0 || h == 0 {
		release(dupl)
		release(output1)
		release(output)
		release(adapter)
		release(factory)
		release(device)
		return nil, fmt.Errorf("DXGI 桌面尺寸为 0")
	}

	// 8) 创建 staging 纹理（CPU 可读），供每帧拷贝
	staging, err := createStagingTexture(device, uint32(w), uint32(h))
	if err != nil {
		release(dupl)
		release(output1)
		release(output)
		release(adapter)
		release(factory)
		release(device)
		return nil, err
	}

	return &dxgiCapturer{device: device, context: context, dupl: dupl, staging: staging, w: w, h: h}, nil
}

// createStagingTexture 创建一块 CPU 可读的 staging 纹理。
func createStagingTexture(device uintptr, w, h uint32) (uintptr, error) {
	desc := d3d11Tex2DDesc{
		Width:       w,
		Height:      h,
		MipLevels:   1,
		ArraySize:   1,
		Format:      formatB8G8R8A8_UNORM,
		SampleCount: 1,
		Usage:       d3d11UsageStaging,
		CPUAccess:   d3d11CpuAccessRead,
	}
	var tex uintptr
	if hr, _, _ := comCall(vmethod(device, idxDeviceCreateTexture2D), device, uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&tex))); hr != 0 || tex == 0 {
		return 0, fmt.Errorf("CreateTexture2D(staging) 失败 (hr=0x%x)", hr)
	}
	return tex, nil
}

// HardwareAccelerated 报告本采集器走 GPU 路径。
// DXGI 桌面复制把帧留在显存里（D3D11 资源 → staging 映射），
// 全过程不经 GDI 的 CPU 位图拷贝，这正是“硬件加速”在采集侧的落地。
func (c *dxgiCapturer) HardwareAccelerated() bool { return true }

func (c *dxgiCapturer) Capture() (*Frame, error) {
	if c.closed {
		return nil, fmt.Errorf("采集器已关闭")
	}
	// 1) 获取下一帧（超时 1000ms，超时则重试）
	var frameInfo [28]byte
	var resource uintptr
	hr, _, _ := comCall(vmethod(c.dupl, idxDuplAcquireNextFrame), c.dupl, uintptr(1000), uintptr(unsafe.Pointer(&frameInfo[0])), uintptr(unsafe.Pointer(&resource)))
	if hr != 0 || resource == 0 {
		// 超时或无新帧：返回特定错误，由上层跳过
		return nil, errNoNewFrame
	}
	defer func() {
		release(resource)
		comCall(vmethod(c.dupl, idxDuplReleaseFrame), c.dupl)
	}()

	// 2) 资源 → ID3D11Texture2D
	var tex uintptr
	if queryInterface(resource, &iidID3D11Texture2D, &tex) != 0 || tex == 0 {
		return nil, fmt.Errorf("资源无法转为 ID3D11Texture2D")
	}
	defer release(tex)

	// 3) 拷贝到 staging（CPU 可读）
	comCall(vmethod(c.context, idxCtxCopyResource), c.context, c.staging, tex)

	// 4) Map 读取
	var mapped d3d11MappedSubres
	if hr, _, _ := comCall(vmethod(c.staging, idxTexMap), c.staging, uintptr(0), uintptr(d3d11MapRead), 0, uintptr(unsafe.Pointer(&mapped))); hr != 0 || mapped.PData == 0 {
		return nil, fmt.Errorf("Map(staging) 失败 (hr=0x%x)", hr)
	}
	defer comCall(vmethod(c.staging, idxTexUnmap), c.staging, uintptr(0), 0)

	src := unsafe.Slice((*byte)(unsafe.Pointer(mapped.PData)), int(mapped.RowPitch)*c.h)
	stride := c.w * 4
	rgba := make([]byte, stride*c.h)
	rowBytes := c.w * 4
	for y := 0; y < c.h; y++ {
		srcOff := y * int(mapped.RowPitch)
		dstOff := y * stride
		sr := src[srcOff : srcOff+rowBytes]
		for i := 0; i+4 <= len(sr); i += 4 {
			b, g, r, a := sr[i], sr[i+1], sr[i+2], sr[i+3]
			o := dstOff + i
			rgba[o], rgba[o+1], rgba[o+2], rgba[o+3] = r, g, b, a
		}
	}
	return &Frame{Width: c.w, Height: c.h, Stride: stride, RGBA: rgba}, nil
}

// Size 返回采集输出尺寸。
//
// 用途：键鼠注入需要知道操作员看到的画面有多大，才能把坐标换算到真实桌面
// 像素（DPI 虚拟化或采集降采样时两者不等，不换算鼠标就会偏）。
func (c *dxgiCapturer) Size() (int, int) { return c.w, c.h }

func (c *dxgiCapturer) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	if c.staging != 0 {
		release(c.staging)
	}
	if c.dupl != 0 {
		release(c.dupl)
	}
	if c.device != 0 {
		release(c.device)
	}
	return nil
}

// errNoNewFrame 表示 AcquireNextFrame 超时，调用方应跳过而非报错。
var errNoNewFrame = fmt.Errorf("DXGI: 暂无可捕获新帧")
