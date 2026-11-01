// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !386

// 本文件承载所有依赖 glaze（嵌入 WebView）的 UI 创建/销毁逻辑。
// 386 平台（glaze 的 WebView2 绑定无 32 位支持，无法编译）走 embed_ui_386.go 的空实现，
// 运行时由 useBrowserUI() 恒为 true 接管（系统浏览器兜底 UI）。
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/crgimenes/glaze"

	"open123go/internal/app"
)

// createMainWindow 创建主窗口所需的本地 HTTP 服务与 glaze 窗口对象。
// 注意：本函数本身**不运行**消息循环（不调用 w.Run）。
//   - Windows/Linux：由 runWindow 在独立 UI 线程里调用后紧接着 w.Run()。
//   - macOS：必须在**主线程**调用，且其后不调用 w.Run()（进程唯一的 [NSApp run]
//     由 tray.Run() 提供，否则 run loop 嵌套冲突）；窗口由 tray.Run 统一泵送。
func createMainWindow(a *app.App) (w glaze.WebView, cleanup func(), err error) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return nil, nil, fmt.Errorf("本地监听失败: %w", e)
	}
	srv := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	log.Printf("[ui] 本地服务已监听 %s（WebUI 由此地址提供，排障时可经 netstat 按进程核对）", ln.Addr())
	cleanup = func() { _ = srv.Close() }

	debug := os.Getenv("GO123GO_DEBUG") != ""
	wv, e := glaze.New(debug)
	if e != nil {
		cleanup()
		return nil, nil, fmt.Errorf("创建窗口失败: %w", e)
	}
	// 消除 Windows 启动黑闪：在窗口首次显示前把类背景刷设为 App 深蓝，
	// 避免 WebView2 首帧绘制前透出默认黑底（见 main_windows.go）。
	applyNoFlashWindowBG(wv)
	// Linux 上 glaze 经 purego 调 WebKitGTK，WebKit 的信号处理器缺 SA_ONSTACK，
	// 会触发 Go 1.22+ 运行时 fatal error。glaze.New 内部已完成 gtk_init_check，
	// 此刻 JSC 的信号处理器已安装，立即补上 SA_ONSTACK（含周期兜底）。
	initWebKitSignalWorkaround()
	// WebView2 控件背景默认透明，重绘时会透出宿主黑窗造成「整窗闪黑」（注册页发短信的
	// 60s 倒计时高频重绘会暴露此问题）。glaze 未暴露 SetBackgroundColor，故在每次页面初始化时
	// 把根元素底色强制设为 App 深蓝，让合成器偶发 glitch 透出的是深蓝而非纯黑（肉眼不可见）。
	// 页内 CSS 的 `html{background:var(--bg)}` 是主修复，此处为 CSS 加载前的兜底。
	wv.Init("(function(){try{document.documentElement.style.backgroundColor='#0f1622';}catch(_){}})();")
	ui.mu.Lock()
	ui.w = wv
	ui.httpBase = "http://" + ln.Addr().String()
	ui.mu.Unlock()

	installCloseToHide(wv) // 拦截关闭按钮：隐藏而非销毁（保留会话）；仅窗口存在时生效

	wv.SetTitle("open123go 运维助手")
	wv.SetSize(1360, 860, glaze.HintNone)
	wv.Navigate("http://" + ln.Addr().String())
	return wv, cleanup, nil
}

// auxWindowEmbedded 是 openAuxWindow 的嵌入路径实现（glaze WebView）。
// 把 openAuxWindow 中和 glaze 相关的分支抽到这里，便于 386 用浏览器兜底版本替换。
// 调用约定与 openAuxWindow 一致：传入已就绪的 HTTP 服务 srv、目标 URL target 与窗口序号 id。
func auxWindowEmbedded(a *app.App, spec app.WindowSpec, target string, srv *http.Server, id uint64) error {
	// Linux：GTK/WebKit 是硬性单线程的（glaze 在 Linux 只是 purego 直调 GTK，
	// 除首次 LockOSThread 外不做任何线程封送）。第二个线程并发创建控件 /
	// 二次 gtk_init_check 会直接 SIGSEGV——崩溃转储里 PC 落在 dlopen 的
	// GTK 库地址段就是这个原因。因此把窗口创建投递到主窗口的 UI 线程，
	// 复用主窗口 Run() 正在泵的同一个 GMainContext：
	// g_main_context_iteration 一个线程即可同时服务所有窗口。
	if runtime.GOOS == "linux" && dispatchAuxWindowGTK(id, spec, target, srv) {
		log.Printf("[ui] 已请求独立窗口 #%d（主窗口 UI 线程）: %s", id, spec.Page)
		return nil
	}

	// macOS：独立窗口必须在主线程创建，且不能启独立 run loop（进程唯一 run loop 由
	// tray.Run 提供）。经主窗口 Dispatch 把创建封送到主线程；glaze 第二个及之后实例不会
	// 启动自有 [NSApp run]，故此处不调用 w.Run()，由主 run loop 泵送。
	if runtime.GOOS == "darwin" {
		ui.mu.Lock()
		mw := ui.w
		ui.mu.Unlock()
		if mw == nil {
			log.Printf("[ui] 主窗口不存在，无法创建独立窗口（macOS 须在主线程）")
			_ = srv.Close()
			return nil
		}
		mw.(glaze.WebView).Dispatch(func() {
			w, err := glaze.New(os.Getenv("GO123GO_DEBUG") != "")
			if err != nil {
				log.Printf("[ui] 创建独立窗口失败: %v", err)
				_ = srv.Close()
				return
			}
			auxMu.Lock()
			auxWins[id] = w
			auxMu.Unlock()
			w.SetTitle(spec.Title)
			w.SetSize(spec.Width, spec.Height, glaze.HintNone)
			w.Navigate(target)
		})
		log.Printf("[ui] 已请求独立窗口 #%d（macOS 主线程）: %s", id, spec.Page)
		return nil
	}

	go func() {
		runtime.LockOSThread()
		w, err := glaze.New(os.Getenv("GO123GO_DEBUG") != "")
		if err != nil {
			log.Printf("[ui] 创建独立窗口失败: %v", err)
			_ = srv.Close()
			return
		}
		auxMu.Lock()
		auxWins[id] = w
		auxMu.Unlock()

		w.SetTitle(spec.Title)
		w.SetSize(spec.Width, spec.Height, glaze.HintNone)
		if spec.Fullscreen {
			// 窗口创建期瞬间全屏：直接在 Go 侧把 HWND 切换为无边框铺满显示器，
			// 不要先小窗、等页面加载后再 POST /api/window/fullscreen 异步切换
			//（那种做法有 4-5s 延迟，且 viewer 在小窗尺寸就建连、全屏后再 resize
			// 重适配，表现为"窗口变换之后再连一次"）。函数已幂等，前端后续
			// setFs(true) 的 POST 调用不会重复操作。
			if err := auxWndFullscreen(w.Window(), true); err != nil {
				log.Printf("[ui] 独立窗口 #%d 创建期全屏失败（回退页面全屏）: %v", id, err)
			}
		}
		w.Navigate(target)
		w.Run() // 阻塞到本窗口的 WM_QUIT（由 /api/window/close 触发）
		w.Destroy()

		auxMu.Lock()
		delete(auxWins, id)
		auxMu.Unlock()
		_ = srv.Close()
		log.Printf("[ui] 独立窗口 #%d 已关闭", id)
	}()
	log.Printf("[ui] 已打开独立窗口 #%d: %s", id, spec.Page)
	return nil
}

// dispatchAuxWindowGTK 把独立窗口的创建投递到主窗口的 UI 线程（仅 Linux）。
//
// 关键点：投递过去的函数里**不调用 w.Run()**——主窗口的 Run() 循环
// （g_main_context_iteration）已经在服务同一个 GMainContext，再起一个
// 循环要么互抢要么冻死。窗口的销毁也必须回到 UI 线程（见 closeAuxWindow）。
//
// 返回 false 表示主窗口不存在（其 Run 循环无人泵消息，投递永远不执行），
// 调用方应落回"独立线程"方案——此时本线程是进程里唯一的 GTK 使用者，安全。
func dispatchAuxWindowGTK(id uint64, spec app.WindowSpec, target string, srv *http.Server) bool {
	ui.mu.Lock()
	main := ui.w
	ui.mu.Unlock()
	if main == nil {
		return false
	}
	auxMu.Lock()
	auxSrvs[id] = srv
	auxMu.Unlock()
	main.(glaze.WebView).Dispatch(func() {
		w, err := glaze.New(os.Getenv("GO123GO_DEBUG") != "")
		if err != nil {
			log.Printf("[ui] 创建独立窗口失败: %v", err)
			_ = srv.Close()
			auxMu.Lock()
			delete(auxSrvs, id)
			auxMu.Unlock()
			return
		}
		auxMu.Lock()
		auxWins[id] = w
		auxMu.Unlock()
		w.SetTitle(spec.Title)
		w.SetSize(spec.Width, spec.Height, glaze.HintNone)
		w.Navigate(target)
	})
	return true
}

// closeAuxWindow 结束指定独立窗口的消息循环（页面关闭时回调）。
func closeAuxWindow(id uint64) error {
	auxMu.Lock()
	w := auxWins[id]
	srv := auxSrvs[id]
	auxMu.Unlock()
	if w == nil {
		return nil
	}
	wv := w.(glaze.WebView)
	// Linux 投递式窗口：销毁也必须回到 UI 线程（GTK 单线程），
	// 且要顺手关掉随窗口的 HTTP 服务——没有独立 Run 循环替我们收尾。
	if runtime.GOOS == "linux" && srv != nil {
		ui.mu.Lock()
		main := ui.w
		ui.mu.Unlock()
		destroy := func() {
			wv.Destroy()
			auxMu.Lock()
			delete(auxWins, id)
			delete(auxSrvs, id)
			auxMu.Unlock()
			_ = srv.Close()
		}
		if main != nil {
			main.(glaze.WebView).Dispatch(destroy)
		} else {
			destroy() // 主窗口已不在：无人泵消息，投递永不执行，只能就地销毁
		}
		return nil
	}
	if runtime.GOOS == "darwin" {
		// macOS 共享 tray.Run 的 run loop，不能用 Terminate()（会停掉主 run loop 致整个
		// 进程退出）；仅释放窗口资源即可，由主 run loop 继续泵送。
		wv.Destroy()
		return nil
	}
	wv.Terminate()
	return nil
}

// toggleAuxFullscreen 独立窗口原生全屏切换（页面「全屏」按钮经 HTTP 调到这里）。
//
// 只在 Windows 上走原生路径：WebView2 的页面级 requestFullscreen 只作用于
// WebView 控件、不会带动外层窗口（glaze 没处理 ContainsFullScreenElementChanged）。
// Linux/darwin 返回错误，前端回退浏览器 Fullscreen API——WebKitGTK 会把
// 元素全屏自动作用到顶层 GtkWindow，页面自己就能全屏。
func toggleAuxFullscreen(id uint64, on bool) error {
	auxMu.Lock()
	w := auxWins[id]
	auxMu.Unlock()
	if w == nil {
		return fmt.Errorf("独立窗口 #%d 不存在（可能已关闭）", id)
	}
	if runtime.GOOS != "windows" {
		return fmt.Errorf("当前平台由页面浏览器处理全屏")
	}
	return auxWndFullscreen(w.(glaze.WebView).Window(), on)
}

// setAuxWindowTitle 更新指定独立窗口的原生标题（页面经 POST /api/window/title 调到这里）。
//
// 操作员独立窗口连接成功后把受控端机器码写进标题栏（如「123go 远程协助 · EC3B 1AB7 …」），
// 多台机器多个窗口时一眼分清谁是谁。
func setAuxWindowTitle(id uint64, title string) error {
	auxMu.Lock()
	w := auxWins[id]
	auxMu.Unlock()
	if w == nil {
		return fmt.Errorf("独立窗口 #%d 不存在（可能已关闭）", id)
	}
	if runtime.GOOS == "windows" {
		w.(glaze.WebView).SetTitle(title)
		return nil
	}
	ui.mu.Lock()
	main := ui.w
	ui.mu.Unlock()
	if main == nil {
		return fmt.Errorf("主窗口不存在，无法更新窗口标题")
	}
	main.(glaze.WebView).Dispatch(func() { w.(glaze.WebView).SetTitle(title) })
	return nil
}

// runMainWindowEmbedded 是 runWindow 的嵌入路径实现（glaze WebView，非 386 平台）。
// 把「创建 + 运行 + 销毁 + 清空 ui.w」的逻辑从 main.go 抽到这里，使 main 包不直接依赖
// glaze 类型；386 下走 embed_ui_386.go 的空实现（useBrowserUI 恒为 true，本函数不可达）。
func runMainWindowEmbedded(a *app.App) {
	w, cleanup, err := createMainWindow(a)
	if err != nil {
		log.Printf("[ui] %v", err)
		return
	}
	defer cleanup()
	w.Run()
	w.Destroy()

	ui.mu.Lock()
	if ui.w == w {
		ui.w = nil
	}
	ui.mu.Unlock()
	log.Printf("[ui] 主窗口已关闭")
}

// openMainWindowEmbedded macOS 专用：在主线程创建主窗口但不运行消息循环。
// 进程的唯一点 [NSApp run] 由 tray.Run() 提供；createMainWindow 内部已设置 ui.w。
func openMainWindowEmbedded(a *app.App) {
	w, _, err := createMainWindow(a)
	if err != nil {
		log.Printf("[ui] 主窗口创建失败，将以纯托盘模式运行: %v", err)
		return
	}
	_ = w
}

// terminateWindow 关闭主窗口消息循环（doQuit 调用）。w 为 any，便于 main 包不直接依赖 glaze。
func terminateWindow(w any) {
	if gw, ok := w.(glaze.WebView); ok {
		gw.Terminate()
	}
}

// bringToFrontWindow 把已存在的主窗口还原并置前（uiShow 调用）。w 为 any，内部断言 glaze.WebView
// 后转调平台特定的 bringToFront（Windows/Linux 有真实实现，macOS 为空操作）。
func bringToFrontWindow(w any) {
	if gw, ok := w.(glaze.WebView); ok {
		bringToFront(gw)
	}
}
