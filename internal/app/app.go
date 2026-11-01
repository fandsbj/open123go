// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package app 组装桌面 UI 的本地 HTTP 服务（由 glaze WebView 承载）
// 与 AI 安全接口（仅供智能体调用的独立回环监听）。
package app

import (
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"open123go/internal/clientdb"
	"open123go/internal/config"
	"open123go/internal/secret"
	"open123go/internal/sshx"
	"open123go/internal/version"
)

// App 应用主体。
type App struct {
	cfg   *config.Config
	mgr   *sshx.Manager
	rdcli *RdcliManager     // 屏幕协助（rdcli）会话管理：受助机采集 + 操作员接入
	files *FileShareManager // 文件传输（受助机对外共享目录）
	web   fs.FS             // 内嵌前端资源（web/ 目录）
	db    *clientdb.DB      // 本地 SQLite（会话管理 + 运维审计），可为 nil

	clip       *Clipboard  // 剪贴板（远程/本地文件交换）
	enc        encBridge   // 浏览器编码桥（WebCodecs，供 H.264/H.265/VP9 编码）
	profilesMu sync.Mutex  // 保护 cfg.Profiles 的并发读写
	loginMu    sync.Mutex  // 防止并发登录（连点导致多个登录请求同时发起）
	secretInfo secret.Info // 凭据加密后端信息（UI 展示/诊断用）

	browserMode   bool       // 是否运行在「系统浏览器兜底」模式（用于注入心跳脚本）
	hbMu          sync.Mutex // 保护 lastHeartbeat
	lastHeartbeat time.Time  // UI 主窗口最近一次心跳时间（用于「只开一个窗口」去重）

	extraRoutesMu sync.Mutex
	extraRoutes   []extraRoute // 主包经 AddRoute 注入的额外路由，Handler() 每次重建时合并

}

// extraRoute 为 AddRoute 注入的额外 HTTP 路由。
type extraRoute struct {
	pattern string
	h       http.HandlerFunc
}

// New 创建应用实例。webFS 为 embed.FS 的 web 子目录。
func New(cfg *config.Config, webFS fs.FS) *App {
	a := &App{
		cfg:   cfg,
		mgr:   sshx.NewManager(config.KnownHostsPath()),
		rdcli: NewRdcliManager(),
		files: NewFileShareManager(),
		web:   webFS,
		clip:  NewClipboard(),
	}
	// 凭据加密：主密钥按平台托管（Windows DPAPI / 0600 密钥文件 / 口令派生）。
	sealer, info := config.Sealer()
	a.secretInfo = info
	if !sealer.Enabled() {
		log.Printf("[secret] 凭据加密不可用，将按明文保存: %s", info.Err)
	} else {
		log.Printf("[secret] 凭据加密已启用: %s (%s)", info.Label, info.KeyID)
	}
	// 打开本地 SQLite（会话管理 + 运维审计）。失败仅记录，不影响主流程。
	if db, err := clientdb.Open(""); err != nil {
		log.Printf("[clientdb] 本地数据库打开失败，审计/会话持久化不可用: %v", err)
	} else {
		a.db = db
		if err := db.UseSealer(sealer); err != nil {
			log.Printf("[clientdb] 存量凭据加密迁移失败: %v", err)
		}
		// 旧版把书签存在 config.json（明文）。首次迁入本地库后清除配置里的副本，
		// 避免两处凭据并存导致"改了不生效"。
		if n := db.LegacyImported(); n > 0 {
			cfg.Profiles = nil
			if err := cfg.Save(); err != nil {
				log.Printf("[config] 清除已迁移的旧 profiles 失败: %v", err)
			}
			log.Printf("[config] 已把 %d 条旧版连接配置迁入本地库并从 config.json 移除", n)
		}
	}
	return a
}

// SecretInfo 返回凭据加密后端信息（backend/label/key_id/path/error）。
func (a *App) SecretInfo() secret.Info { return a.secretInfo }

// DB 返回本地数据库（可能为 nil）。
func (a *App) DB() *clientdb.DB { return a.db }

// SetBrowserMode 标记是否运行在「系统浏览器兜底」模式，影响是否向主页面注入心跳脚本。
func (a *App) SetBrowserMode(on bool) { a.browserMode = on }

// MarkUIHeartbeat 由主窗口页面定时调用，标记 UI 主窗口仍存活。
// 「显示主界面」被反复点击时，只要窗口仍存活就不应再开新窗口。
func (a *App) MarkUIHeartbeat() {
	a.hbMu.Lock()
	a.lastHeartbeat = time.Now()
	a.hbMu.Unlock()
}

// UIAlive 返回 UI 主窗口是否在最近 30s 内被心跳过（即窗口仍打开）。
func (a *App) UIAlive() bool {
	a.hbMu.Lock()
	defer a.hbMu.Unlock()
	return time.Since(a.lastHeartbeat) < 30*time.Second
}

// Rdcli 返回屏幕协助会话管理器（供 main 包访问托盘等所需的活动会话列表）。
func (a *App) Rdcli() *RdcliManager { return a.rdcli }

// audit 写一条运维审计日志（db 不可用时静默跳过）。
func (a *App) audit(atype, target, detail, result, session string) {
	if a.db == nil {
		return
	}
	if err := a.db.Audit(atype, target, detail, result, session); err != nil {
		log.Printf("[audit] 写入失败: %v", err)
	}
}

// Handler 构建 UI 主服务的路由。
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()

	// 静态资源（xterm.js 等已本地化，离线可用）。
	// webFS 为 nil 时（集成测试/裁剪构建）退化为 404，避免 http.FS(nil) 触发空指针 panic，
	// 使未命中的路由（例如已下线的旧 VNC/RDP 端点）能如实返回 404。
	var fileServer http.Handler
	if a.web == nil {
		fileServer = http.NotFoundHandler()
	} else {
		// charsetFS 强制给文本类静态响应补上 charset=utf-8，
		// 杜绝 WebView 在极少数情况下把 UTF-8 中文误判为其它编码而乱码
		// （托盘检查更新通知、本机审批弹窗等中文 UI 的兜底保险）。
		fileServer = charsetFS{http.FileServer(http.FS(a.web))}
	}
	// 浏览器兜底模式下，向主页面注入心跳脚本：页面定时回 ping，
	// 让进程知道「主窗口仍打开」，从而「显示主界面」被反复点击时不再开新窗口。
	// 这是「进程存活」去重之外的第二判据，覆盖 xdg-open 等非 Chromium 兜底浏览器
	// （其启动进程会立即退给已存在的浏览器，纯进程判活失效）。
	if a.browserMode {
		fileServer = a.wrapUIHeartbeat(fileServer)
	}
	mux.Handle("/", fileServer)

	// UI 主窗口心跳端点：浏览器兜底模式下页面定时调用，标记窗口仍存活。
	mux.HandleFunc("GET /api/ui/heartbeat", a.handleUIHeartbeat)

	// 浮窗托盘（系统无可用托盘时的可见入口）控制端点。
	mux.HandleFunc("POST /api/tray/show", a.handleTrayShow)
	mux.HandleFunc("POST /api/tray/quit", a.handleTrayQuit)

	// 界面设置（风格主题等，持久化到 ~/.123go/config.json）
	mux.HandleFunc("GET /api/settings", a.handleGetSettings)
	mux.HandleFunc("POST /api/settings", a.handleUpdateSettings)

	// 会话管理
	mux.HandleFunc("POST /api/sessions", a.handleCreateSession)
	mux.HandleFunc("GET /api/sessions", a.handleListSessions)
	mux.HandleFunc("DELETE /api/sessions/{id}", a.handleCloseSession)
	mux.HandleFunc("GET /api/session/status", a.handleSessionStatus)

	// WebSocket 终端
	mux.HandleFunc("GET /api/term", a.handleTerm)

	// SFTP REST
	mux.HandleFunc("GET /api/sftp/ls", a.handleSftpList)
	mux.HandleFunc("GET /api/sftp/cwd", a.handleSftpCwd)
	mux.HandleFunc("GET /api/sftp/download", a.handleSftpDownload)
	mux.HandleFunc("POST /api/sftp/upload", a.handleSftpUpload)
	mux.HandleFunc("POST /api/sftp/upload-local", a.handleSftpUploadLocal)
	mux.HandleFunc("POST /api/sftp/download-local", a.handleSftpDownloadLocal)
	mux.HandleFunc("POST /api/sftp/mkdir", a.handleSftpMkdir)
	mux.HandleFunc("POST /api/sftp/delete", a.handleSftpDelete)
	mux.HandleFunc("GET /api/sftp/exists", a.handleSftpExists)
	mux.HandleFunc("GET /api/sftp/stat", a.handleSftpStat)
	mux.HandleFunc("POST /api/sftp/rename", a.handleSftpRename)
	mux.HandleFunc("POST /api/sftp/chmod", a.handleSftpChmod)
	mux.HandleFunc("GET /api/sftp/read-text", a.handleSftpReadText)

	// 独立窗口（把远程协助搬到自己的窗口里，可缩放、可最大化）
	mux.HandleFunc("POST /api/window/open", a.handleWindowOpen)
	mux.HandleFunc("GET /api/window/size", a.handleWindowSize)
	mux.HandleFunc("POST /api/window/size", a.handleWindowSize)
	mux.HandleFunc("POST /api/window/close", a.handleWindowClose)
	mux.HandleFunc("POST /api/window/fullscreen", a.handleWindowFullscreen)
	mux.HandleFunc("POST /api/window/title", a.handleWindowTitle)

	// 屏幕协助（rdcli：纯 Go 采集 + 帧差分 + 自适应码率 + 端到端加密 + 键鼠注入）
	mux.HandleFunc("GET /api/remote/capabilities", a.handleRemoteCapabilities)
	mux.HandleFunc("GET /api/remote/relaycheck", a.handleRelayCheck)
	// 构建版本号（build_all.sh 注入 git 短哈希）：前端页面角落显示，用于一眼分辨
	// 「运行的客户端/服务端是新是旧」——多轮生产缺陷的根因都是旧构建未替换。
	mux.HandleFunc("GET /api/version", a.handleVersion)
	// 中继地址的就地配置（界面「⚙ 中继设置」；信令地址由账户服务端登录后自动下发，
	// 此端点保留 signal_url 仅供自托管/调试兜底）——避免用户只能手改 config.json
	mux.HandleFunc("GET /api/remote/config", a.handleRemoteConfigGet)
	mux.HandleFunc("POST /api/remote/config", a.handleRemoteConfigPost)
	// 用一次性注册码换设备凭据（取代"把同一串口令手抄到三处"）
	mux.HandleFunc("POST /api/remote/enroll", a.handleRemoteEnroll)
	mux.HandleFunc("POST /api/remote/share", a.handleShareStart)
	mux.HandleFunc("POST /api/remote/share/stop", a.handleShareStop)
	mux.HandleFunc("GET /api/remote/share/status", a.handleShareStatus)
	// 共享进行中实时切换受助机侧「键盘 / 鼠标」勾选
	mux.HandleFunc("POST /api/remote/input-policy", a.handleInputPolicy)
	// 共享中实时设置输出分辨率模式（自适应 / 固定）
	mux.HandleFunc("POST /api/remote/resolution", a.handleRemoteResolution)
	mux.HandleFunc("GET /api/remote/viewer", a.handleViewerWS)
	mux.HandleFunc("POST /api/remote/viewer/reconnect", a.handleViewerReconnect)
	mux.HandleFunc("GET /api/remote/events", a.handleHostEventsWS)
	// 浏览器编码桥：受助机页面用 WebCodecs 做 H.264/H.265/VP9 编码
	mux.HandleFunc("GET /api/remote/enc", a.handleRemoteEncWS)

	// 文件传输（中继子通道，与屏幕通道并存）
	mux.HandleFunc("POST /api/remote/file/host", a.handleRemoteFileHost)
	mux.HandleFunc("POST /api/remote/file/host/stop", a.handleRemoteFileHostStop)
	mux.HandleFunc("GET /api/remote/file", a.handleRemoteFile)
	// 接收 inbox：查询 / 打开 / 清理（前端“收到的文件”面板）
	mux.HandleFunc("GET /api/remote/file/inbox", a.handleRemoteFileInbox)
	mux.HandleFunc("POST /api/remote/file/inbox/clean", a.handleRemoteFileInboxClean)
	mux.HandleFunc("POST /api/remote/file/inbox/open", a.handleRemoteFileInboxOpen)
	// 双向文件传输：反向通道（操作员共享本机目录、受助机浏览操作员文件）
	mux.HandleFunc("POST /api/remote/opfile/host", a.handleRemoteOpFileHost)
	mux.HandleFunc("POST /api/remote/opfile/host/stop", a.handleRemoteOpFileHostStop)
	mux.HandleFunc("GET /api/remote/opfile", a.handleRemoteOpFile)

	// 连接配置（书签）持久化
	mux.HandleFunc("GET /api/profiles", a.handleListProfiles)
	mux.HandleFunc("POST /api/profiles", a.handleUpsertProfile)
	mux.HandleFunc("DELETE /api/profiles/{name}", a.handleDeleteProfile)

	// 会话管理（SQLite 本地库，支持增删改查）
	mux.HandleFunc("GET /api/connsessions", a.handleListConnSessions)
	mux.HandleFunc("POST /api/connsessions", a.handleUpsertConnSession)
	mux.HandleFunc("DELETE /api/connsessions/{name}", a.handleDeleteConnSession)
	mux.HandleFunc("GET /api/remotesessions", a.handleListRemoteSessions)
	mux.HandleFunc("POST /api/remotesessions", a.handleUpsertRemoteSession)
	mux.HandleFunc("DELETE /api/remotesessions/{name}", a.handleDeleteRemoteSession)

	// 运维审计日志
	mux.HandleFunc("GET /api/audit", a.handleAuditList)
	mux.HandleFunc("DELETE /api/audit", a.handleAuditClear)

	// 剪贴板（远程/本地文件交换）
	mux.HandleFunc("POST /api/clipboard/set", a.handleClipboardSet)
	mux.HandleFunc("GET /api/clipboard", a.handleClipboardGet)
	mux.HandleFunc("POST /api/clipboard/paste", a.handleClipboardPaste)
	mux.HandleFunc("POST /api/clipboard/paste-local", a.handleClipboardPasteLocal)
	mux.HandleFunc("GET /api/clipboard/os-files", a.handleClipboardOSFiles)
	mux.HandleFunc("POST /api/clipboard/upload-os", a.handleClipboardUploadOS)
	// 系统剪贴板文本：由 Go 原生读写，前端不再调用 navigator.clipboard.readText
	// （WebView2 对剪贴板读取会弹出「想要查看复制到剪贴板的文本和图像」权限框）
	mux.HandleFunc("GET /api/clipboard/os-text", a.handleClipboardOSText)
	mux.HandleFunc("POST /api/clipboard/os-text", a.handleSetClipboardOSText)

	// 本地文件系统（操作员本机）
	mux.HandleFunc("GET /api/local/ls", a.handleLocalList)
	mux.HandleFunc("GET /api/local/drives", a.handleLocalDrives)
	mux.HandleFunc("GET /api/local/exists", a.handleLocalExists)
	mux.HandleFunc("GET /api/local/download", a.handleLocalDownload)
	mux.HandleFunc("POST /api/local/delete", a.handleLocalDelete)

	// 合并主包经 AddRoute 注入的额外路由（在线升级等）；每次 Handler() 重建都重新合并，
	// 避免重复注册已存在的基线路由导致 panic。
	a.extraRoutesMu.Lock()
	for _, r := range a.extraRoutes {
		mux.HandleFunc(r.pattern, r.h)
	}
	a.extraRoutesMu.Unlock()

	return logMiddleware(mux)
}

// uiHeartbeatScript 注入到主页面：仅主界面（index.html）定时回 ping /api/ui/heartbeat，
// 让进程知道「主窗口仍打开」，从而「显示主界面」被反复点击时不再开新窗口。
const uiHeartbeatScript = `<script>
(function(){
  var p = location.pathname;
  if (p === '/' || p === '/index.html') {
    function beat(){ try{ fetch('/api/ui/heartbeat',{cache:'no-store'}); }catch(e){} }
    beat(); // 立即上报一次，避免首屏加载期间被误判为窗口未开
    setInterval(beat, 5000);
  }
})();
</script>
`

// handleUIHeartbeat 记录主窗口存活心跳。
func (a *App) handleUIHeartbeat(w http.ResponseWriter, r *http.Request) {
	a.MarkUIHeartbeat()
	w.WriteHeader(http.StatusNoContent)
}

// wrapUIHeartbeat 仅对主页面（/ 与 /index.html）注入心跳脚本；其余路由透传。
// 直接读 a.web 内的 index.html 并追加脚本，避免破坏文件服务器的 ETag/目录逻辑。
func (a *App) wrapUIHeartbeat(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/index.html") {
			data, err := fs.ReadFile(a.web, "index.html")
			if err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Write(data)
				w.Write([]byte(uiHeartbeatScript))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// logMiddleware 简单请求日志。
func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("[http] %s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

// handleVersion 返回构建版本号（build_all.sh 以 -ldflags -X 注入 git 短哈希）。
// 前端页面角落显示，用于肉眼分辨「当前运行的是新构建还是旧构建」——
// 多轮生产缺陷（付费无反应/手机号未回显/详情无反应）根因均为旧构建未替换。
func (a *App) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": version.Build, "app_version": version.AppVersion})
}

// AddRoute 注册额外 HTTP 路由（主包用其注入在线升级等端点）。
func (a *App) AddRoute(pattern string, h http.HandlerFunc) {
	a.extraRoutesMu.Lock()
	a.extraRoutes = append(a.extraRoutes, extraRoute{pattern: pattern, h: h})
	a.extraRoutesMu.Unlock()
}

// writeJSON 统一 JSON 响应。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// httpError 统一错误响应。
func httpError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// charsetFS 包装静态文件服务，强制给文本类响应补上 charset=utf-8，
// 作为本机中文 UI（托盘检查更新通知、审批弹窗等）的编码兜底保险。
type charsetFS struct{ h http.Handler }

// ServeHTTP 让底层文件服务先写 Content-Type，再在首字节写出前补上 charset。
func (c charsetFS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.h.ServeHTTP(&charsetWriter{ResponseWriter: w}, r)
}

// charsetWriter 拦截响应头，对文本类内容统一追加 "; charset=utf-8"。
type charsetWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *charsetWriter) ensureCharset() {
	if w.wrote {
		return
	}
	ct := w.Header().Get("Content-Type")
	if ct == "" || strings.Contains(ct, "charset=") {
		return
	}
	if strings.HasPrefix(ct, "text/") ||
		strings.HasPrefix(ct, "application/json") ||
		strings.HasPrefix(ct, "application/javascript") {
		w.Header().Set("Content-Type", ct+"; charset=utf-8")
	}
}

func (w *charsetWriter) WriteHeader(code int) {
	w.ensureCharset()
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *charsetWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.ensureCharset()
		w.wrote = true
	}
	return w.ResponseWriter.Write(b)
}

// Flush 透传，避免破坏底层文件服务的流式传输（如有）。
func (w *charsetWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
