// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package inject 把操作员的键鼠事件注入本机操作系统。
//
// 为什么需要自建：移除 VNC/RDP 隧道后，rdcli 必须自己把“操作员 → 受助机”的输入落到
// 真实桌面，否则操作员只能看画面不能操作。输入通道在会话里是独立的单帧消息，
// 不排队等画面，这正是“流畅优先”里“保证鼠标键盘指令响应速度”的落地部分。
//
// 平台能力（如实上报，不静默失败）：
//   - Windows：user32!SendInput，绝对坐标鼠标 + PS/2 扫描码键盘，功能完整。
//   - Linux：X11 XTEST 扩展（xgb 纯 Go），Xorg 会话功能完整；Wayland 会话下仅当
//     存在 XWayland（DISPLAY 可用）时部分生效，纯 Wayland 则明确不支持。
//   - macOS：CoreGraphics CGEventPost（经 purego 零 CGO 调用），需在「系统设置 →
//     隐私与安全性 → 辅助功能」授权，否则事件被系统静默丢弃。
//
// 探测结果连同**不可用原因**一起暴露（Reason/Note），UI 据此告诉用户“为什么不能”
// 以及“怎么办”，而不是丢一句“不支持”让人对着画面干点没反应。
//
// 坐标约定：操作员传来的 X/Y 是**采集画面的像素坐标**（画布按整屏尺寸渲染）。
// 采集尺寸在多数平台等于桌面尺寸，但为了在“采集被缩放 / DPI 虚拟化”时不偏移，
// 会话启动时会通过 SetReference 告知采集尺寸，再由 screenSizer 换算成桌面像素。
package inject

import (
	"errors"
	"sync"

	"open123go/internal/rdcli/proto"
)

// ErrUnsupported 当前平台未实现（或环境不满足）键鼠注入。
var ErrUnsupported = errors.New("当前平台未实现键鼠注入")

// backend 平台实现；platformProbe 返回的 b 为 nil 表示该平台不支持。
type backend interface {
	move(x, y int) error
	button(btn int, down bool) error
	wheel(delta int) error
	key(scan int, down, extended bool) error
}

// screenSizer 由能自报“桌面像素尺寸”的后端实现，用于把操作员坐标系换算到桌面坐标系。
type screenSizer interface {
	screenSize() (w, h int, ok bool)
}

// platformProbe 平台探测结果。
type platformProbe struct {
	b      backend
	reason string // 不可用时的原因（可用时为空）
	note   string // 可用但有前提时的提醒（如 Wayland 下仅 XWayland 生效）
}

// 探测只做一次：Linux 下探测意味着真的去连一次 X server，不该每次调用都建连接。
var (
	probeOnce sync.Once
	probeRes  platformProbe
)

func probe() platformProbe {
	probeOnce.Do(func() { probeRes = probePlatform() })
	return probeRes
}

// New 创建注入器（当前平台不支持时内部 backend 为 nil，Handle 返回 ErrUnsupported）。
func New() *Injector { return &Injector{b: probe().b, allowKB: true, allowMouse: true} }

// Supported 当前平台是否支持键鼠注入。
func Supported() bool { return probe().b != nil }

// Reason 返回“为什么不可用”（可用时为空串）。UI 应原样展示给用户。
func Reason() string { return probe().reason }

// Note 返回可用时的前提提醒（如 Wayland 会话经 XWayland 注入的适用范围）。
func Note() string { return probe().note }

// Injector 键鼠注入器。并发安全；Close 后所有事件变为静默丢弃。
type Injector struct {
	mu     sync.Mutex
	closed bool
	b      backend

	// refW/refH 为操作员坐标系（采集画面）尺寸；0 表示未知，此时不做换算。
	refW, refH int

	// pressedKeys / pressedButtons 记录当前逻辑按下的键与鼠标键（会话结束时要补发释放）。
	//
	// 为什么必须记：链路断开往往发生在按键按到一半时——keydown 送达了、keyup 却
	// 永远不会再来（网络掉线、操作员直接关窗口、WS 恰在两次事件之间断开）。
	// X server / Windows 会把这些键永久保持在"按下"状态，修饰键（Ctrl/Shift/Win）
	// 尤其致命：之后用户敲任何键都被组合成快捷键，桌面表现为"键盘失灵"。
	// 会话收尾时统一补发 release（见 ReleaseAll）。
	pressedKeys    map[int]bool
	pressedButtons map[int]bool

	// allowKB / allowMouse 受助机侧的键鼠开关（UI 勾选项，默认都开）。
	// 关闭只拦截**按下 / 移动 / 滚轮**；释放（up）不受开关限制——否则
	// "按下→取消勾选→松开"会让受助机的键永久卡在按下状态（防卡键）。
	allowKB    bool
	allowMouse bool
}

// SetInputAllow 设置受助机侧的键/鼠开关（UI 勾选项；默认两者都允许）。
// 并发安全；随时可调，对已注入的按下状态无影响（释放照常补发）。
func (in *Injector) SetInputAllow(keyboard, mouse bool) {
	in.mu.Lock()
	in.allowKB, in.allowMouse = keyboard, mouse
	in.mu.Unlock()
}

// SetReference 记录采集画面尺寸（操作员坐标系的宽高）。
//
// 采集尺寸通常等于桌面尺寸，但 DPI 虚拟化 / 采集被降采样时会不等，
// 不换算就会出现“鼠标只在半屏内游走”这类偏移。
func (in *Injector) SetReference(w, h int) {
	in.mu.Lock()
	in.refW, in.refH = w, h
	in.mu.Unlock()
}

// Handle 处理一个输入事件。不支持的事件类型返回 nil（静默忽略，不影响会话）。
func (in *Injector) Handle(e *proto.Input) error {
	if e == nil {
		return nil
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return nil
	}
	if in.b == nil {
		return ErrUnsupported
	}
	switch e.Kind {
	case proto.InputMove:
		if !in.allowMouse {
			return nil
		}
		x, y := in.toDesktop(int(e.X), int(e.Y))
		return in.b.move(x, y)
	case proto.InputDown:
		if !in.allowMouse {
			return nil
		}
		btn := int(e.Buttons)
		if in.pressedButtons == nil {
			in.pressedButtons = map[int]bool{}
		}
		in.pressedButtons[btn] = true
		return in.b.button(btn, true)
	case proto.InputUp:
		btn := int(e.Buttons)
		_, wasPressed := in.pressedButtons[btn]
		if in.pressedButtons != nil {
			delete(in.pressedButtons, btn)
		}
		// 释放不受鼠标开关限制：操作员在勾选关闭前按下的键必须能被松开，
		// 否则"按下→取消勾选→松开"会让受助机的鼠标键永久卡在按下状态。
		// 没在我们这记录过按下、且开关关闭时才丢弃（避免误放本机用户正按的键）。
		if !wasPressed && !in.allowMouse {
			return nil
		}
		return in.b.button(btn, false)
	case proto.InputWheel:
		// 滚轮增量复用 Key 字段（带符号），见 proto.Input 注释。
		if !in.allowMouse {
			return nil
		}
		return in.b.wheel(int(int32(e.Key)))
	case proto.InputKey:
		sc := int(e.Key)
		_, wasPressed := in.pressedKeys[sc]
		if e.Down && !in.allowKB {
			return nil
		}
		if e.Down {
			if in.pressedKeys == nil {
				in.pressedKeys = map[int]bool{}
			}
			in.pressedKeys[sc] = true
		} else if in.pressedKeys != nil {
			delete(in.pressedKeys, sc)
		}
		// 同上：释放不受键盘开关限制，防卡键。
		if !e.Down && !wasPressed && !in.allowKB {
			return nil
		}
		return in.b.key(sc, e.Down, extendedScan(sc))
	case proto.InputReleaseAll:
		// 卡键急救：操作员在画面上按下的修饰键（Ctrl/Shift/Win），其 keyup 可能落在
		// 对话框输入框里被前端吞掉——修饰键一卡，受助机本机键盘敲什么都像快捷键，
		// 表现为“键盘坏了”。前端在失焦/切到输入框/断开时发本事件，补发所有按下中的释放。
		// 注意：必须调用「已持锁」版本——Handle 已持有 in.mu，而 ReleaseAll 会再次
		// Lock；sync.Mutex 不可重入，直接调 ReleaseAll 会永久死锁，此后所有键鼠
		// 事件全部阻塞在锁上（画面照常、键鼠全失效）。前端恰恰在**切换窗口失焦**
		// 时发本事件，因此该死锁的触发条件就是“切几次窗口键鼠就坏了”。
		in.releaseAllLocked()
		return nil
	}
	return nil
}

// ReleaseAll 补发所有仍处于按下状态的键/鼠标键的释放事件。
//
// 会话异常结束（链路掉线、操作员直接关窗口、页面 pagehide）时，keyup 事件
// 永远不会再到达；不补发释放，受助机的键盘就"卡"在按下状态——修饰键一卡，
// 整个键盘看起来就是坏的。会话正常收尾与异常收尾都应调用本方法。
// 注入器保持可用（释放不是关闭），随后的会话可继续复用。
func (in *Injector) ReleaseAll() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.releaseAllLocked()
}

// releaseAllLocked 是 ReleaseAll 的「调用方已持有 in.mu」版本。
// 单独拆出是因为 Handle 与 ReleaseAll 都要抢同一把锁，而 Handle 内部
// 处理 InputReleaseAll 时锁已在手——直接复用公开方法会自死锁。
func (in *Injector) releaseAllLocked() {
	if in.closed || in.b == nil {
		return
	}
	for sc := range in.pressedKeys {
		_ = in.b.key(sc, false, extendedScan(sc))
	}
	in.pressedKeys = nil
	for btn := range in.pressedButtons {
		_ = in.b.button(btn, false)
	}
	in.pressedButtons = nil
}

// Close 关闭注入器（停止响应后续事件）。关闭前补发所有按下中的键的释放，
// 避免把"按到一半"的键永远留在受助机桌面上。
func (in *Injector) Close() error {
	in.ReleaseAll()
	in.mu.Lock()
	in.closed = true
	in.mu.Unlock()
	return nil
}

// toDesktop 把操作员坐标（采集画面像素）换算为桌面像素。调用方须已持有 in.mu。
func (in *Injector) toDesktop(x, y int) (int, int) {
	if in.refW <= 0 || in.refH <= 0 {
		return x, y
	}
	s, ok := in.b.(screenSizer)
	if !ok {
		return x, y
	}
	sw, sh, ok := s.screenSize()
	if !ok || sw <= 0 || sh <= 0 || (sw == in.refW && sh == in.refH) {
		return x, y
	}
	return x * sw / in.refW, y * sh / in.refH
}

// extendedScans 扩展键表：键 = PS/2 set-1 扫描码，值 = 该键在 X11(Xorg/evdev) 下的 keycode。
//
// 一张表承担两个平台的职责，刻意不拆成两份，避免两边漂移：
//   - Windows：只需判断“是不是扩展键”（决定是否补 KEYEVENTF_EXTENDEDKEY），忽略值；
//   - Linux：evdev 对带 E0 前缀的键另有一套编号，不能像主键区那样简单地 +8，故需要值。
//
// 取舍：**只收录前端会上报、且不会二义冲突的键**。set-1 里 0x1c(Enter/小键盘回车)、
// 0x1d(左/右 Ctrl)、0x38(左/右 Alt)、0x35(主区 `/` 与小键盘 `/`) 都被两个键共用，
// 而前端把它们归一成同一个扫描码——若这里当成扩展键，主 Enter / Ctrl / Alt / `/`
// 会直接失灵（0x35 曾因此在 Windows 上把 `/` 打成小键盘除号，已修正）。
// 宁可让极少数“小键盘回车 / 右 Ctrl / 右 Alt / 小键盘除号”退化成主键位，
// 也不能让主键位失灵。
var extendedScans = map[int]byte{
	0x47: 110, // Home
	0x48: 111, // ↑
	0x49: 112, // PgUp
	0x4b: 113, // ←
	0x4d: 114, // →
	0x4f: 115, // End
	0x50: 116, // ↓
	0x51: 117, // PgDn
	0x52: 118, // Insert
	0x53: 119, // Delete
	0x5b: 133, // 左 Win / Super
	0x5c: 134, // 右 Win / Super
}

// extendedScan 判断 PS/2 set-1 扫描码是否属于“扩展键”（E0 前缀）。
//
// 前端统一按 set-1 扫描码上报（e.code → 扫描码），扩展键在 Windows 上必须补
// KEYEVENTF_EXTENDEDKEY，否则方向键/Delete/Win 键会被当成小键盘数字键。
func extendedScan(scan int) bool {
	_, ok := extendedScans[scan]
	return ok
}

// xKeycode 把 PS/2 set-1 扫描码映射为 X11 keycode（Linux 用）。
//
// 依据：X11 在 evdev 驱动下 keycode = evdev 键码 + 8，而 evdev 键码对主键区
// 恰好等于 set-1 扫描码，因此主键区可直接 +8；扩展键走 extendedScans 的 X11 值。
func xKeycode(scan int) (byte, bool) {
	if scan <= 0 || scan > 0xff {
		return 0, false
	}
	if kc, ok := extendedScans[scan]; ok {
		return kc, true
	}
	kc := scan + 8
	if kc > 0xff {
		return 0, false
	}
	return byte(kc), true
}
