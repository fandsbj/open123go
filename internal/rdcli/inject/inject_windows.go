// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package inject

import (
	"fmt"
	"syscall"
	"unsafe"

	"open123go/internal/rdcli/win"
)

// Windows 键鼠注入：user32!SendInput。
//
// 全部为 syscall 直调（纯 Go 零 CGO），与 capture/com_windows.go 的做法一致。
// 键盘按**扫描码**注入（KEYEVENTF_SCANCODE）而非虚拟键码：前端上报的本就是物理
// 按键（KeyboardEvent.code），扫描码能绕开键盘布局差异，Ctrl+C 之类的组合不会因为
// 受助机装了不同输入法/布局而错位。

var (
	user32        = syscall.NewLazyDLL("user32.dll")
	procSendInput = user32.NewProc("SendInput")
)

// SendInput 的常量定义（winuser.h）。
const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheel       = 0x0800
	mouseAbsolute    = 0x8000
	mouseVirtualDesk = 0x4000 // MOUSEEVENTF_VIRTUALDESK：绝对坐标按整个虚拟桌面归一化（覆盖全部显示器）
	keyEventExtended = 0x0001
	keyEventKeyUp    = 0x0002
	keyEventScanCode = 0x0008

	wheelStep = 120 // WHEEL_DELTA
)

// mouseInput 与 Windows MOUSEINPUT 二进制等价（x64 下 32 字节）。
type mouseInput struct {
	dx          int32
	dy          int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

// keybdInput 与 Windows KEYBDINPUT 二进制等价（x64 下 24 字节）。
type keybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

// input 与 Windows INPUT 二进制等价：type(4) + 对齐填充(4) + union(32) = 40 字节。
// union 里取最大的 MOUSEINPUT(TAG 32) 作占位，键盘事件写进同一段内存的前 24 字节。
type input struct {
	typ uint32
	_   uint32
	mi  mouseInput
}

type winBackend struct{}

// probePlatform Windows 下恒可用：SendInput 对普通进程开放，没有额外前置条件
// （不像 Linux 需要 X server、macOS 需要辅助功能授权）。
func probePlatform() platformProbe { return platformProbe{b: winBackend{}} }

// screenSize 虚拟桌面（全部显示器合并）像素尺寸，与采集坐标系严格对齐，
// 作为键鼠绝对坐标的基准。多显示器下必须用虚拟桌面尺寸，否则鼠标只在主屏范围内有效。
//
// 注意：本坐标系与 capture 的 GDI 虚拟桌面采集同源（都来自 GetSystemMetrics 的
// SM_C*VIRTUALSCREEN），原点偏移在归一化时相互抵消，故 move() 收到的“采集画面像素”
// 直接按虚拟桌面尺寸归一化即可落到正确显示器上。
func (winBackend) screenSize() (int, int, bool) {
	_, _, sw, sh := win.VirtualScreen()
	if sw <= 1 || sh <= 1 {
		return 0, 0, false
	}
	return sw, sh, true
}

func (b winBackend) move(x, y int) error {
	sw, sh, ok := b.screenSize()
	if !ok {
		return fmt.Errorf("注入: 取屏幕尺寸失败")
	}
	// MOUSEEVENTF_ABSOLUTE 要求把像素坐标归一化到 0..65535（含端点，故用 w-1 做分母）。
	// 配合 MOUSEEVENTF_VIRTUALDESK，0..65535 覆盖整个虚拟桌面（全部显示器），
	// 鼠标才能落在该去的那块屏上，而不是只在主屏游走。
	nx := clampN(int32(int64(x)*65535/int64(sw-1)), 65535)
	ny := clampN(int32(int64(y)*65535/int64(sh-1)), 65535)
	return sendInputs([]input{{
		typ: inputMouse,
		mi:  mouseInput{dx: nx, dy: ny, dwFlags: mouseMove | mouseAbsolute | mouseVirtualDesk},
	}})
}

func (winBackend) button(btn int, down bool) error {
	var flags uint32
	switch btn {
	case 1:
		if down {
			flags = mouseLeftDown
		} else {
			flags = mouseLeftUp
		}
	case 2:
		if down {
			flags = mouseRightDown
		} else {
			flags = mouseRightUp
		}
	case 3:
		if down {
			flags = mouseMiddleDown
		} else {
			flags = mouseMiddleUp
		}
	default:
		return nil // 未知按键：静默忽略
	}
	return sendInputs([]input{{typ: inputMouse, mi: mouseInput{dwFlags: flags}}})
}

func (winBackend) wheel(delta int) error {
	if delta == 0 {
		return nil
	}
	// mouseData 为带符号的 WHEEL_DELTA 倍数（高位字节在 x64 上仍需正确符号扩展）。
	data := uint32(int32(delta * wheelStep))
	return sendInputs([]input{{typ: inputMouse, mi: mouseInput{mouseData: data, dwFlags: mouseWheel}}})
}

func (winBackend) key(scan int, down, extended bool) error {
	if scan <= 0 || scan > 0xFF {
		return nil
	}
	flags := uint32(keyEventScanCode)
	if down == false {
		flags |= keyEventKeyUp
	}
	if extended {
		flags |= keyEventExtended
	}
	in := input{typ: inputKeyboard}
	// 直接写入 union 起始处：KEYBDINPUT 与 MOUSEINPUT 共用同一段内存。
	*(*keybdInput)(unsafe.Pointer(&in.mi)) = keybdInput{wScan: uint16(scan), dwFlags: flags}
	return sendInputs([]input{in})
}

// sendInputs 一次性提交事件序列（SendInput 保证原子性，不会被其它输入打断）。
func sendInputs(list []input) error {
	if len(list) == 0 {
		return nil
	}
	r, _, err := procSendInput.Call(
		uintptr(len(list)),
		uintptr(unsafe.Pointer(&list[0])),
		unsafe.Sizeof(input{}),
	)
	if r == 0 {
		if err != nil && err != syscall.Errno(0) {
			return fmt.Errorf("注入: SendInput 失败: %w", err)
		}
		return fmt.Errorf("注入: SendInput 未接受事件")
	}
	return nil
}

func clampN(v, hi int32) int32 {
	if v < 0 {
		return 0
	}
	if v > hi {
		return hi
	}
	return v
}
