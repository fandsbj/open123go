// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

// Package gktray 在 Linux(X11) 上提供一个原生系统托盘，复用 123recorder 的成熟方案：
// 用遗留的 GtkStatusIcon（XEmbed 系统托盘协议）实现，不依赖
// org.kde.StatusNotifierWatcher / StatusNotifierHost。
//
// 背景：gogpu/systray 只走 SNI(DBus)，在部分国产 OS / 精简桌面 / 虚拟机（如本项目的
// amd64 麒麟 VM）上面板未提供 SNI watcher 或渲染宿主，导致图标注册失败、托盘不显示。
// 而 GtkStatusIcon 走的是 X11 遗留的 XEmbed 协议，国产桌面（UKUI 等）托盘区普遍支持，
// 故 123recorder 在「SNI watcher 缺失」时正是靠它兜底才稳定显示。
//
// 实现通过 github.com/ebitengine/purego 在运行时动态加载 libgtk-3.so，零 CGO、
// 保留 CGO_ENABLED=0 交叉编译。amd64 上 GTK 已由 glaze(WebKitGTK) 载入进程，可直接复用；
// arm64 浏览器兜底模式下若系统装有 libgtk-3.so 亦可启用，否则返回错误由调用方回退浮窗。
package gktray

import (
	"fmt"
	"log"
	"os"

	"github.com/ebitengine/purego"
)

// Start 在 Linux(X11) 上用 GtkStatusIcon 提供原生托盘。
//
// 参数：
//   - icon：托盘图标 PNG 字节（建议 32x32 或 64x64）。
//   - showMain / openHostSettings / openOperator / quit：左键点击（showMain）与右键菜单子菜单回调。
//   - getAutoStart / setAutoStart：开机自启查询 / 设置回调（右键菜单「开机启动」勾选项用）。
//   - gtkLoopRunning：本进程是否已有 GTK 主循环在运行（amd64 经 glaze 嵌入 WebKitGTK 时为
//     true，此时本包不再起 gtk_main；arm64 浏览器兜底模式为 false，本包自行起 gtk_main）。
//
// 右键菜单分为两个子菜单：
//   - 本机受控端：openHostSettings（打开受助设置/共享窗口，role=host）；
//   - 操作员端：openOperator（打开独立操控窗口，role=viewer，连接管理选书签连受控端）。
//     与 SNI 路径的 buildTray 布局一致，避免两种托盘实现行为分叉。
//
// 返回错误表示无法使用 GtkStatusIcon（如 Wayland 会话、libgtk-3.so 缺失），调用方应回退
// 到浮窗托盘。
func Start(icon []byte, showMain, openHostSettings, openOperator, quit func(), getAutoStart func() bool, setAutoStart func(bool) error, gtkLoopRunning bool) error {
	if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland" {
		return fmt.Errorf("wayland 会话不支持 GtkStatusIcon(XEmbed)，回退浮窗")
	}
	debug := os.Getenv("123GO_TRAY_DEBUG") != ""

	gtk, err := purego.Dlopen("libgtk-3.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("加载 libgtk-3.so.0 失败(%w)，回退浮窗", err)
	}
	gobj, _ := purego.Dlopen("libgobject-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	gdkpb, _ := purego.Dlopen("libgdk_pixbuf-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)

	// 注册前先校验符号存在，缺失则 panic 后由 recover 转成错误，避免进程崩溃。
	register := func(fptr any, lib uintptr, name string) {
		if lib == 0 {
			panic("依赖库未加载: " + name)
		}
		if _, e := purego.Dlsym(lib, name); e != nil {
			panic(name + ": " + e.Error())
		}
		purego.RegisterLibFunc(fptr, lib, name)
	}

	if e := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("注册 GTK 函数失败: %v", r)
			}
		}()
		register(&gtkInitCheck, gtk, "gtk_init_check")
		register(&gtkStatusIconNew, gtk, "gtk_status_icon_new")
		register(&gtkStatusIconSetFromPixbuf, gtk, "gtk_status_icon_set_from_pixbuf")
		register(&gtkStatusIconSetTooltipText, gtk, "gtk_status_icon_set_tooltip_text")
		register(&gtkStatusIconSetVisible, gtk, "gtk_status_icon_set_visible")
		register(&gtkMenuNew, gtk, "gtk_menu_new")
		register(&gtkMenuItemNewWithLabel, gtk, "gtk_menu_item_new_with_label")
		register(&gtkCheckMenuItemNewWithLabel, gtk, "gtk_check_menu_item_new_with_label")
		register(&gtkCheckMenuItemSetActive, gtk, "gtk_check_menu_item_set_active")
		register(&gtkSeparatorMenuItemNew, gtk, "gtk_separator_menu_item_new")
		register(&gtkMenuShellAppend, gtk, "gtk_menu_shell_append")
		register(&gtkMenuItemSetSubmenu, gtk, "gtk_menu_item_set_submenu")
		register(&gtkWidgetShowAll, gtk, "gtk_widget_show_all")
		register(&gtkMenuPopup, gtk, "gtk_menu_popup")
		register(&gtkMain, gtk, "gtk_main")
		register(&gSignalConnectData, gobj, "g_signal_connect_data")
		register(&gdkPixbufNewFromFile, gdkpb, "gdk_pixbuf_new_from_file")
		register(&gObjectUnref, gobj, "g_object_unref")
		register(&gIdleAdd, gobj, "g_idle_add")
		return nil
	}(); e != nil {
		return e
	}

	// 初始化 GTK（若 glaze 已 init 则为幂等 no-op）。
	gtkInitCheck(0, 0)

	// 把所有 GTK 操作封送到 GTK 主线程执行（GTK 非线程安全）。
	cb := purego.NewCallback(func(_ uintptr) int32 {
		createTray(icon, showMain, openHostSettings, openOperator, quit, getAutoStart, setAutoStart)
		return 0 // G_SOURCE_REMOVE
	})
	gIdleAdd(cb, 0)

	if !gtkLoopRunning {
		go gtkMain()
	}
	if debug {
		log.Printf("[gktray] GtkStatusIcon 托盘已排队创建（gtkLoopRunning=%v）", gtkLoopRunning)
	}
	return nil
}

// createTray 在 GTK 主线程创建托盘图标与信号连接（由 g_idle_add 调度）。
func createTray(icon []byte, showMain, openHostSettings, openOperator, quit func(), getAutoStart func() bool, setAutoStart func(bool) error) {
	f, err := os.CreateTemp("", "123go-tray-*.png")
	if err != nil {
		log.Printf("[gktray] 写图标临时文件失败: %v", err)
		return
	}
	if _, err := f.Write(icon); err != nil {
		f.Close()
		return
	}
	f.Close()

	cs := cstr(f.Name())
	pb := gdkPixbufNewFromFile(cs, 0)
	_ = os.Remove(f.Name())
	if pb == 0 {
		log.Printf("[gktray] 加载托盘图标失败")
		return
	}

	iconHandle := gtkStatusIconNew()
	if iconHandle == 0 {
		gObjectUnref(pb)
		return
	}
	gtkStatusIconSetFromPixbuf(iconHandle, pb)
	gObjectUnref(pb) // StatusIcon 已拷贝像素数据，释放我们的引用

	gtkStatusIconSetTooltipText(iconHandle, cstr("open123go 运维助手"))
	gtkStatusIconSetVisible(iconHandle, 1)

	activate := purego.NewCallback(func(_, _ uintptr) {
		showMain()
	})
	gSignalConnectData(iconHandle, cstr("activate"), activate, 0, 0, 0)

	popup := purego.NewCallback(func(_ uintptr, button uint32, activateTime uint32, _ uintptr) {
		buildMenu(showMain, openHostSettings, openOperator, quit, getAutoStart, setAutoStart, button, activateTime)
	})
	gSignalConnectData(iconHandle, cstr("popup-menu"), popup, 0, 0, 0)
}

// buildMenu 在 GTK 主线程（右键回调内）构建并弹出托盘菜单。
// 布局：本机受控端(子菜单) / 操作员端(子菜单) / 分隔线 / 显示主界面 / 开机启动(勾选) / 分隔线 / 退出。
// 与 SNI 路径的 buildTray 保持一致。
func buildMenu(showMain, openHostSettings, openOperator, quit func(), getAutoStart func() bool, setAutoStart func(bool) error, button, activateTime uint32) {
	menu := gtkMenuNew()
	if menu == 0 {
		return
	}
	// 本机受控端子菜单
	if sub := addSubmenu(menu, "本机受控端"); sub != 0 {
		addItem(sub, "受助设置…", openHostSettings)
	}
	// 操作员端子菜单
	if sub := addSubmenu(menu, "操作员端"); sub != 0 {
		addItem(sub, "连接受控端…", openOperator)
	}
	addSeparator(menu)
	addItem(menu, "显示主界面", showMain)
	addCheckItem(menu, "开机启动", getAutoStart(), func(item uintptr) {
		want := !getAutoStart()
		if err := setAutoStart(want); err != nil {
			log.Printf("[tray] 设置开机启动失败: %v", err)
			gtkCheckMenuItemSetActive(item, boolint(getAutoStart())) // 回滚视觉勾选
			return
		}
		// 成功：GTK 已在激活时自动翻面至 want，这里再对齐一次（同值无副作用、不会递归）。
		gtkCheckMenuItemSetActive(item, boolint(want))
		log.Printf("[tray] 开机启动已%s", map[bool]string{true: "启用", false: "关闭"}[want])
	})
	addSeparator(menu)
	addItem(menu, "退出", quit)
	gtkWidgetShowAll(menu)
	// posFunc 传 0(NULL)：由 GTK 选用默认定位（通常跟随光标），免去取
	// gtk_status_icon_position_menu 函数地址的麻烦。
	gtkMenuPopup(menu, 0, 0, 0, 0, button, activateTime)
}

func addItem(menu uintptr, label string, action func()) {
	item := gtkMenuItemNewWithLabel(cstr(label))
	if item == 0 {
		return
	}
	gtkMenuShellAppend(menu, item)
	cb := purego.NewCallback(func(_, _ uintptr) { action() })
	gSignalConnectData(item, cstr("activate"), cb, 0, 0, 0)
}

// addSubmenu 在 parent 下新增一个带子菜单的菜单项，返回子菜单(GtkMenu)指针；
// 调用方继续往返回值里 addItem 即可。GTK 会在悬停父项时自动弹出子菜单。
func addSubmenu(parent uintptr, label string) uintptr {
	item := gtkMenuItemNewWithLabel(cstr(label))
	if item == 0 {
		return 0
	}
	sub := gtkMenuNew()
	if sub == 0 {
		return 0
	}
	gtkMenuShellAppend(parent, item)
	gtkMenuItemSetSubmenu(item, sub)
	return sub
}

// addCheckItem 添加带勾选状态的菜单项。onActivate 的入参为该项自身的 GtkWidget 指针，
// 便于失败时回滚勾选视觉。
func addCheckItem(menu uintptr, label string, checked bool, onActivate func(item uintptr)) {
	item := gtkCheckMenuItemNewWithLabel(cstr(label))
	if item == 0 {
		return
	}
	gtkCheckMenuItemSetActive(item, boolint(checked))
	gtkMenuShellAppend(menu, item)
	cb := purego.NewCallback(func(item, _ uintptr) { onActivate(item) })
	gSignalConnectData(item, cstr("activate"), cb, 0, 0, 0)
}

func addSeparator(menu uintptr) {
	sep := gtkSeparatorMenuItemNew()
	if sep == 0 {
		return
	}
	gtkMenuShellAppend(menu, sep)
}

func boolint(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

// cstr 把 Go 字符串转成以 NUL 结尾的 C 字符串指针（调用期间切片保活，GTK 内部会 g_strdup）。
func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

var (
	gtkInitCheck                func(argc int32, argv uintptr) int32
	gtkStatusIconNew            func() uintptr
	gtkStatusIconSetFromPixbuf  func(icon, pixbuf uintptr)
	gtkStatusIconSetTooltipText func(icon uintptr, text *byte)
	gtkStatusIconSetVisible     func(icon uintptr, visible int32)
	gtkMenuNew                  func() uintptr
	gtkMenuItemNewWithLabel     func(label *byte) uintptr
	gtkCheckMenuItemNewWithLabel func(label *byte) uintptr
	gtkCheckMenuItemSetActive   func(item uintptr, active int32)
	gtkSeparatorMenuItemNew     func() uintptr
	gtkMenuItemSetSubmenu       func(item, submenu uintptr)
	gtkMenuShellAppend          func(shell, child uintptr)
	gtkWidgetShowAll            func(widget uintptr)
	gtkMenuPopup                func(menu, parentShell, parentItem, posFunc, posData uintptr, button uint32, activateTime uint32)
	gtkMain                     func()
	gSignalConnectData          func(instance uintptr, detailedSignal *byte, cHandler, data, destroyData uintptr, flags int32)
	gdkPixbufNewFromFile        func(filename *byte, gerr uintptr) uintptr
	gObjectUnref                func(obj uintptr)
	gIdleAdd                    func(fn, data uintptr) uint
)
