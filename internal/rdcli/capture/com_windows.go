// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package capture

import (
	"syscall"
	"unsafe"
)

// 以下 COM 辅助函数允许在不引入 cgo 的前提下，直接通过 vtable 调用 Windows COM
// 接口（DXGI / D3D11）。COM 方法采用 stdcall 调用约定，this 指针作为首个参数。
// 这些辅助函数仅用于 Windows 原生采集（DXGI 桌面复制），无法在本沙箱验证像素，
// 需在有桌面会话的 Windows 上人工验证。

// guid 对应 Windows GUID 结构（16 字节）。
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

func makeGUID(d1 uint32, d2, d3 uint16, d4 [8]byte) guid {
	return guid{Data1: d1, Data2: d2, Data3: d3, Data4: d4}
}

// comCall 调用 COM 虚方法。fn 为方法指针，args[0] 必须是 this。
// 返回 HRESULT（r1）；r2 为第二返回值。
func comCall(fn uintptr, args ...uintptr) (r1, r2 uintptr, _ error) {
	switch len(args) {
	case 1:
		return syscall.Syscall(fn, 1, args[0], 0, 0)
	case 2:
		return syscall.Syscall(fn, 2, args[0], args[1], 0)
	case 3:
		return syscall.Syscall(fn, 3, args[0], args[1], args[2])
	case 4:
		return syscall.Syscall6(fn, 4, args[0], args[1], args[2], args[3], 0, 0)
	case 5:
		return syscall.Syscall6(fn, 5, args[0], args[1], args[2], args[3], args[4], 0)
	case 6:
		return syscall.Syscall6(fn, 6, args[0], args[1], args[2], args[3], args[4], args[5])
	case 7:
		return syscall.Syscall9(fn, 7, args[0], args[1], args[2], args[3], args[4], args[5], args[6], 0, 0)
	case 8:
		return syscall.Syscall9(fn, 8, args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], 0)
	case 9:
		return syscall.Syscall9(fn, 9, args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8])
	default:
		panic("comCall: 参数过多")
	}
}

// vmethod 取接口指针 obj 的第 idx 个虚方法函数指针。
func vmethod(obj uintptr, idx int) uintptr {
	vtable := *(*uintptr)(unsafe.Pointer(obj))
	return *(*uintptr)(unsafe.Pointer(vtable + uintptr(idx)*unsafe.Sizeof(uintptr(0))))
}

// queryInterface 等价于 obj->QueryInterface(riid, out)。
func queryInterface(obj uintptr, riid *guid, out *uintptr) uintptr {
	r1, _, _ := comCall(vmethod(obj, 0), obj, uintptr(unsafe.Pointer(riid)), uintptr(unsafe.Pointer(out)))
	return r1
}

// release 等价于 obj->Release()。
func release(obj uintptr) {
	_, _, _ = comCall(vmethod(obj, 2), obj)
}
