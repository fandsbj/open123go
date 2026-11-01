// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build darwin

package inject

// macOS 键鼠注入：CoreGraphics 的 CGEventPost（纯 Go 零 CGO，经 purego 在运行时解析框架符号）。
//
// 为什么不用 cgo：本项目是「纯 Go 零 CGO、在 Windows 上交叉编译」的栈。cgo 既要求开启
// CGO、又把 macOS 二进制绑定到 macOS SDK，导致无法从 Windows 产出 darwin 包。
// purego 用 dyld 在运行时解析 CoreGraphics / ApplicationServices 符号并手工拼 ABI
// （含浮点寄存器），既不破坏零 CGO，又能让 GOOS=darwin GOARCH=arm64/amd64 直接从
// Windows 交叉编译出来。
//
// 关键前提（macOS 安全设计）：合成输入（CGEventPost）只有在「系统设置 → 隐私与安全性
// → 辅助功能」把本程序加入白名单后才生效；未授权时事件被**静默丢弃**（函数不报错）。
// 因此 probe 会检查 AXIsProcessTrusted，未授权则把原因如实返回给 UI，并自动打开设置页引导。
//
// 坐标：CGEvent 全局坐标原点在主屏左上、y 向下，与本项目操作员坐标系一致；屏幕尺寸用
// CGMainDisplayID + CGDisplayPixelsWide/High 取主屏（采集侧若只采主屏则等比例恒等）。

import (
	"fmt"
	"os/exec"
	"sync"

	"github.com/ebitengine/purego"
)

// CoreGraphics / ApplicationServices 符号（经 purego 在运行时解析；纯 Go 零 CGO）。
var (
	cgEventSourceCreate        func(stateID int32) uint64
	cgEventCreateKeyboardEvent func(source uint64, virtualKey uint16, keyDown bool) uint64
	// CGPoint 是 {double x, double y}：在 amd64 SysV / arm64 AAPCS64 下都作为两个
	// 浮点寄存器（XMM0+XMM1 / S0+S1）传递，所以这里用两个 float64 参数冒充 CGPoint，
	// 与 C 的 `CGPoint location` 在 ABI 上完全等价（purego 在 darwin 上支持浮点参数）。
	cgEventCreateMouseEvent    func(source uint64, eventType uint32, x, y float64, button uint32) uint64
	cgEventCreateScrollWheelEv func(source uint64, units uint32, wheelCount uint32, value int32) uint64
	cgEventPost                func(tap uint32, event uint64)
	cfRelease                  func(ref uint64)
	axIsProcessTrusted         func() bool
	cgMainDisplayID            func() uint32
	cgDisplayPixelsWide        func(display uint32) uint64
	cgDisplayPixelsHigh        func(display uint32) uint64
)

// loadCoreGraphics 加载框架并解析符号；任意一步失败都返回 err（probe 据此判为不可用）。
// RegisterLibFunc 在符号缺失时会 panic，故用 recover 兜住，避免拖垮整个进程。
func loadCoreGraphics() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("解析 CoreGraphics 符号失败: %v", r)
		}
	}()
	// RTLD_GLOBAL 让符号对后续 dlsym 可见；框架位于 dyld 共享缓存，Dlopen 总能拿到句柄。
	cg, e := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if e != nil {
		return fmt.Errorf("加载 CoreGraphics 失败: %v", e)
	}
	as, e := purego.Dlopen("/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices",
		purego.RTLD_GLOBAL|purego.RTLD_LAZY)
	if e != nil {
		return fmt.Errorf("加载 ApplicationServices 失败: %v", e)
	}
	purego.RegisterLibFunc(&cgEventSourceCreate, cg, "CGEventSourceCreate")
	purego.RegisterLibFunc(&cgEventCreateKeyboardEvent, cg, "CGEventCreateKeyboardEvent")
	purego.RegisterLibFunc(&cgEventCreateMouseEvent, cg, "CGEventCreateMouseEvent")
	purego.RegisterLibFunc(&cgEventCreateScrollWheelEv, cg, "CGEventCreateScrollWheelEvent")
	purego.RegisterLibFunc(&cgEventPost, cg, "CGEventPost")
	purego.RegisterLibFunc(&cfRelease, cg, "CFRelease")
	purego.RegisterLibFunc(&cgMainDisplayID, cg, "CGMainDisplayID")
	purego.RegisterLibFunc(&cgDisplayPixelsWide, cg, "CGDisplayPixelsWide")
	purego.RegisterLibFunc(&cgDisplayPixelsHigh, cg, "CGDisplayPixelsHigh")
	purego.RegisterLibFunc(&axIsProcessTrusted, as, "AXIsProcessTrusted")
	return nil
}

// CGEvent 常量（Quartz/CoreGraphics 头文件中的整型字面量）。
const (
	kCGEventSourceStateCombinedSession = 0 // kCGEventSourceStateCombinedSessionState
	kCGHIDEventTap                     = 0 // kCGHIDEventTap
	kCGScrollEventUnitLine              = 0 // kCGScrollEventUnitLine

	kCGEventMouseMoved     = 10
	kCGEventLeftMouseDown  = 1
	kCGEventLeftMouseUp    = 2
	kCGEventRightMouseDown = 3
	kCGEventRightMouseUp   = 4
	kCGEventOtherMouseDown = 25
	kCGEventOtherMouseUp   = 26

	kCGMouseButtonLeft   = 0
	kCGMouseButtonRight  = 1
	kCGMouseButtonMiddle = 2
)

// macKeycode 把前端上报的 PS/2 set-1 扫描码映射到 macOS 的 kVK 虚拟键码。
//
// 与 Windows（直接用 set-1 扫描码）/ Linux（set-1 + 8 走 evdev）不同，macOS 的
// CGEventCreateKeyboardEvent 只认 kVK 码，因此单独建表。只收录前端会上报的键，
// 未收录的键静默忽略（与另两个平台一致：宁可少数小键盘键退化，也不让主键失灵）。
var macKeycode = map[int]uint16{
	0x01: 0x35, // Esc
	0x02: 0x12, 0x03: 0x13, 0x04: 0x14, 0x05: 0x15, 0x06: 0x17, 0x07: 0x16,
	0x08: 0x1A, 0x09: 0x1C, 0x0A: 0x19, 0x0B: 0x1D, 0x0C: 0x1B, 0x0D: 0x18,
	0x0E: 0x33, // Backspace
	0x0F: 0x30, // Tab
	0x10: 0x0C, 0x11: 0x0D, 0x12: 0x0E, 0x13: 0x0F, 0x14: 0x11, 0x15: 0x10,
	0x16: 0x20, 0x17: 0x22, 0x18: 0x1F, 0x19: 0x23, 0x1A: 0x21, 0x1B: 0x1E,
	0x1C: 0x24, // Enter
	0x1D: 0x3B, // Left Ctrl
	0x1E: 0x00, 0x1F: 0x01, 0x20: 0x02, 0x21: 0x03, 0x22: 0x05, 0x23: 0x04,
	0x24: 0x26, 0x25: 0x28, 0x26: 0x25, 0x27: 0x29, 0x28: 0x27, 0x29: 0x32,
	0x2A: 0x38, // Left Shift
	0x2B: 0x2A, // Backslash
	0x2C: 0x06, 0x2D: 0x07, 0x2E: 0x08, 0x2F: 0x09, 0x30: 0x0B, 0x31: 0x2D,
	0x32: 0x2E, 0x33: 0x2B, 0x34: 0x2F, 0x35: 0x2C, // '/'
	0x36: 0x3C, // Right Shift
	0x38: 0x3A, // Left Alt / Option
	0x39: 0x31, // Space
	0x3A: 0x39, // Caps Lock
	0x3B: 0x7A, 0x3C: 0x78, 0x3D: 0x63, 0x3E: 0x76, 0x3F: 0x60, 0x40: 0x61,
	0x41: 0x62, 0x42: 0x64, 0x43: 0x65, 0x44: 0x6D, // F1-F10
	0x57: 0x67, 0x58: 0x6F, // F11 / F12（set-1 里为 0x57/0x58，与 F1-F10 不连续）
	0x47: 0x73, // Home
	0x48: 0x7E, // Up
	0x49: 0x74, // PageUp
	0x4B: 0x7B, // Left
	0x4D: 0x7C, // Right
	0x4F: 0x77, // End
	0x50: 0x7D, // Down
	0x51: 0x79, // PageDown
	0x52: 0x72, // Insert -> Help（macOS 无 Insert 键）
	0x53: 0x75, // Delete（ForwardDelete）
	0x5B: 0x37, // Left Win -> Command
	0x5C: 0x36, // Right Win -> RightCommand
	0x5D: 0x3D, // Menu -> RightOption
}

// macBackend 是进程级单例（与 Linux x11Backend 同理：首个会话探测成功后共享，
// Close 不关闭底层事件源，避免结束一个会话带走后续会话的注入能力）。
type macBackend struct {
	source uint64 // CGEventSourceRef（kCGEventSourceStateCombinedSessionState）
	w, h   int
	mu     sync.Mutex

	// lastX/lastY 记录最近一次鼠标位置：macOS 的鼠标按下/抬起事件必须携带坐标，
	// 若不续接上次位置而传 (0,0)，光标会被瞬移到左上角。前端在控制期间持续发 move，
	// 故这里总能拿到有效坐标；初始化为屏幕中心避免尚未 move 就点第一下时瞬移。
	lastX, lastY int
}

// probePlatform 探测本机是否能用 CoreGraphics 注入键鼠，并把“为什么不行”带回去。
func probePlatform() platformProbe {
	if err := loadCoreGraphics(); err != nil {
		return platformProbe{reason: err.Error()}
	}
	if !axIsProcessTrusted() {
		// 未授权：事件会被静默丢弃，必须引导用户去辅助功能白名单。
		openAccessibilitySettings()
		return platformProbe{reason: "macOS 要求「系统设置 → 隐私与安全性 → 辅助功能」中把本程序加入白名单，" +
			"否则键鼠不会作用到受助机（事件被系统静默丢弃）。已自动打开设置页；授权后请完全退出并重新打开本程序。"}
	}
	disp := cgMainDisplayID()
	w := int(cgDisplayPixelsWide(disp))
	h := int(cgDisplayPixelsHigh(disp))
	if w <= 0 || h <= 0 {
		return platformProbe{reason: "无法获取主屏尺寸（CGDisplayPixelsWide/High 返回无效值）"}
	}
	b := &macBackend{source: cgEventSourceCreate(kCGEventSourceStateCombinedSession), w: w, h: h}
	b.lastX, b.lastY = w/2, h/2
	return platformProbe{b: b}
}

// screenSize 主屏像素尺寸（与采集侧坐标系对齐）。
func (b *macBackend) screenSize() (int, int, bool) { return b.w, b.h, true }

func (b *macBackend) move(x, y int) error {
	b.mu.Lock()
	b.lastX, b.lastY = x, y
	b.mu.Unlock()
	ev := cgEventCreateMouseEvent(b.source, kCGEventMouseMoved, float64(x), float64(y), kCGMouseButtonLeft)
	if ev == 0 {
		return nil
	}
	cgEventPost(kCGHIDEventTap, ev)
	cfRelease(ev)
	return nil
}

func (b *macBackend) button(btn int, down bool) error {
	var et uint32
	switch btn {
	case 1: // 左
		if down {
			et = kCGEventLeftMouseDown
		} else {
			et = kCGEventLeftMouseUp
		}
	case 2: // 右
		if down {
			et = kCGEventRightMouseDown
		} else {
			et = kCGEventRightMouseUp
		}
	case 3: // 中
		if down {
			et = kCGEventOtherMouseDown
		} else {
			et = kCGEventOtherMouseUp
		}
	default:
		return nil // 未知按键：静默忽略
	}
	b.mu.Lock()
	x, y := b.lastX, b.lastY // 续接上次位置，避免按下时光标瞬移
	b.mu.Unlock()
	// CGMouseButton 索引：左=0 右=1 中=2（与本项目 1/2/3 约定差 1）。
	ev := cgEventCreateMouseEvent(b.source, et, float64(x), float64(y), uint32(btn-1))
	if ev == 0 {
		return nil
	}
	cgEventPost(kCGHIDEventTap, ev)
	cfRelease(ev)
	return nil
}

func (b *macBackend) wheel(delta int) error {
	if delta == 0 {
		return nil
	}
	// proto 约定：正=向上/向前，负=向下/向后。单次最多 3 档以免刷爆链路（与另两平台一致）。
	v := delta
	if v < -3 {
		v = -3
	} else if v > 3 {
		v = 3
	}
	// macOS 滚轮方向受系统“自然滚动”设置影响；若真机上方向反了，把 macWheelSign 取反即可。
	const macWheelSign = 1
	b.mu.Lock()
	defer b.mu.Unlock()
	ev := cgEventCreateScrollWheelEv(b.source, kCGScrollEventUnitLine, 1, int32(v*macWheelSign))
	if ev == 0 {
		return nil
	}
	cgEventPost(kCGHIDEventTap, ev)
	cfRelease(ev)
	return nil
}

func (b *macBackend) key(scan int, down, _ bool) error {
	kc, ok := macKeycode[scan]
	if !ok {
		return nil // 未收录的键：静默忽略
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ev := cgEventCreateKeyboardEvent(b.source, kc, down)
	if ev == 0 {
		return nil
	}
	cgEventPost(kCGHIDEventTap, ev)
	cfRelease(ev)
	return nil
}

// openAccessibilitySettings 打开“隐私与安全性 → 辅助功能”设置页，引导用户把本程序加入白名单。
func openAccessibilitySettings() {
	_ = exec.Command("open",
		"x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility").Start()
}
