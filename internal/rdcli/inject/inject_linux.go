// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

package inject

import (
	"fmt"
	"os"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Linux 键鼠注入：X11 XTEST 扩展。
//
// 为什么走 XTEST：它是 X11 里唯一“服务端代为合成输入”的正规通道 —— 合成事件与真实
// 输入走同一条事件队列，合成器/窗口管理器分不出来，因此点击、拖拽、组合键都能正常
// 落到被控桌面；而直接给某个窗口投递 XSendEvent 会被绝大多数程序忽略（这是安全设计）。
// 整个实现只依赖 github.com/jezek/xgb（已因剪贴板引入），保持零 CGO。
//
// 为什么不用 /dev/uinput：那是最底层的方案，但需要 root 或 udev 规则，且会新建一个
// 真实输入设备，对用户系统的侵入性远大于 XTEST。
//
// Wayland 的现实：XTest 只能驱动 X server。纯 Wayland 会话里根本没有 X server，
// 此时如实报不支持；有 XWayland 时（DISPLAY 存在）能驱动 XWayland 应用，但原生
// Wayland 窗口收不到 —— 这个边界必须让用户知道，所以 probe 时会给 Note。
//
// X11 core 事件类型码（X11 protocol 定义，xtest 包未导出这几个常量）。
const (
	xKeyPress      = 2
	xKeyRelease    = 3
	xButtonPress   = 4
	xButtonRelease = 5
	xMotionNotify  = 6
)

// X11 的滚轮按键号：4=上 5=下（6/7 为水平，本实现暂不用）。
const (
	xWheelUp   = 4
	xWheelDown = 5
)

// x11Backend 是**进程级单例**（probe 只成功连接一次，所有 Injector 共享它）。
// 因此 Injector.Close 不会关闭这里的 X 连接 —— 否则第一个会话结束就把后续会话的
// 注入能力一起带走了。X 连接随进程退出由内核回收。
type x11Backend struct {
	conn *xgb.Conn
	root xproto.Window
	w, h int

	// mu 保护一次“事件序列”（如滚轮 press+release）的完整性。xgb 自身对并发请求
	// 是安全的（内部走 channel），但合成输入讲究顺序，加锁更稳。
	mu sync.Mutex
}

// probePlatform 探测本机是否能用 XTEST 注入键鼠，并把“为什么不行”带回去。
func probePlatform() platformProbe {
	disp := os.Getenv("DISPLAY")
	// XDG_SESSION_TYPE 在多数发行版上由 display manager 设置；WAYLAND_DISPLAY 是
	// 兼容性更好的判据（Wayland compositor 一定会设）。
	wayland := os.Getenv("XDG_SESSION_TYPE") == "wayland" || os.Getenv("WAYLAND_DISPLAY") != ""

	if disp == "" {
		if wayland {
			return platformProbe{reason: "当前是纯 Wayland 会话（DISPLAY 未设置）：Wayland 出于安全设计不允许普通程序直接注入键鼠。" +
				"解决办法：登录界面点齿轮图标改选 “Ubuntu on Xorg” / “GNOME on Xorg” 等 X11 会话后重新登录。"}
		}
		return platformProbe{reason: "未检测到 X11 显示（DISPLAY 未设置）：请在已登录图形桌面的会话里运行本程序；" +
			"若通过 ssh/容器远程运行，需要把宿主机的 X11 转发进来。"}
	}

	b, err := dialX11()
	if err != nil {
		return platformProbe{reason: err.Error()}
	}
	p := platformProbe{b: b}
	if wayland {
		p.note = "检测到 Wayland 会话：正通过 XWayland 注入，对 XWayland 应用（多数 X11 程序）有效，" +
			"但对原生 Wayland 窗口（部分新版 GTK/Qt 程序）无效。想要完整支持请改用 Xorg 会话。"
	}
	return p
}

// dialX11 连接 DISPLAY 指向的 X server 并初始化 XTEST。
//
// xgb 会自行处理 MIT-MAGIC-COOKIE-1 认证（$XAUTHORITY / ~/.Xauthority），无需额外代码；
// 但**不会**自动转发 ssh 的 X11 通道，远程场景需要用户自己把 DISPLAY 指到转发端口。
func dialX11() (*x11Backend, error) {
	disp := os.Getenv("DISPLAY")
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, fmt.Errorf("连接 X server 失败（DISPLAY=%s）：%v", disp, err)
	}
	// 顺序很重要：xtest.Init 必须先于任何 FakeInput，否则请求内部会 panic。
	if err := xtest.Init(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("X server 未启用 XTEST 扩展（%v）：无法注入键鼠。"+
			"可安装 x11-utils 后执行 xdpyinfo | grep XTEST 确认", err)
	}
	setup := xproto.Setup(conn)
	if setup == nil {
		conn.Close()
		return nil, fmt.Errorf("X server 未返回 setup 信息（DISPLAY=%s）", disp)
	}
	sc := setup.DefaultScreen(conn)
	if sc == nil {
		conn.Close()
		return nil, fmt.Errorf("X server 未返回屏幕信息（DISPLAY=%s）", disp)
	}
	w, h := int(sc.WidthInPixels), int(sc.HeightInPixels)
	if w <= 0 || h <= 0 {
		conn.Close()
		return nil, fmt.Errorf("X server 屏幕尺寸无效（%dx%d）", w, h)
	}
	return &x11Backend{conn: conn, root: sc.Root, w: w, h: h}, nil
}

// screenSize 桌面像素尺寸（root window 尺寸，与 X11 采集器一致）。
func (b *x11Backend) screenSize() (int, int, bool) { return b.w, b.h, true }

func (b *x11Backend) move(x, y int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	px := x
	if px < 0 {
		px = 0
	} else if px > b.w-1 {
		px = b.w - 1
	}
	py := y
	if py < 0 {
		py = 0
	} else if py > b.h-1 {
		py = b.h - 1
	}
	// 绝对移动：type=MotionNotify，detail 是 screen number（libXtst 的约定），
	// root 传 root window，坐标为 root 坐标系下的绝对值。
	return b.fakeLocked(xMotionNotify, 0, b.root, int16(px), int16(py))
}

func (b *x11Backend) button(btn int, down bool) error {
	// 线上约定：1=左 2=右 3=中（与 Windows 后端一致）；
	// X11 的按钮编号是 1=左 2=中 3=右，故 2/3 需对调。
	var code int
	switch btn {
	case 1:
		code = 1
	case 2:
		code = 3
	case 3:
		code = 2
	default:
		return nil // 未知按键：静默忽略
	}
	typ := byte(xButtonPress)
	if !down {
		typ = xButtonRelease
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeLocked(typ, byte(code), 0, 0, 0)
}

func (b *x11Backend) wheel(delta int) error {
	if delta == 0 {
		return nil
	}
	btn := byte(xWheelDown)
	if delta < 0 {
		btn = xWheelUp
	}
	n := delta
	if n < 0 {
		n = -n
	}
	if n > 3 {
		n = 3 // 与前端一致：单次事件最多 3 档，避免长按滚轮把链路刷满
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := 0; i < n; i++ {
		if err := b.fakeLocked(xButtonPress, btn, 0, 0, 0); err != nil {
			return err
		}
		if err := b.fakeLocked(xButtonRelease, btn, 0, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func (b *x11Backend) key(scan int, down, extended bool) error {
	kc, ok := xKeycode(scan)
	if !ok {
		return nil
	}
	typ := byte(xKeyPress)
	if !down {
		typ = xKeyRelease
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fakeLocked(typ, kc, 0, 0, 0)
}

// fakeLocked 提交一条 FakeInput 请求。调用方须已持有 b.mu。
//
// 关于“要不要 Flush”：xgb 的 NewRequest 会**阻塞到请求真正写进 socket** 才返回，
// 所以这里无需额外的 Flush/Sync —— 函数返回即代表事件已交给 X server。
func (b *x11Backend) fakeLocked(typ, detail byte, root xproto.Window, rx, ry int16) error {
	xtest.FakeInput(b.conn, typ, detail, xproto.TimeCurrentTime, root, rx, ry, 0)
	return nil
}
