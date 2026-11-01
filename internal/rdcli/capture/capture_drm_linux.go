// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

package capture

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux DRM/KMS 无头采集：基于 DUMB 缓冲 + mmap（纯 Go 零 CGO，走 x/sys/unix 的 ioctl/mmap）。
//
// 适用：带 KMS 驱动的控制台/无头环境（如麒麟 ARM64 盒子接显示器、或 fbdev 控制台）。
// 注意：本实现把 CRTC 切到自建的 DUMB 帧缓冲并读取其内容，等价于“抓当前控制台画面”。
// 在已运行 X11/Wayland 合成器的桌面，DUMB 缓冲不含合成器画面（需各合成器私有抓取协议），
// 此时请用 capture_linux.go 的 X11 采集器。真机像素需在目标硬件人工验证。

// ---- ioctl 编号（运行时按结构体大小计算，跨架构稳定）----
func drmIoctl(nr uint, size uintptr) uint {
	const dirRW = 3 // _IOC_READ|_IOC_WRITE
	return (dirRW << 30) | (uint('d') << 8) | (nr << 0) | (uint(size) << 16)
}

// drmIoctlPtr 执行带结构的 ioctl，结构大小由泛型自动推导，返回 errno（0=成功）。
func drmIoctlPtr[T any](fd int, nr uint, v *T) unix.Errno {
	req := drmIoctl(nr, unsafe.Sizeof(*v))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(unsafe.Pointer(v)))
	return errno
}

const (
	nrSetClientCap     = 0x1d
	nrModeGetResources = 0xA4
	nrModeGetConnector = 0xA7
	nrModeGetEncoder   = 0xA6
	nrModeGetCrtc      = 0xA2
	nrModeSetCrtc      = 0xA3
	nrModeCreateDumb   = 0xB2
	nrModeMapDumb      = 0xB3
	nrModeAddFB        = 0xAD
	nrModeDestroyDumb  = 0xB4

	clientCapDumbBuffer = 1
	drmModeConnected    = 1
)

// ---- UAPI 结构体（字段顺序/对齐严格对应 Linux drm_mode.h / drm.h）----
type drmModeCardRes struct {
	FbIdPtr         uint64
	CrtcIdPtr       uint64
	ConnectorIdPtr  uint64
	EncoderIdPtr    uint64
	CountFbs        uint32
	CountCrtcs      uint32
	CountConnectors uint32
	CountEncoders   uint32
	MinWidth        uint32
	MaxWidth        uint32
	MinHeight       uint32
	MaxHeight       uint32
}

type drmModeGetConnector struct {
	EncodersPtr     uint64
	ModesPtr        uint64
	PropsPtr        uint64
	PropValuesPtr   uint64
	CountModes      uint32
	CountProps      uint32
	CountEncoders   uint32
	EncoderId       uint32
	ConnectorId     uint32
	ConnectorType   uint32
	ConnectorTypeId uint32
	Connection      uint32
	MmWidth         uint32
	MmHeight        uint32
	Subpixel        uint32
	Pad             uint32
}

type drmModeGetEncoder struct {
	EncoderId      uint32
	EncoderType    uint32
	CrtcId         uint32
	PossibleCrtcs  uint32
	PossibleClones uint32
}

type drmModeModeInfo struct {
	Clock      uint32
	Hdisplay   uint16
	HsyncStart uint16
	HsyncEnd   uint16
	Htotal     uint16
	Hskew      uint16
	Vdisplay   uint16
	VsyncStart uint16
	VsyncEnd   uint16
	Vtotal     uint16
	Vscan      uint16
	Vrefresh   uint32
	Flags      uint32
	Type       uint32
	Name       [32]byte
}

type drmModeCrtc struct {
	SetConnectorsPtr uint64
	CountConnectors  uint32
	CrtcId           uint32
	FbId             uint32
	X                uint32
	Y                uint32
	GammaSize        uint32
	ModeValid        uint32
	Mode             drmModeModeInfo
}

type drmModeCreateDumb struct {
	Height uint32
	Width  uint32
	Bpp    uint32
	Flags  uint32
	Handle uint32
	Pitch  uint32
	Size   uint64
}

type drmModeMapDumb struct {
	Handle uint32
	Pad    uint32
	Offset uint64
}

type drmModeFBCmd struct {
	FbId   uint32
	Width  uint32
	Height uint32
	Pitch  uint32
	Bpp    uint32
	Depth  uint32
	Handle uint32
}

type drmModeSetClientCap struct {
	Capability uint64
	Value      uint64
}

// drmCapturer 通过 KMS DUMB 缓冲采集主显示。
type drmCapturer struct {
	fd      int
	fbId    uint32
	handle  uint32
	mmapBuf []byte
	pitch   int
	w, h    int
	closed  bool
}

// newDRMCapturer 尝试 KMS/DUMB 无头采集（优先于 X11，适合无合成器的控制台/ARM 盒子）。
func newDRMCapturer() (Capturer, error) {
	fd, err := unix.Open("/dev/dri/card0", os.O_RDWR, 0)
	if err != nil {
		fd, err = unix.Open("/dev/dri/card1", os.O_RDWR, 0) // 尝试 card1
		if err != nil {
			return nil, fmt.Errorf("无法打开 DRM 设备（需 /dev/dri/cardN 及权限）: %w", err)
		}
	}

	// 启用 DUMB 缓冲能力
	cap := drmModeSetClientCap{Capability: clientCapDumbBuffer, Value: 1}
	if errno := drmIoctlPtr(fd, nrSetClientCap, &cap); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("设置 DUMB_BUFFER 能力失败: %v", errno)
	}

	// 枚举资源（首次调用仅取计数）
	var res drmModeCardRes
	if errno := drmIoctlPtr(fd, nrModeGetResources, &res); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("获取 DRM 资源失败: %v", errno)
	}
	if res.CountConnectors == 0 || res.CountCrtcs == 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("无可用连接器或 CRTC")
	}

	// 二次调用填充连接器 id 数组。
	// 注意：GETRESOURCES 是 _IOWR，同一结构体既是输入（count_* 告知缓冲区容量）
	// 又是输出。这里 count_connectors 必须保持上一步读到的值，**不要**改动它 ——
	// 曾有一行 `res.CountConnectors = res.CountConnectors` 的无效自赋值，被 go vet 抓出。
	idsBuf := make([]byte, res.CountConnectors*4)
	res.ConnectorIdPtr = uint64(uintptr(unsafe.Pointer(&idsBuf[0])))
	if errno := drmIoctlPtr(fd, nrModeGetResources, &res); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("填充连接器列表失败: %v", errno)
	}
	connIds := make([]uint32, res.CountConnectors)
	for i := range connIds {
		connIds[i] = *(*uint32)(unsafe.Pointer(&idsBuf[i*4]))
	}

	// 找到第一个“已连接”的连接器，取其 CRTC 与当前模式尺寸
	var crtcId, connId uint32
	var modeW, modeH uint16
	found := false
	for _, cid := range connIds {
		var c drmModeGetConnector
		c.ConnectorId = cid
		if errno := drmIoctlPtr(fd, nrModeGetConnector, &c); errno != 0 {
			continue
		}
		if c.Connection != drmModeConnected {
			continue
		}
		var enc drmModeGetEncoder
		enc.EncoderId = c.EncoderId
		if errno := drmIoctlPtr(fd, nrModeGetEncoder, &enc); errno != 0 || enc.CrtcId == 0 {
			continue
		}
		crtcId, connId = enc.CrtcId, cid
		var cr drmModeCrtc
		cr.CrtcId = crtcId
		if errno := drmIoctlPtr(fd, nrModeGetCrtc, &cr); errno == 0 && cr.ModeValid != 0 {
			modeW, modeH = cr.Mode.Hdisplay, cr.Mode.Vdisplay
		}
		found = true
		break
	}
	if !found || crtcId == 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("未找到已连接显示器或有效 CRTC/模式")
	}
	w, h := int(modeW), int(modeH)
	if w == 0 || h == 0 {
		w, h = 1920, 1080 // 兜底
	}

	// 创建 DUMB 缓冲
	var dumb drmModeCreateDumb
	dumb.Width, dumb.Height, dumb.Bpp = uint32(w), uint32(h), 32
	if errno := drmIoctlPtr(fd, nrModeCreateDumb, &dumb); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("创建 DUMB 缓冲失败: %v", errno)
	}

	// 注册帧缓冲
	var fb drmModeFBCmd
	fb.Width, fb.Height, fb.Pitch, fb.Bpp, fb.Depth, fb.Handle = uint32(w), uint32(h), dumb.Pitch, 32, 24, dumb.Handle
	if errno := drmIoctlPtr(fd, nrModeAddFB, &fb); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("注册帧缓冲失败: %v", errno)
	}

	// 映射 DUMB 缓冲
	var mdrm drmModeMapDumb
	mdrm.Handle = dumb.Handle
	if errno := drmIoctlPtr(fd, nrModeMapDumb, &mdrm); errno != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("映射 DUMB 缓冲失败: %v", errno)
	}
	mmapBuf, err := unix.Mmap(fd, int64(mdrm.Offset), int(dumb.Size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("mmap 帧缓冲失败: %v", err)
	}

	// 把 CRTC 切到该帧缓冲（控制台场景可抓到内容）
	var cr drmModeCrtc
	cr.CrtcId = crtcId
	cr.FbId = fb.FbId
	cr.ModeValid = 1
	cr.Mode.Hdisplay = uint16(w)
	cr.Mode.Vdisplay = uint16(h)
	connArr := []uint32{connId}
	cr.SetConnectorsPtr = uint64(uintptr(unsafe.Pointer(&connArr[0])))
	cr.CountConnectors = 1
	_ = drmIoctlPtr(fd, nrModeSetCrtc, &cr)

	return &drmCapturer{fd: fd, fbId: fb.FbId, handle: dumb.Handle, mmapBuf: mmapBuf, pitch: int(dumb.Pitch), w: w, h: h}, nil
}

// HardwareAccelerated 报告本采集器走 GPU/显示控制器路径。
// DRM/KMS 直接 mmap 显示控制器的帧缓冲（dumb buffer），不经过 X11 的
// GetImage 往返，无桌面（控制台/无头）场景也能拿到真实画面。
func (c *drmCapturer) HardwareAccelerated() bool { return true }

func (c *drmCapturer) Capture() (*Frame, error) {
	if c.closed {
		return nil, fmt.Errorf("采集器已关闭")
	}
	stride := c.w * 4
	rgba := make([]byte, stride*c.h)
	rowBytes := c.pitch // 实际行字节（可能含对齐填充）
	for y := 0; y < c.h; y++ {
		srcOff := y * rowBytes
		dstOff := y * stride
		for x := 0; x+4 <= stride; x += 4 {
			b := c.mmapBuf[srcOff+x]
			g := c.mmapBuf[srcOff+x+1]
			r := c.mmapBuf[srcOff+x+2]
			o := dstOff + x
			rgba[o], rgba[o+1], rgba[o+2], rgba[o+3] = r, g, b, 0xFF
		}
	}
	return &Frame{Width: c.w, Height: c.h, Stride: stride, RGBA: rgba}, nil
}

// Size 返回采集输出尺寸。
//
// 用途：键鼠注入需要知道操作员看到的画面有多大，才能把坐标换算到真实桌面
// 像素（DPI 虚拟化或采集降采样时两者不等，不换算鼠标就会偏）。
func (c *drmCapturer) Size() (int, int) { return c.w, c.h }

func (c *drmCapturer) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	if c.mmapBuf != nil {
		_ = unix.Munmap(c.mmapBuf)
	}
	if c.handle != 0 {
		var d drmModeCreateDumb
		d.Handle = c.handle
		_ = drmIoctlPtr(c.fd, nrModeDestroyDumb, &d)
	}
	_ = unix.Close(c.fd)
	return nil
}
