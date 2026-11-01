// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

// Package sniwatch 提供一个极简的 StatusNotifierWatcher（SNI watcher）兜底实现。
//
// 背景：gogpu/systray 在 Linux 上只走 org.kde.StatusNotifierWatcher 这个 D-Bus 服务来
// 登记托盘图标，没有 XEmbed 回退。某些国产 OS / 精简桌面 / 虚拟机环境（如部分麒麟 VM）
// 的面板并未提供该 watcher，于是图标注册失败、托盘不显示，仅打印一条
// "initial watcher registration failed ... was not provided by any .service files" 警告。
//
// 本包在应用启动时尝试在会话总线上占有 org.kde.StatusNotifierWatcher：
//   - 若系统已有 watcher（总线名已被占用）→ 直接退出，不做任何事，由系统 watcher 托管；
//   - 若系统没有 → 本进程接管该总线名，实现标准 SNI watcher 协议
//     （RegisterStatusNotifierItem / RegisterStatusNotifierHost / 两个 signal），
//     把本进程的 SNI 图标「登记」给桌面面板。gogpu/systray 自带 watchWatcherRestart，
//     watcher 出现后会自动重新注册，因此只需保证该总线名被我们占住即可。
package sniwatch

import (
	"fmt"
	"log"
	"os"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

const (
	watcherIface = "org.kde.StatusNotifierWatcher"
	watcherPath  = dbus.ObjectPath("/StatusNotifierWatcher")
)

// watcher 是最小 SNI watcher 实现：仅作「登记 + 转发」用，不代理图标数据本身。
// 面板（host）通过 RegisterStatusNotifierHost 登记自己；SNI 图标（gogpu/systray）
// 通过 RegisterStatusNotifierItem 登记自己的总线名；watcher 把新图标以
// StatusNotifierItemRegistered 信号广播给所有已登记宿主，宿主再去直连图标的总线名读取
// 图标/菜单（图标对象由 gogpu/systray 自身导出，与 watcher 分属不同连接，互不干扰）。
type watcher struct {
	conn  *dbus.Conn
	props *prop.Properties

	mu    sync.Mutex
	hosts []string // 已登记的宿主（桌面面板）服务名
	items []string // 已登记的图标（SNI）总线名
}

// Start 尝试占有 org.kde.StatusNotifierWatcher 并启用内置兜底。
//   - active=true：本进程已接管 watcher（系统未提供），托盘将由本进程登记；
//   - active=false：系统已存在 watcher（或别的实例已占），无需兜底；
//   - err!=nil：尝试过程出错（如会话总线不可用），调用方应视作非致命，继续走原有逻辑。
//
// 注意：Start 必须在 gogpu/systray 的 systray.Run() 之前调用，且是同步的——
// 返回时总线名要么已被本进程占有、要么已确认被占用。
func Start() (active bool, err error) {
	debug := os.Getenv("123GO_SNI_DEBUG") != ""
	if debug {
		log.Println("[sniwatch] 尝试占有", watcherIface, "...")
	}

	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return false, fmt.Errorf("连接会话总线失败: %w", err)
	}

	w := &watcher{conn: conn}

	// 1) 先导出对象（方法 + 属性 + introspection），确保对外宣告占有前已就绪。
	if e := conn.Export(w, watcherPath, watcherIface); e != nil {
		conn.Close()
		return false, fmt.Errorf("导出 watcher 对象失败: %w", e)
	}

	props, e := prop.Export(conn, watcherPath, prop.Map{
		watcherIface: {
			"IsStatusNotifierHostRegistered": {
				Value:    false,
				Writable: false,
				Emit:     prop.EmitTrue,
				Callback: nil,
			},
			"ProtocolVersion": {
				Value:    int32(0),
				Writable: false,
				Emit:     prop.EmitConst,
				Callback: nil,
			},
		},
	})
	if e != nil {
		conn.Close()
		return false, fmt.Errorf("导出 watcher 属性失败: %w", e)
	}
	w.props = props

	intro := introspect.NewIntrospectable(&introspect.Node{
		Name: string(watcherPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{
				Name: watcherIface,
				Methods: []introspect.Method{
					{Name: "RegisterStatusNotifierItem", Args: []introspect.Arg{
						{Name: "service", Type: "s", Direction: "in"},
					}},
					{Name: "RegisterStatusNotifierHost", Args: []introspect.Arg{
						{Name: "service", Type: "s", Direction: "in"},
					}},
				},
				Signals: []introspect.Signal{
					{Name: "StatusNotifierItemRegistered", Args: []introspect.Arg{
						{Name: "service", Type: "s"},
					}},
					{Name: "StatusNotifierItemUnregistered", Args: []introspect.Arg{
						{Name: "service", Type: "s"},
					}},
				},
				Properties: props.Introspection(watcherIface),
			},
		},
	})
	if e := conn.Export(intro, watcherPath, "org.freedesktop.DBus.Introspectable"); e != nil {
		conn.Close()
		return false, fmt.Errorf("导出 watcher introspection 失败: %w", e)
	}

	// 2) 再请求总线名（DoNotQueue：若已被占用则直接返回，不排队等待）。
	reply, e := conn.RequestName(watcherIface, dbus.NameFlagDoNotQueue)
	if e != nil {
		conn.Close()
		return false, fmt.Errorf("请求总线名失败: %w", e)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		// 系统已有 watcher（或同一总线上的其他实例已占），不兜底。
		conn.Close()
		if debug {
			log.Printf("[sniwatch] 总线名已被占用(reply=%d)，系统 watcher 存在，无需兜底", reply)
		}
		return false, nil
	}

	// 3) 兜底生效：后台持续服务直到进程退出。
	go w.serve()
	if debug {
		log.Println("[sniwatch] 已接管 StatusNotifierWatcher（系统未提供），托盘图标将由本进程登记")
	} else {
		log.Println("[sniwatch] 系统未提供 StatusNotifierWatcher，已启用内置托盘兜底")
	}
	return true, nil
}

// serve 维持 watcher 连接存活（godbus 在自己的 goroutine 分发方法调用）。
func (w *watcher) serve() {
	select {}
}

// WatcherOnBus 探测会话总线上是否已存在 SNI watcher（桌面面板提供的宿主登记服务）。
// 同时检查 org.kde.StatusNotifierWatcher 与 com.canonical.StatusNotifierWatcher
// （UKUI/Unity 系桌面常用后者），任一存在即视为「SNI 托盘可用」。
//
// 返回值用于决定托盘策略（与 123recorder 一致）：
//   - true  → 用纯 SNI 托盘（gogpu/systray）；
//   - false → SNI watcher 缺失，需回退到 GtkStatusIcon(XEmbed) 或浮窗。
func WatcherOnBus() bool {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return false
	}
	defer conn.Close()
	for _, name := range []string{watcherIface, "com.canonical.StatusNotifierWatcher"} {
		var owned uint32
		// NameHasOwner 返回 1 表示总线名已被某服务占有。
		if e := conn.Object("org.freedesktop.DBus", "/org/freedesktop/DBus").
			Call("org.freedesktop.DBus.NameHasOwner", 0, name).Store(&owned); e == nil && owned == 1 {
			return true
		}
	}
	return false
}

// RegisterStatusNotifierItem 由本进程的 SNI 图标（gogpu/systray）调用，登记图标总线名。
func (w *watcher) RegisterStatusNotifierItem(service string) *dbus.Error {
	if service == "" {
		return nil
	}
	w.mu.Lock()
	for _, it := range w.items {
		if it == service {
			w.mu.Unlock()
			return nil
		}
	}
	w.items = append(w.items, service)
	hosts := append([]string(nil), w.hosts...)
	w.mu.Unlock()

	for range hosts {
		_ = w.conn.Emit(watcherPath, watcherIface+".StatusNotifierItemRegistered", service)
	}
	return nil
}

// RegisterStatusNotifierHost 由桌面面板调用，登记自己为宿主；并把已存在的图标补发给它，
// 否则晚于图标启动的面板看不到之前登记的图标。
func (w *watcher) RegisterStatusNotifierHost(service string) *dbus.Error {
	if service == "" {
		return nil
	}
	w.mu.Lock()
	for _, h := range w.hosts {
		if h == service {
			w.mu.Unlock()
			return nil
		}
	}
	w.hosts = append(w.hosts, service)
	items := append([]string(nil), w.items...)
	w.mu.Unlock()

	// 标记「已有宿主」属性变化。
	if w.props != nil {
		w.props.SetMust(watcherIface, "IsStatusNotifierHostRegistered", true)
	}
	// 把已有图标逐个告知新宿主。
	for _, it := range items {
		_ = w.conn.Emit(watcherPath, watcherIface+".StatusNotifierItemRegistered", it)
	}
	return nil
}
