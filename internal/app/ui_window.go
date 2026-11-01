// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"open123go/internal/config"
)

// ---- 独立窗口：把「远程协助」从主界面的一个页签搬到自己的窗口里 ----
//
// 为什么值得单独开一个窗口：
//  1. 远程协助是要长时间盯着的画面，主界面里它只是一个页签，
//     一切到「运维终端」就被盖住，画面还得继续解码，白耗 CPU；
//  2. 独立窗口可以单独最大化/拖到副屏/用系统窗口管理器缩放，
//     受助机屏幕多大就能看多大，不受主界面布局限制；
//  3. 操作员常常一边看画面一边在主界面查资料，两个窗口并列才是真实用法。
//
// Go 侧只负责"开一个原生窗口并导航到指定页面"，页面内部仍然是同一个
// 本地 HTTP 服务——因此会话、连接、剪贴板全部与主界面共享，不需要重新登录或重连。

// WindowSpec 打开独立窗口的请求。
type WindowSpec struct {
	Page       string `json:"page"`       // 站内路径，如 /remote.html
	Title      string `json:"title"`      // 窗口标题
	Width      int    `json:"width"`      // 0 = 用上次的尺寸
	Height     int    `json:"height"`     // 0 = 用上次的尺寸
	Fullscreen bool   `json:"fullscreen"` // 打开即原生全屏（远程协助独立窗口默认 true）
}

// WindowOpener 打开独立窗口的实现（由 main 注入：glaze 需要独占 OS 线程，
// 不能在 HTTP 协程里直接创建）。返回 error 时前端会收到明确的原因。
type WindowOpener func(spec WindowSpec) error

// uiWindowState 独立窗口的尺寸记忆。
type uiWindowState struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// windowStatePath 窗口尺寸落盘位置。
//
// 刻意**不**用浏览器的 localStorage：独立窗口跑在另一个本地端口上，
// 与主界面不是同源，localStorage 不共享——用户每次开窗口都得重新拖一遍尺寸。
func windowStatePath() string { return filepath.Join(config.Dir(), "ui_window.json") }

// windowMu 保护 opener 与尺寸文件的读写。
var (
	windowMu     sync.Mutex
	windowOpener WindowOpener
	windowCloser WindowCloser
)

// SetWindowOpener 注入打开独立窗口的实现（main 在启动时调用）。
func (a *App) SetWindowOpener(f WindowOpener) {
	windowMu.Lock()
	windowOpener = f
	windowMu.Unlock()
}

// WindowCloser 关闭指定独立窗口（main 实现：结束那条窗口的消息循环）。
type WindowCloser func(id uint64) error

// SetWindowCloser 注入关闭独立窗口的实现。
func (a *App) SetWindowCloser(f WindowCloser) {
	windowMu.Lock()
	windowCloser = f
	windowMu.Unlock()
}

// WindowFullscreenFunc 把指定独立窗口切换为原生无边框全屏/还原。
// main 实现：Windows 直接动 HWND，Linux 交给页面浏览器（WebKitGTK 会
// 自动把元素全屏作用到顶层 GtkWindow）。返回 error 时前端回退浏览器全屏。
type WindowFullscreenFunc func(id uint64, on bool) error

// SetWindowFullscreen 注入原生全屏切换的实现。
func (a *App) SetWindowFullscreen(f WindowFullscreenFunc) {
	windowMu.Lock()
	windowFullscreen = f
	windowMu.Unlock()
}

// windowFullscreen 原生全屏切换实现（main 注入；nil = 当前平台不支持）。
var windowFullscreen WindowFullscreenFunc

// WindowTitleFunc 更新指定独立窗口的原生标题（按 /api/window/open 返回的窗口 ID）。
// 用途：操作员独立窗口连接成功后，把受控端机器码写进标题栏（一眼分清控的是哪台机器）。
type WindowTitleFunc func(id uint64, title string) error

// windowTitle 标题更新实现（main 注入；nil = 当前平台不支持）。
var windowTitle WindowTitleFunc

// SetWindowTitleFunc 注入独立窗口标题更新实现。
func (a *App) SetWindowTitleFunc(f WindowTitleFunc) {
	windowMu.Lock()
	windowTitle = f
	windowMu.Unlock()
}

// TrayController 托盘兜底（系统无可用托盘时由应用内浮窗代替）的控制回调。
// main 在启动时注入：ShowMain 对应「显示主界面」，Quit 对应「退出程序」。
type TrayController struct {
	ShowMain func()
	Quit     func()
}

var (
	trayMu         sync.Mutex
	trayController *TrayController
)

// SetTrayController 注入托盘控制回调（main 在启动时调用）。
func (a *App) SetTrayController(c *TrayController) {
	trayMu.Lock()
	trayController = c
	trayMu.Unlock()
}

// handleTrayShow POST /api/tray/show —— 浮窗托盘「显示主界面」按钮。
func (a *App) handleTrayShow(w http.ResponseWriter, r *http.Request) {
	trayMu.Lock()
	c := trayController
	trayMu.Unlock()
	if c != nil && c.ShowMain != nil {
		c.ShowMain()
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTrayQuit POST /api/tray/quit —— 浮窗托盘「退出」按钮。
func (a *App) handleTrayQuit(w http.ResponseWriter, r *http.Request) {
	trayMu.Lock()
	c := trayController
	trayMu.Unlock()
	if c != nil && c.Quit != nil {
		c.Quit()
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWindowClose POST /api/window/close —— 页面关闭时上报，
// 让 Go 侧结束该窗口的消息循环并释放监听端口。
//
// 少了这一步，独立窗口关掉后它的 goroutine 与本地端口会一直留着
// （开十次就留十个），用户在托盘里反复开关会慢慢把进程拖垮。
func (a *App) handleWindowClose(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID uint64 `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	windowMu.Lock()
	close := windowCloser
	windowMu.Unlock()
	if close == nil || req.ID == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "skipped": true})
		return
	}
	if err := close(req.ID); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleWindowFullscreen POST /api/window/fullscreen —— 页面请求原生全屏切换。
//
// WebView2 里页面自己的 requestFullscreen 只作用于 WebView 控件，不会带动
// 外层原生窗口（glaze 未处理 ContainsFullScreenElementChanged），用户按了
// 「全屏」却毫无反应。这里由 Go 侧直接改窗口样式实现真全屏；
// 未注入实现（Linux/darwin/测试）返回 501，前端回退浏览器 Fullscreen API。
func (a *App) handleWindowFullscreen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID uint64 `json:"id"`
		On bool   `json:"on"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	windowMu.Lock()
	fn := windowFullscreen
	windowMu.Unlock()
	if fn == nil || req.ID == 0 {
		httpError(w, http.StatusNotImplemented, "当前平台由页面处理全屏（浏览器 Fullscreen API）")
		return
	}
	if err := fn(req.ID, req.On); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "on": req.On})
}

// handleWindowTitle POST /api/window/title —— 页面请求更新独立窗口原生标题。
//
// 操作员独立窗口连上受控端后，前端把「123go 远程协助 · <机器码>」推给 Go 侧改
// 真标题栏；未注入实现（Linux GTK 需主窗口、测试、纯服务端）返回 501，前端静默
// 保留 document.title（浏览器模式本身就会显示页面标题，不丢功能）。
func (a *App) handleWindowTitle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    uint64 `json:"id"`
		Title string `json:"title"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Title == "" {
		req.Title = "123go 远程协助"
	}
	windowMu.Lock()
	fn := windowTitle
	windowMu.Unlock()
	if fn == nil || req.ID == 0 {
		httpError(w, http.StatusNotImplemented, "当前运行方式不支持改窗口标题（标题能力未注入）")
		return
	}
	if err := fn(req.ID, req.Title); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "title": req.Title})
}

// LoadWindowState 读取上次记录的窗口尺寸（main 开窗口时复用）。
func LoadWindowState() (uiWindowState, error) {
	s := loadWindowState()
	if s.Width <= 0 || s.Height <= 0 {
		return s, errors.New("尚无记录的窗口尺寸")
	}
	return s, nil
}

func loadWindowState() uiWindowState {
	b, err := os.ReadFile(windowStatePath())
	if err != nil {
		return uiWindowState{}
	}
	var s uiWindowState
	_ = json.Unmarshal(b, &s)
	return s
}

func saveWindowState(s uiWindowState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(windowStatePath(), b, 0o600)
}

// handleWindowOpen POST /api/window/open → 打开一个独立窗口。
//
// 未注入 opener（如单元测试、纯服务端模式）时返回 501 并说明原因，
// 而不是假装成功——前端据此回退到"在主界面里打开"，用户不会遇到点了没反应。
func (a *App) handleWindowOpen(w http.ResponseWriter, r *http.Request) {
	var spec WindowSpec
	if err := decodeJSON(r, &spec); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if spec.Page == "" {
		spec.Page = "/remote.html"
	}
	if spec.Title == "" {
		spec.Title = "123go 远程协助"
	}
	if spec.Width <= 0 || spec.Height <= 0 {
		if last := loadWindowState(); last.Width > 0 && last.Height > 0 {
			spec.Width, spec.Height = last.Width, last.Height
		}
	}
	if spec.Width <= 0 {
		spec.Width = 1180
	}
	if spec.Height <= 0 {
		spec.Height = 820
	}

	windowMu.Lock()
	open := windowOpener
	windowMu.Unlock()
	if open == nil {
		httpError(w, http.StatusNotImplemented, "当前运行方式不支持独立窗口（窗口能力未注入）")
		return
	}
	if err := open(spec); err != nil {
		httpError(w, http.StatusInternalServerError, "打开窗口失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "spec": spec})
}

// handleWindowSize 读写独立窗口尺寸（页面在窗口大小变化时上报，下次开窗口沿用）。
func (a *App) handleWindowSize(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var s uiWindowState
		if err := decodeJSON(r, &s); err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		if s.Width < 400 {
			s.Width = 400
		}
		if s.Height < 300 {
			s.Height = 300
		}
		if err := saveWindowState(s); err != nil {
			httpError(w, http.StatusInternalServerError, "保存窗口尺寸失败: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "width": s.Width, "height": s.Height})
		return
	}
	s := loadWindowState()
	writeJSON(w, http.StatusOK, map[string]any{"width": s.Width, "height": s.Height})
}
