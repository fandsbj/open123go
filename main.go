// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// open123go（社区版）—— 纯 Go 跨平台运维助手。
// 托盘（gogpu/systray，零 CGO）+ WebView UI（crgimenes/glaze，零 CGO）。
// 功能：SSH/SFTP 终端（多会话 Tab）、远程协助（临时会话：P2P 打洞优先 + 中继兜底）。
// 免注册：无账户体系、无计费；远程协助经共享口令或一次性注册码配对。
//
// 崩溃排查结论（2026-09-29，多轮定位）：arm64 Linux 上 glaze(purego) 嵌入 WebKitGTK
// 的 GC 解栈崩溃（runtime.(*unwinder).next 解引用 nil gp.m，addr=0x118）真实根因是
// **glaze 纯 purego 的 ARM64 Go→C 跳板在 Go 1.26 的 GC 栈扫描下无法被正常展开**——
// GC 扫描卡在 glaze webview.Run→g_main_context_iteration 的 purego C 帧的 UI 线程
// 协程时读到坏帧崩溃。x86_64 的 purego 跳板/解栈器能容忍（Ubuntu 几乎不崩），故属
// ARM64 专属的 purego↔Go 运行时不兼容（与 glaze 版本/WebKitGTK 版本无关）。
//   - 「JSC 向全部线程广播 SIGUSR1 在 Go 线程污染上下文」是**被证伪**的中间结论：
//     实测 webkitsignal_linux_arm64.go 的 SIGUSR1 拦截器已安装（日志可见），但崩溃签名
//     完全相同 → 信号拦截未消除崩溃，根因不在信号。
//   - 因 glaze 本身是 purego（非 cgo），CGO_ENABLED=1 编译时它仍走 purego 跳板，故
//     「开 CGO」也修不了 123go 此崩溃（与 conference/Wails 的 cgo 路径不可类比）。
//   - 根治：linux/arm64 默认不再嵌入 glaze WebView，改为用系统浏览器打开本地 WebUI
//     （见 useBrowserUI / runWindowBrowser / openAuxWindow 的 browser 分支），彻底
//     规避纯 purego WebKit 的崩溃。webkitsignal_linux_arm64.go 仅在 123GO_UI=embedded
//     调试路径下仍生效（拦 SA_ONSTACK fatal + 尝试信号转发）。
package main

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	// pprof 诊断（GO123GO_PPROF=1 时经 startPprofIfEnabled 暴露在 127.0.0.1:6060）
	_ "net/http/pprof"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gogpu/systray"

	"open123go/internal/app"
	"open123go/internal/config"
	"open123go/internal/gktray"
	"open123go/internal/netx"
	"open123go/internal/sniwatch"
)

//go:embed assets/icon.png
var iconPNG []byte

// alertIconPNG 在普通图标右上角叠加红点，用于「有待审批」时托盘图标闪烁。
var alertIconPNG = makeAlertIcon(iconPNG)

// startPprofIfEnabled 在 GO123GO_PPROF=1 时于 127.0.0.1:6060 挂出 net/http/pprof。
// 仅诊断用途：默认关闭；只绑回环，不对局域网暴露。
// 注意：net/http/pprof 只注册到 http.DefaultServeMux，而主端口用的是自有 mux，
// 不会把 pprof 暴露到主端口。
func startPprofIfEnabled() {
	if os.Getenv("GO123GO_PPROF") != "1" {
		return
	}
	go func() {
		ln, err := net.Listen("tcp", "127.0.0.1:6060")
		if err != nil {
			log.Printf("[pprof] 监听 127.0.0.1:6060 失败: %v", err)
			return
		}
		log.Printf("[pprof] 已启用: http://127.0.0.1:6060/debug/pprof/")
		_ = http.Serve(ln, nil) // nil → DefaultServeMux（pprof 已注册于此）
	}()
}

//go:embed web
var webEmbedded embed.FS

// uiState 记录当前主窗口（托盘「显示主界面」据此置前或新开）。
type uiState struct {
	mu sync.Mutex
	w  any // 嵌入窗口句柄（glaze.WebView）或 nil（系统浏览器兜底模式）
	// browserURL：仅 linux/arm64 浏览器兜底模式使用——本进程不嵌入 glaze WebView，
	// 而是用系统浏览器打开本地 WebUI，故没有 glaze.WebView 句柄，只记录已打开的 URL。
	browserURL string
	// browserProc：浏览器兜底模式下启动的系统浏览器进程。用于两件事：
	//  1. 去重——进程仍在运行（窗口未关）则「显示主界面」只把已有窗口带到前台，绝不开第二个；
	//  2. 同步退出——程序退出时按进程组杀掉它（否则浏览器窗口残留，独立于本进程）。
	browserProc *exec.Cmd
	// lastOpen：最近一次「打开/重开」主浏览器窗口的时间。页面尚未发来首次心跳前的
	// 宽限期内（见 uiShow），即使心跳判活为否也视为窗口仍在（避免首屏加载期间被重复打开）。
	lastOpen time.Time
	// httpBase：本地 WebUI 的 HTTP 基地址（http://127.0.0.1:<port>），无论 WebView 嵌入
	// 还是浏览器兜底模式都设置，供「浮窗托盘」等独立窗口定位本进程服务。
	httpBase string
	// trayProc：系统托盘缺位时启用的「应用内浮窗托盘」浏览器进程，退出时一并关闭。
	trayProc *exec.Cmd
}

var (
	ui     uiState
	openCh = make(chan struct{}, 1) // 请求打开新主窗口（容量 1，避免堆积）

	// appInst：全局应用实例，供 uiShow 等包级函数读取「主窗口是否仍存活」
	// （UIAlive 由页面心跳驱动）。
	appInst *app.App

	// trayInst：系统托盘实例（buildTray 返回），供退出逻辑 doQuit 统一 Remove。
	trayInst *systray.SystemTray

	// auxBrowserProcs：所有经 openBrowser 启动的浏览器进程（含主窗口与远程协助等
	// 独立窗口），程序退出时一并关闭，避免残留浏览器窗口。
	auxBrowserProcsMu sync.Mutex
	auxBrowserProcs   []*exec.Cmd

	// 独立窗口（远程协助专用）：Windows 上各自跑在自己的 OS 线程上。
	// glaze 的 WebView2 COM 公寓与消息泵都是线程绑定的，
	// 两个窗口共用一条消息循环会互相抢消息，表现为"某一个窗口卡死不刷新"。
	// Linux 上恰恰相反：GTK/WebKit 强制单线程，所有窗口必须在同一个线程上
	// 创建与操作（见 openAuxWindow 的 linux 分支），auxSrvs 只在该路径使用。
	auxMu   sync.Mutex
	auxSeq  uint64
	auxWins = map[uint64]any{}
	auxSrvs = map[uint64]*http.Server{} // linux 投递式窗口的 HTTP 服务，随窗口一起关
)

// applyWebKitWorkarounds 在 glaze/WebKit 初始化之前注入缓解环境变量，作为
// initWebKitSignalWorkaround（真正根因修复）之外的辅助手段，进一步减小 JSC 信号面。
//
// 说明（2026-09-29 多轮排查最终结论，已证伪旧论）：早前认为根因是「JSC 向全部线程
// 广播 SIGUSR1 在普通 Go 线程污染上下文」。但实测 webkitsignal_linux_arm64.go 的
// SIGUSR1 拦截器已安装（日志可见 "已安装 SIGUSR1 拦截处理器"），崩溃签名却完全相同，
// 证明信号拦截未消除崩溃——根因不在信号。
//
// 真正根因：glaze 是纯 purego，其 ARM64 的 Go→C 跳板在 Go 1.26 的 GC 栈扫描下无法
// 被正常展开；GC 扫描卡在 glaze webview.Run→g_main_context_iteration 的 purego C
// 帧的 UI 线程协程时读到坏帧 → unwinder.next 崩。x86_64 的 purego 跳板/解栈器能容忍，
// 故 Ubuntu(x86_64) 几乎不崩、Kylin(arm64) 必崩。glaze 本身是 purego（非 cgo），
// 故 CGO_ENABLED=1 也修不了（与 conference/Wails 的 cgo 路径不可类比）。
//
// 处置沿革：fix5 起 linux/arm64 默认改用系统浏览器打开本地 WebUI，purego 不进崩溃路径。
// 2026-10-07（fix46）：构建已默认内联 GOEXPERIMENT=nogreenteagc（退回旧 GC，避开缺陷根因），
// arm64 恢复与 amd64 同一套嵌入 UI 实测验证；浏览器兜底保留为 123GO_UI=browser 开关，
// 旧默认（浏览器 UI）的历史二进制另存为 123go-linux-arm64-browserui。
// initWebKitSignalWorkaround 在嵌入路径默认生效（拦 SA_ONSTACK fatal + 尝试信号转发）。
//
// 附带发现的 SA_ONSTACK 问题：JSC 的信号处理器缺 SA_ONSTACK，会触发 Go 1.22+
// 的 "non-Go code set up signal handler without SA_ONSTACK flag" fatal error；
// 该 fatal 由 initWebKitSignalWorkaround 一并处理（为我们的拦截处理器补 SA_ONSTACK），
// 但它只是前置条件，真正解决崩溃的是上面的信号拦截。
//
// 本函数保留的 WEBKIT_DISABLE_JIT / G_SLICE / WEBKIT_DISABLE_SANDBOX 环境变量，
// 用于关掉 JSC 的 JIT 写屏障陷阱、改用普通 malloc、关闭子进程沙箱，进一步减小
// 信号/栈冲突面；它们是辅助手段。
// 仅在 Linux（glaze 经 purego 调 WebKitGTK）生效；Windows/macOS 用系统 WebView，无关。
func applyWebKitWorkarounds() {
	if runtime.GOOS != "linux" {
		return
	}
	for k, v := range map[string]string{
		// 禁用 JSC JIT：去掉 JIT 写屏障陷阱，减小信号冲突面（辅助缓解，非根因修复）。
		"WEBKIT_DISABLE_JIT": "1",
		// 关闭 GLib 切片分配器改用普通 malloc，规避切片池在 C/Go 边界踩内存。
		"G_SLICE": "always-malloc",
		// 受限/虚拟机环境下关掉 WebKit 子进程 seccomp 沙箱，避免卡死或异常。
		"WEBKIT_DISABLE_SANDBOX": "1",
	} {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

// useBrowserUI 返回 true 表示不嵌入 glaze WebView，改用系统浏览器打开本地 WebUI。
//
// 沿革：此前默认在 linux/arm64 开启（glaze 是纯 purego，其 ARM64 的 Go→C 跳板在
// Green Tea GC 的栈扫描下无法被正常展开导致崩溃）。2026-10-07（fix46）起构建默认
// 内联 GOEXPERIMENT=nogreenteagc 退回旧 GC，根因面已移除，arm64 与 amd64 走同一套
// 嵌入界面实测验证；系统浏览器兜底降级为显式开关。
//
// 环境变量 123GO_UI：
//   - embedded：强制嵌入 glaze WebView（amd64/Win/macOS 的默认，调试崩溃用）；
//   - browser：强制用系统浏览器（任意平台，arm64 的稳定兜底路径）。
//
// 默认策略：除 linux/arm64 与 windows/386 外一律嵌入（amd64/Win/macOS 与 glaze 兼容）；
// linux/arm64 与 windows/386 默认走系统浏览器——前者因 glaze(purego) 在 Go 1.26 GC 栈
// 扫描下崩溃（见 fix5/fix47）；后者因 glaze 的 WebView2 绑定无 32 位支持（putBounds 在
// 386 下不存在），无法编译嵌入窗口。两路浏览器兜底稳定，WebUI 本就是本地 HTTP 服务，
// 系统浏览器访问 127.0.0.1 即可。123GO_UI=embedded 可强制嵌入（调试崩溃用，仅非 386 平台有效）。
func useBrowserUI() bool {
	switch os.Getenv("123GO_UI") {
	case "embedded":
		return false
	case "browser":
		return true
	}
	// fix47：linux/arm64 默认浏览器 UI（嵌入会崩溃）；windows/386 因 glaze 无 32 位 WebView2 支持。
	return (runtime.GOOS == "linux" && runtime.GOARCH == "arm64") ||
		(runtime.GOOS == "windows" && runtime.GOARCH == "386")
}

// chromiumLike 是常见的 Chromium 系浏览器可执行名（覆盖 Debian/Ubuntu/麒麟/UOS 仓库
// 与国内常见发行）。这些浏览器支持 --app 参数：以「应用窗口」方式打开页面——
// 纯净窗口，没有标签页、地址栏、书签栏，视觉上就是一个独立桌面应用。
var chromiumLike = []string{
	"google-chrome", "google-chrome-stable",
	"microsoft-edge", "microsoft-edge-stable",
	"chromium", "chromium-browser",
	"browser360", "browser360-cn", // 360 安全/极速浏览器
	"uos-browser", "uosbrowser", // 统信 UOS 浏览器
	"qax-browser", // 奇安信可信浏览器
	"quark-browser",
}

// openBrowser 用系统浏览器打开 url，返回启动的 *exec.Cmd（无可用浏览器时返回 nil）。
//
// profile 为本次打开使用的 Chromium 用户目录：给主窗口/每个独立窗口各自独立的目录，
// 既能避免污染用户自己的浏览器配置，也**关键地**保证 Chromium 不会把本进程的启动
// 转交给用户已经在跑的浏览器实例（否则启动进程会立刻退出，导致「进程存活」判活失效、
// 托盘再点「显示主界面」误判窗口已关而重复打开）。profile 为空表示不指定（兜底路径）。
//
// 优先尝试 Chromium 系浏览器的 --app 模式（无边框应用窗口，不带标签页/地址栏，
// 看起来是真正的窗口）；找不到或启动失败时退回 xdg-open 等系统默认打开命令
// （此时是普通浏览器窗口，带浏览器 UI）。
//
// 返回的进程会被登记到 auxBrowserProcs，供程序退出时统一关闭（避免残留浏览器窗口）；
// 调用方（主窗口）可把返回值存到 ui.browserProc 用于「只开一个窗口」去重。
func openBrowser(url, profile, size string, fullscreen bool) *exec.Cmd {
	if size == "" {
		size = "1280,860"
	}
	args0 := []string{"--app=" + url, "--window-size=" + size,
		"--no-first-run", "--no-default-browser-check",
		// 兜底：即使上次被强杀留下「未正常关闭」标记，也不弹「恢复页面？」气泡
		// （配合 markChromiumProfileClean 双保险，正常情况下标记已被清除）。
		"--hide-crash-restore-bubble"}
	if fullscreen {
		args0 = append(args0, "--start-fullscreen")
	}
	if profile != "" {
		// 独立用户目录：隔离配置 + 防止启动进程被已有浏览器实例接管后秒退。
		// 同时清除上次强杀留下的崩溃标记，避免下次启动弹「是否恢复页面」。
		markChromiumProfileClean(profile)
		args0 = append(args0, "--user-data-dir="+profile)
	}
	for _, bin := range chromiumLike {
		if _, err := exec.LookPath(bin); err != nil {
			continue
		}
		c := exec.Command(bin, args0...)
		c.SysProcAttr = browserSysProcAttr() // 非 Windows：独立进程组，退出时整组杀
		if c.Start() == nil {
			trackBrowserProc(c)
			return c
		}
	}
	for _, bin := range []string{"xdg-open", "gio", "kde-open", "gnome-open", "sensible-browser"} {
		if _, err := exec.LookPath(bin); err != nil {
			continue
		}
		// gio 的参数是 `open <url>`，其余是 `<bin> <url>`。
		args := []string{url}
		if bin == "gio" {
			args = []string{"open", url}
		}
		c := exec.Command(bin, args...)
		c.SysProcAttr = browserSysProcAttr()
		if c.Start() == nil {
			trackBrowserProc(c)
			return c
		}
	}
	log.Printf("[ui] 无法自动打开浏览器，请手动访问: %s", url)
	return nil
}

// openTrayFloatingWindow 在系统托盘不可用时，打开一个常驻的「应用内浮窗托盘」，
// 作为可见入口（含显示主界面 / 远程协助 / 退出）。浮窗用系统浏览器以 --app 模式打开
// 极简页面 web/tray.html，其功能全部通过本地 HTTP 接口（/api/tray/*）回控本进程。
//
// 为何需要它：gogpu/systray 在 Linux 只走 org.kde.StatusNotifierWatcher 注册图标，
// 但麒麟等定制面板往往没有对应的「渲染宿主（host）」——即使我们补了 watcher 把图标
// 登记上，面板也不会来取图标渲染，于是托盘永远不显示。补 watcher 救不了渲染端缺失，
// 只能由应用自己画一个可见入口。
func openTrayFloatingWindow() {
	ui.mu.Lock()
	base := ui.httpBase
	ui.mu.Unlock()
	if base == "" {
		return
	}
	url := base + "/tray.html"
	profile := filepath.Join(config.Dir(), "tray-profile")
	cmd := openBrowser(url, profile, "260,360", false)
	ui.mu.Lock()
	ui.trayProc = cmd
	ui.mu.Unlock()
	log.Printf("[tray] 系统托盘不可用，已启用应用内浮窗托盘作为入口: %s", url)
}

// doQuit 统一退出逻辑（托盘菜单「退出」与浮窗「退出」共用）：结束 WebView 消息循环、
// 关闭所有浏览器兜底窗口（主界面 / 远程协助 / 浮窗），移除托盘，最后退出进程。
func doQuit() {
	ui.mu.Lock()
	w := ui.w
	ui.w = nil
	tp := ui.trayProc
	ui.mu.Unlock()
	if w != nil {
		terminateWindow(w)
	}
	closeAllBrowserWindows()
	if tp != nil {
		killBrowserCmd(tp)
	}
	if trayInst != nil {
		trayInst.Remove()
	}
	os.Exit(0)
}

// trackBrowserProc 把启动的浏览器进程登记到 auxBrowserProcs（退出时统一关闭）。
func trackBrowserProc(c *exec.Cmd) {
	if c == nil || c.Process == nil {
		return
	}
	auxBrowserProcsMu.Lock()
	auxBrowserProcs = append(auxBrowserProcs, c)
	auxBrowserProcsMu.Unlock()
}

// raiseMainWindow 用「同窗口名」把已存在的应用窗口带到前台，避免重复打开。
// 主界面 --app 窗口标题固定为「open123go 运维助手」，用 wmctrl/xdotool 按名激活；
// 二者都不可用时仅依赖去重（不重复开窗口），不强行聚焦。
func raiseMainWindow() {
	for _, bin := range []string{"wmctrl", "xdotool"} {
		if _, err := exec.LookPath(bin); err != nil {
			continue
		}
		var c *exec.Cmd
		if bin == "wmctrl" {
			c = exec.Command("wmctrl", "-a", "open123go 运维助手")
		} else {
			c = exec.Command("xdotool", "search", "--name", "open123go 运维助手", "windowactivate")
		}
		_ = c.Run()
		return
	}
}

// closeAllBrowserWindows 关闭本进程启动的所有浏览器窗口（主界面 + 远程协助等）。
// 供程序退出时调用，确保浏览器界面随程序同步退出。
func closeAllBrowserWindows() {
	ui.mu.Lock()
	mainProc := ui.browserProc
	ui.mu.Unlock()
	procs := []*exec.Cmd{mainProc}
	auxBrowserProcsMu.Lock()
	procs = append(procs, auxBrowserProcs...)
	auxBrowserProcsMu.Unlock()
	for _, p := range procs {
		killBrowserCmd(p)
	}
}

// instancePokePort 用于「第二实例通知第一实例显示主窗口」的 UDP 端口（与单实例锁文件无关）。
const instancePokePort = 39128

// startInstancePoke 监听一个 UDP 端口：当第二个 123go 进程启动时，会向该端口发一个
// 数据包，本进程收到后调用 uiShow() 把主窗口带到前台（或重开浏览器窗口）。
func startInstancePoke() {
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("127.0.0.1:%d", instancePokePort))
	if err != nil {
		return
	}
	pc, err := net.ListenUDP("udp", addr)
	if err != nil {
		log.Printf("[single] 实例通知端口占用，第二实例启动将不会自动显示主窗口: %v", err)
		return
	}
	go func() {
		buf := make([]byte, 16)
		for {
			if _, _, err := pc.ReadFromUDP(buf); err != nil {
				return
			}
			uiShow()
		}
	}()
}

// pokeFirstInstance 向已运行的实例发 UDP 通知，请它显示主窗口。
func pokeFirstInstance() {
	pc, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", instancePokePort))
	if err != nil {
		return
	}
	defer pc.Close()
	_, _ = pc.Write([]byte("show"))
}

func main() {
	// Windows：控制台输出切 UTF-8（开发者直接 go build 的 exe 自带控制台，
	// 默认 GBK 代码页会把中文日志打成乱码；-H windowsgui 的发布版无控制台，调用无副作用）。
	fixConsoleEncoding()
	applyWebKitWorkarounds()
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// 本机单实例：已有一个 123go 在运行时，本进程改为通知老实例显示主窗口并退出，
	// 避免多个托盘/多个 HTTP 服务相互冲突。
	releaseLock, alreadyRunning := acquireInstanceLock()
	if alreadyRunning {
		pokeFirstInstance()
		log.Println("[single] 已有 123go 实例在运行，本进程已退出（已通知原实例显示主窗口）")
		os.Exit(0)
	}
	defer releaseLock()
	startInstancePoke()

	// 信号清理：被 SIGINT/SIGTERM（Ctrl+C、系统关机、任务管理器结束）终止时，
	// 同步关闭所有浏览器兜底窗口，避免残留独立浏览器进程。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		closeAllBrowserWindows()
		os.Exit(0)
	}()

	// 国产 OS（银河麒麟等）适配：/etc/resolv.conf 常写入 IPv6 nameserver（如 fec0::3），
	// 但进程无权限发送 IPv6 UDP DNS 报文，Go 原生解析器会直接报
	// "write udp ... permission denied"，而 ping 等走 libc 的工具正常。
	// 把进程级 DNS 解析器替换为「跳过 IPv6 nameserver、回退 IPv4」的安全解析器，
	// 一处修复覆盖全进程所有按主机名拨号的路径（HTTP/SSH/SFTP/relay/STUN 等）。
	netx.InstallResolver()

	// 诊断辅助：GO123GO_PPROF=1 时在本机 127.0.0.1:6060 开 pprof（仅回环、默认关闭）。
	// 用于排查「本地代理挂死 / 锁被占」类问题：挂死时抓
	// curl http://127.0.0.1:6060/debug/pprof/goroutine?debug=2 看谁持有锁。
	startPprofIfEnabled()

	// GUI 模式（-H windowsgui）下看不到控制台输出，日志同步落盘便于排查
	if f, err := os.OpenFile(filepath.Join(config.Dir(), "123go.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
		defer f.Close()
	}

	// 加载配置（首次运行自动生成 ~/.123go/config.json）
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	// DNS 兜底：若配置了账户服务端 IP 覆盖（受限虚拟机 DNS 被系统安全策略拦截时），
	// 把域名→IP 的静态覆盖注册进 netx，进程内所有按主机名拨号的路径都会优先直连该 IP；
	// TLS SNI/Host 仍用原域名，不影响证书校验。

	// 命令行信息类选项：打印后直接退出（不进 GUI）。
	// 这些值落盘时是加密的，因此需要明文时只能从这里取。
	if handled, code := runInfoCommand(cfg); handled {
		os.Exit(code)
	}

	// 取出 web/ 子目录供 HTTP 服务
	webSub, err := fs.Sub(webEmbedded, "web")
	if err != nil {
		log.Fatalf("内嵌资源加载失败: %v", err)
	}

	a := app.New(cfg, webSub)
	appInst = a
	a.SetWindowOpener(func(spec app.WindowSpec) error { return openAuxWindow(a, spec) })
	a.SetWindowCloser(closeAuxWindow)
	a.SetWindowFullscreen(toggleAuxFullscreen)
	a.SetWindowTitleFunc(setAuxWindowTitle)
	a.SetTrayController(&app.TrayController{ShowMain: uiShow, Quit: doQuit})

	// 在线升级：注册检查/应用端点（WebUI 与浮窗托盘调用），并初始化更新源。
	initUpdate()
	a.AddRoute("GET /api/update/check", handleUpdateCheck)
	a.AddRoute("POST /api/update/apply", handleUpdateApply)

	// 托盘策略（与 123recorder 同款，但改为「互斥单例」避免双图标，fix47）：
	//   先探测桌面是否提供 SNI watcher（org.kde / com.canonical StatusNotifierWatcher）。
	//   - 有 watcher（多数 Ubuntu / 麒麟·UKUI）→ 纯 SNI 托盘（gogpu/systray，纯 DBus）；
	//   - 无 watcher（精简桌面 / 部分 VM）→ GtkStatusIcon(XEmbed) 托盘（gktray，purego 调
	//     libgtk-3.so，零 cgo）；Wayland / 无 GTK 时 gktray 报错则回退应用内浮窗（fix13）。
	// 关键修正：SNI 与 XEmbed 两者「互斥选一」，绝不同时启动——旧实现「始终 SNI +
	// 无 watcher 时追加 XEmbed」在「watcher 探测为无、但 SNI 仍部分注册成功」的桌面
	// （实测麒麟 arm64）会同时出现两个托盘图标。现按 WatcherOnBus 二选一，任一路径都只
	// 产出一个图标。gktray 的 gtkLoopRunning 与嵌入 UI 解耦：浏览器兜底模式下由 gktray 自起
	// gtk_main；嵌入模式下复用 glaze 的主循环。
	var tray *systray.SystemTray
	if runtime.GOOS == "linux" {
		if isGnomeDesktop() {
			// GNOME 自 3.26 起彻底移除 XEmbed 系统托盘，GtkStatusIcon 永不渲染；
			// 故即便没探测到原生 watcher，也走 SNI（AppIndicator 扩展提供 host），并启动
			// 内置 sniwatch 兜底 watcher（系统无原生 watcher 时由本进程充当）。
			// 修复回归：fix15 引入的「无 watcher→XEmbed」分支在 GNOME/Ubuntu 上必然空白
			// （fix15 前纯 SNI 时 Ubuntu 本是有托盘的）。
			if !sniwatch.WatcherOnBus() {
				if _, err := sniwatch.Start(); err != nil {
					log.Printf("[tray] sniwatch 启动失败(非致命): %v", err)
				}
			}
			tray = buildTray(a)
		} else if sniwatch.WatcherOnBus() {
			// 原生 SNI watcher 存在（KDE / 多数 UKUI·DDE）→ 纯 SNI 托盘。
			tray = buildTray(a)
		} else {
			// 非 GNOME 且无可渲染 XEmbed 之外：UKUI / DDE / XFCE / MATE 等仍渲染 XEmbed →
			// GtkStatusIcon(XEmbed) 兜底（gktray，purego 调 libgtk-3.so，零 cgo）。
			if err := gktray.Start(iconPNG, uiShow,
				func() { // 本机受控端：受助设置/共享窗口
					if e := openAuxWindow(a, app.WindowSpec{Page: "/remote.html?role=host", Title: "123go 受助设置", Fullscreen: true}); e != nil {
						log.Printf("[ui] 打开受助设置窗口失败: %v", e)
					}
				},
				func() { // 操作员端：独立操控窗口
					if e := openAuxWindow(a, app.WindowSpec{Page: "/remote.html?role=viewer", Title: "123go 远程协助", Fullscreen: true}); e != nil {
						log.Printf("[ui] 打开远程协助窗口失败: %v", e)
					}
				},
				doQuit, autoStartEnabled, setAutoStart, !useBrowserUI()); err != nil {
				log.Printf("[tray] XEmbed GtkStatusIcon 不可用(%v)，回退浮窗托盘", err)
				openTrayFloatingWindow()
			}
		}
	} else if runtime.GOOS != "darwin" {
		// 有 SNI watcher 的 Windows 等「无 CG 初始化顺序问题」的平台 → 只用 SNI 托盘。
		// （macOS 不在此处 buildTray：菜单栏图标必须在 glaze 建窗初始化 AppKit/CG 之后
		// 才创建 NSStatusBar，见下方 darwin 专用块，否则命中 CGSConnectionByID 断言 SIGABRT。）
		tray = buildTray(a)
	}
	trayInst = tray

	// 启动静默检查更新（受 24h 冷却限制，避免频繁弹出 UAC/通知）。
	go runUpdateCheck(false)

	// macOS 适配：AppKit/WebKit 的全部调用必须在主线程(m=0)执行，且整个进程只允许
	// 存在一个 [NSApp run] run loop。gogpu/systray 在 import 时通过 init() 已把主
	// goroutine 钉到主线程；glaze 的窗口创建同样必须在主线程，不能另起 goroutine 跑到
	// 子线程（否则 NSWindow/WKWebView 在后台线程创建会触发 AppKit 抛异常 → SIGTRAP）。
	// 故 macOS 走专用路径：先在主线程 glaze.New 建窗（其内部临时 [NSApp run] 完成启动、
	// 创建窗口后自行退出），再交 tray.Run() 的 [NSApp run] 同时泵送窗口与托盘。
	//
	// 关键修复（fix darwin SIGABRT）：创建菜单栏图标（systray.New → NSStatusBar）之前，
	// 必须先让 glaze 在主线程建窗——glaze.New 内部首行即 sharedApplication
	// （见 glaze webview_darwin.go NewWindow），由此建立 CoreGraphics(WindowServer) 连接。
	// 否则 systray 在 [NSStatusBar systemStatusBar] 阶段会因 CG 连接尚未初始化而命中
	// CGSConnectionByID 的 is_initialized 断言（SIGABRT: abort）。旧实现把 buildTray 放在
	// 上方通用分支（先于 openMainWindow）正是崩溃根因，故这里把 buildTray 挪到 openMainWindow 之后。
	if runtime.GOOS == "darwin" {
		// 1) 先在主线程初始化 AppKit/CG 连接（glaze 建窗，其首行 sharedApplication 即建立 CG 连接）。
		openMainWindow(a)
		// 2) 此时 CG 连接已建立，安全创建菜单栏图标（NSStatusBar 不再触发 is_initialized 断言）。
		tray = buildTray(a)
		trayInst = tray // 供 doQuit 移除托盘 / update_flow 系统通知使用
		if tray != nil {
			tray.Show()
		}
		// 3) 进入真正的事件循环（进程唯一的 [NSApp run]，同时泵送窗口与托盘）。
		if err := tray.Run(); err != nil {
			log.Fatalf("托盘运行失败: %v", err)
		}
		return
	}

	// UI 线程：glaze 要求独占 OS 线程运行消息循环；窗口关闭后可再次打开
	go func() {
		runtime.LockOSThread()
		// 记录本线程 TID 供 WebKit/JSC 信号拦截器（webkitsignal_linux_arm64.go）
		// 判断「当前线程是否 UI 线程」—— 只有 UI 线程才会进入 JSC，需要响应
		// JSC 的 GC 信号；其余 Go 线程收到信号直接忽略，避免 JSC 处理器污染
		// Go 协程上下文导致 GC 解栈崩溃。
		SetUIThreadID()
		for range openCh {
			runWindow(a)
		}
	}()

	if tray != nil {
		tray.Show()
		uiShow() // 启动即打开主窗口

		// Run 阻塞并泵托盘平台消息循环
		if err := tray.Run(); err != nil {
			log.Fatalf("托盘运行失败: %v", err)
		}
		return
	}

	// 无 SNI 托盘路径（gktray 已尝试 / 浮窗已弹出）：主窗口照常打开，主 goroutine 阻塞
	// 等待退出（托盘菜单「退出」经 doQuit→os.Exit 终止，或信号终止），绝不调用 tray.Show/Run。
	uiShow()
	select {}
}

// uiShow 显示主界面：窗口已存在则置前（还原/前台），否则请求新开窗口。
func uiShow() {
	// 浏览器兜底模式：用系统浏览器打开本地 WebUI。
	// 去重依据「浏览器进程是否仍存活」而非页面心跳——更可靠：只要浏览器窗口没关，
	// 无论怎么点「显示主界面」都只把已有窗口带到前台（同窗口名），绝不开第二个。
	if useBrowserUI() {
		ui.mu.Lock()
		url := ui.browserURL
		proc := ui.browserProc
		justOpened := time.Since(ui.lastOpen) < 10*time.Second // 首屏加载宽限期：页面还没发来首次心跳，但窗口确实已开
		ui.mu.Unlock()
		if url == "" {
			// 服务尚未起好，请主 UI 线程起一个（runWindowBrowser 会设置 browserURL/browserProc）。
			select {
			case openCh <- struct{}{}:
			default:
			}
			return
		}
		// 去重判据（满足任一即视为窗口仍开，只聚焦、不开新的）：
		//  1) 浏览器进程仍在运行（窗口未关）；
		//  2) 页面在最近 30s 内有心跳上报（覆盖 xdg-open 等启动进程会秒退的兜底浏览器）；
		//  3) 宽限期内（刚打开、首屏尚未发来首次心跳）。
		alive := browserAlive(proc) || justOpened
		if appInst != nil && appInst.UIAlive() {
			alive = true
		}
		if alive {
			raiseMainWindow()
			return
		}
		// 窗口确实已关闭 → 重新打开，并刷新记录
		profile := filepath.Join(config.Dir(), "ui-profile")
		cmd := openBrowser(url, profile, "", false)
		ui.mu.Lock()
		ui.browserProc = cmd
		ui.lastOpen = time.Now()
		ui.mu.Unlock()
		return
	}
	ui.mu.Lock()
	w := ui.w
	ui.mu.Unlock()
	if w != nil {
		bringToFrontWindow(w)
		return
	}
	select {
	case openCh <- struct{}{}:
	default: // 已有待处理请求，避免堆积窗口
	}
}

// runWindow 创建并运行一个主窗口（阻塞至窗口关闭）。
// 供 Windows/Linux 的独立 UI 线程调用。
func runWindow(a *app.App) {
	// 浏览器兜底模式：本进程不嵌入 glaze WebView，改用系统浏览器打开本地 WebUI，
	// 彻底规避 purego ARM64 的 GC 解栈崩溃（386 因 glaze 无 32 位 WebView2 支持同理）。
	if useBrowserUI() {
		runWindowBrowser(a)
		return
	}
	// 嵌入路径（glaze WebView，非 386 平台）：创建并运行主窗口，由 runMainWindowEmbedded
	// 封装，使 main 包不直接依赖 glaze 类型。386 下 useBrowserUI 恒为 true，本分支不可达。
	runMainWindowEmbedded(a)
}

// runWindowBrowser 浏览器兜底模式下的"主窗口"实现：起一个本地 HTTP 服务，用系统
// 浏览器打开其 URL；此后所有"显示主界面"请求都经 uiShow() 统一去重（进程存活则不重开）。
// 本函数会阻塞在 openCh 上，复用主 UI 线程，不创建任何 glaze WebView。
func runWindowBrowser(a *app.App) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		log.Printf("[ui] 本地监听失败: %v", e)
		return
	}
	srv := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	ui.mu.Lock()
	ui.w = nil // 浏览器模式无 glaze 窗口句柄
	ui.browserURL = "http://" + ln.Addr().String()
	ui.httpBase = ui.browserURL
	ui.mu.Unlock()

	a.SetBrowserMode(true) // 标记浏览器兜底模式 → 主页面注入心跳脚本（去重第二判据）

	url := ui.browserURL
	// 主窗口使用固定的独立 Chromium 用户目录：隔离配置，且防止启动进程被用户已有
	// 浏览器实例接管后秒退（否则进程判活失效、托盘再点会重复打开）。
	profile := filepath.Join(config.Dir(), "ui-profile")
	cmd := openBrowser(url, profile, "", false)
	ui.mu.Lock()
	ui.browserProc = cmd
	ui.lastOpen = time.Now()
	ui.mu.Unlock()
	if cmd != nil {
		// 后台回收：浏览器窗口关闭后 ProcessState 非 nil → browserAlive 判死，
		// 下次「显示主界面」即可重新打开（去重不再误判为"仍存活"）。
		go cmd.Wait()
	}
	log.Printf("[ui] 已用系统浏览器打开界面（linux/arm64 纯 purego WebKit 崩溃规避）: %s", url)

	// 复用主 UI 线程：后续 uiShow 触发的 openCh 都在此消费，去重逻辑集中在 uiShow。
	for range openCh {
		uiShow()
	}
}

// openMainWindow macOS 专用：在主线程创建主窗口，但不运行消息循环。
// 进程的唯一点 [NSApp run] 由 tray.Run() 提供；若此处也调用 w.Run() 会与 systray 的
// run loop 嵌套导致崩溃。窗口由 tray.Run 的 run loop 统一泵送（见 main()）。
// 嵌入路径依赖 glaze，封装在 openMainWindowEmbedded（embed_ui.go，非 386）；386 下
// useBrowserUI 恒为 true，macOS 也不会走到此分支（openMainWindowEmbedded 为空实现）。
func openMainWindow(a *app.App) {
	openMainWindowEmbedded(a)
}

// openAuxWindow 打开一个独立窗口（远程协助专用）。
//
// 与主窗口的三点不同：
//  1. 每个窗口一条自己的 OS 线程与消息循环（glaze 的 COM 公寓线程绑定）；
//  2. 不装"关闭即隐藏"——协助窗口是一次性的，关掉就该真释放；
//  3. 尺寸可缩放（HintNone 保留粗边框与最大化按钮）。
//
// 关闭的收尾由页面在 pagehide 时回调 /api/window/close 触发
// （glaze 只在"最后一个 owned 窗口"关闭时才自动结束消息循环，
// 而主窗口常驻，等它自己结束会永远等不到）。
func openAuxWindow(a *app.App, spec app.WindowSpec) error {
	if spec.Page == "" {
		spec.Page = "/remote.html"
	}
	if !strings.HasPrefix(spec.Page, "/") {
		spec.Page = "/" + spec.Page
	}
	if spec.Width <= 0 || spec.Height <= 0 {
		if s, err := app.LoadWindowState(); err == nil && s.Width > 0 && s.Height > 0 {
			spec.Width, spec.Height = s.Width, s.Height
		}
	}
	if spec.Width <= 0 {
		spec.Width = 1180
	}
	if spec.Height <= 0 {
		spec.Height = 820
	}
	if spec.Title == "" {
		spec.Title = "123go 远程协助"
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	auxMu.Lock()
	auxSeq++
	id := auxSeq
	auxMu.Unlock()

	sep := "?"
	if strings.Contains(spec.Page, "?") {
		sep = "&"
	}
	target := "http://" + ln.Addr().String() + spec.Page + sep + "win=" + strconv.FormatUint(id, 10)
	if spec.Fullscreen {
		if useBrowserUI() {
			target += "&fsb=1"
		} else {
			target += "&fs=1"
		}
	}

	// 浏览器兜底模式（见 useBrowserUI）：用系统浏览器打开独立窗口页面，不复用 glaze
	// WebView，规避 purego ARM64 的 GC 解栈崩溃。srv 已在函数开头启动，这里仅打开浏览器。
	// 每个独立窗口用各自的 Chromium 用户目录，保证互不接管、退出时各自独立可杀。
	if useBrowserUI() {
		profile := filepath.Join(config.Dir(), "ui-profile-aux-"+strconv.FormatUint(id, 10))
		openBrowser(target, profile, "", spec.Fullscreen)
		log.Printf("[ui] 已用系统浏览器打开独立窗口 #%d: %s", id, spec.Page)
		return nil
	}
	// 嵌入路径（glaze WebView，非 386 平台）：Windows 独立线程 / Linux 主线程投递 /
	// macOS 主线程。该路径依赖 glaze，已抽到 embed_ui.go；386 下走系统浏览器兜底
	// （见 auxWindowEmbedded，useBrowserUI 在 windows/386 恒为 true）。
	return auxWindowEmbedded(a, spec, target, srv, id)
}

// dispatchAuxWindowGTK 把独立窗口的创建投递到主窗口的 UI 线程（仅 Linux）。
//
// 关键点：投递过去的函数里**不调用 w.Run()**——主窗口的 Run() 循环
// （g_main_context_iteration）已经在服务同一个 GMainContext，再起一个
// 循环要么互抢要么冻死。窗口的销毁也必须回到 UI 线程（见 closeAuxWindow）。
//
// 返回 false 表示主窗口不存在（其 Run 循环无人泵消息，投递永远不执行），
// 调用方应落回"独立线程"方案——此时本线程是进程里唯一的 GTK 使用者，安全。

// closeAuxWindow 结束指定独立窗口的消息循环（页面关闭时回调）。

// toggleAuxFullscreen 独立窗口原生全屏切换（页面「全屏」按钮经 HTTP 调到这里）。
//
// 只在 Windows 上走原生路径：WebView2 的页面级 requestFullscreen 只作用于
// WebView 控件、不会带动外层窗口（glaze 没处理 ContainsFullScreenElementChanged）。
// Linux/darwin 返回错误，前端回退浏览器 Fullscreen API——WebKitGTK 会把
// 元素全屏自动作用到顶层 GtkWindow，页面自己就能全屏。
//
// Windows 上 SetWindowPos/SetWindowLongPtr 对其它线程的窗口是允许的，
// 不必回 UI 线程；GTK 则必须回 UI 线程（此处不实现，见上）。

// setAuxWindowTitle 更新指定独立窗口的原生标题（页面经 POST /api/window/title 调到这里）。
//
// 操作员独立窗口连接成功后把受控端机器码写进标题栏（如「123go 远程协助 · EC3B 1AB7 …」），
// 多台机器多个窗口时一眼分清谁是谁。
//
// 线程约束与窗口创建一致：Windows 的 SetWindowText 跨线程可用（同进程内投递 WM_SETTEXT），
// 直接调；Linux GTK / macOS AppKit 单线程，必须经主窗口 Dispatch 封送到 UI 线程——
// 与 dispatchAuxWindowGTK / closeAuxWindow 的处理方式保持一致。

// buildTray 构建系统托盘图标与菜单。菜单分为两部分：
//   - 本机受控端（子菜单）：打开受助设置/共享窗口（role=host），配置本机可被远程协助；
//   - 操作员端（子菜单）：打开独立操控窗口（role=viewer），连接管理选书签连受控端。
//     两个子菜单分别对应「本机作为被控方」与「本机作为操控方」两种角色，互不混用。
//     另有顶层工具项：显示主界面 / 开机启动 / 退出。
func buildTray(a *app.App) *systray.SystemTray {
	tray := systray.New()

	menu := systray.NewMenu()
	menu.Add("显示主界面", uiShow)
	menu.AddSeparator()

	// 本机受控端子菜单：受助设置窗口
	subHost := systray.NewMenu()
	subHost.Add("受助设置…", func() {
		if err := openAuxWindow(a, app.WindowSpec{Page: "/remote.html?role=host", Title: "123go 受助设置", Fullscreen: true}); err != nil {
			log.Printf("[ui] 打开受助设置窗口失败: %v", err)
		}
	})
	menu.AddSubmenu("本机受控端", subHost)

	// 操作员端子菜单：连接受控端（独立操控窗口）
	subOp := systray.NewMenu()
	subOp.Add("连接受控端…", func() {
		if err := openAuxWindow(a, app.WindowSpec{Page: "/remote.html?role=viewer", Title: "123go 远程协助", Fullscreen: true}); err != nil {
			log.Printf("[ui] 打开远程协助窗口失败: %v", err)
		}
	})
	menu.AddSubmenu("操作员端", subOp)

	menu.AddSeparator()
	// 开机启动：跨平台（Windows 注册表 Run / Linux autostart desktop / macOS LaunchAgents）
	var autoItem *systray.MenuItem
	autoItem = menu.AddCheckbox("开机启动", autoStartEnabled(), func() {
		want := !autoItem.IsChecked()
		if err := setAutoStart(want); err != nil {
			log.Printf("[tray] 设置开机启动失败: %v", err)
			autoItem.SetChecked(!want) // 回滚勾选状态
			return
		}
		autoItem.SetChecked(want)
		log.Printf("[tray] 开机启动已%s", map[bool]string{true: "启用", false: "关闭"}[want])
	})
	menu.AddSeparator()
	menu.Add("检查更新…", func() {
		go runUpdateCheck(true)
	})
	menu.AddSeparator()
	menu.Add("退出", doQuit)

	tray.SetIcon(iconPNG).
		SetTooltip("open123go 运维助手").
		SetMenu(menu)
	tray.OnClick(uiShow)
	return tray
}

// makeAlertIcon 在基础图标右上角绘制红点，生成「需要注意」的变体图标（纯 stdlib，无外部依赖）。
func makeAlertIcon(base []byte) []byte {
	img, err := png.Decode(bytes.NewReader(base))
	if err != nil {
		return base
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	cx, cy, r := w-7, 7, 6
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx, dy := x-cx, y-cy
			if dx*dx+dy*dy <= r*r {
				out.SetRGBA(x, y, color.RGBA{R: 240, G: 48, B: 48, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return base
	}
	return buf.Bytes()
}

// isGnomeDesktop 判断当前桌面是否为 GNOME 系列（含 Ubuntu 默认 GNOME 与旧 Unity）。
// 这类桌面自 3.26 起移除了 XEmbed 系统托盘，GtkStatusIcon 永不渲染，必须走 SNI/AppIndicator；
// 而 UKUI / DDE / XFCE / MATE 等仍渲染 XEmbed，可安全使用 GtkStatusIcon 兜底。
func isGnomeDesktop() bool {
	for _, key := range []string{"XDG_CURRENT_DESKTOP", "DESKTOP_SESSION", "GDMSESSION"} {
		v := strings.ToLower(os.Getenv(key))
		if strings.Contains(v, "gnome") || strings.Contains(v, "ubuntu") || strings.Contains(v, "unity") {
			return true
		}
	}
	return false
}

// buildTrayRemoteSubmenu / refreshTraySessions / openTrayRemoteAt 已移除（2026-10-04）：
// 旧「远程协助」子菜单用固定槽位列活动会话，点击只是打开一个裸 remote.html，
// 既没有会话管理也没有携带目标会话参数，用户无法用它完成任何连接——属于
// 「多余的、没法使用的独立窗口」。托盘现仅保留单个「远程协助…」入口，
// 打开自带「连接管理」（书签直连）的独立窗口。
