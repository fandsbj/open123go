// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"open123go/internal/netx"
	"open123go/internal/rdcli/signal"
	"open123go/internal/remote"
)

// ---- 文件传输（中继子通道，与屏幕通道并存） ----

// FileShareManager 管理本机对外共享的目录（文件传输受助端）的生命周期。
// cancels 的值包一层 cancelSlot 指针：Go 的 func 值只能与 nil 比较，
// 无法直接做身份比对；用槽位指针的相等性判断「这条 cancel 是否还是当前登记者」。
type FileShareManager struct {
	mu      sync.Mutex
	cancels map[string]*cancelSlot
}

type cancelSlot struct{ cancel context.CancelFunc }

// NewFileShareManager 创建共享管理器。
func NewFileShareManager() *FileShareManager {
	return &FileShareManager{cancels: map[string]*cancelSlot{}}
}

// start 登记一个共享；同一会话码重复发起时先停掉旧的，避免两个 host 抢同一配对槽位。
// 返回本次登记的槽位，供接收端退出时 release 做身份比对。
func (m *FileShareManager) start(code string, cancel context.CancelFunc) *cancelSlot {
	slot := &cancelSlot{cancel: cancel}
	m.mu.Lock()
	old := m.cancels[code]
	m.cancels[code] = slot
	m.mu.Unlock()
	if old != nil {
		old.cancel()
	}
	return slot
}

func (m *FileShareManager) stop(code string) {
	m.mu.Lock()
	slot := m.cancels[code]
	delete(m.cancels, code)
	m.mu.Unlock()
	if slot != nil {
		slot.cancel()
	}
}

// release 仅当 code 仍登记着本槽位时才清理。为什么必须有身份校验——
// 同一 token 重复 start（重新共享/操作员重连都会重跑 startFileInboxAuto）时，
// start 先 cancel 旧 ctx：旧接收端的 HostFile 随即返回，若它在收尾时无条件 stop(code)，
// stop 查表拿到的是【新接收端】的槽位，会把刚接棒的接收端当场杀掉——
// 表现为“重连/重共享之后，双向文件传输全部等不到对方（接收端早已死亡）”。
// 用槽位指针比对保证：只有登记者本人退出才清槽，后来者不受牵连。
func (m *FileShareManager) release(code string, slot *cancelSlot) {
	if slot == nil {
		return
	}
	m.mu.Lock()
	mine := m.cancels[code] == slot
	if mine {
		delete(m.cancels, code)
	}
	m.mu.Unlock()
	if mine {
		slot.cancel()
	}
}

func (m *FileShareManager) active(code string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.cancels[code]
	return ok
}

// handleRelayCheck 检查远程协助服务端（rdcli 信令 hbbs）连通性**与凭据有效性**。
//
// 画面通道与文件通道都在建立前依赖它下发中继地址，所以页面加载即检查，
// 而不是等用户点了“开始共享”才发现服务端根本连不上。
//
// 这里刻意打的是需要鉴权的 /api/verify，而不是 /api/health：
// /api/health 为了存活探测/负载均衡刻意不鉴权，它只能证明“服务在”，证明不了
// “凭据有效”。只打 health 会出现**误导性绿灯**——服务端要求鉴权而本机凭据被吊销
// 时界面照样显示已连接，直到真正开会话才在 /api/register 上 401。
func (a *App) handleRelayCheck(w http.ResponseWriter, r *http.Request) {
	base := strings.TrimRight(a.cfg.Rdcli.SignalURL, "/")
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	// 账户令牌被信令侧拒绝时自动回退设备凭据（与建会话行为一致）；
	// 来源按**实际采用**的凭据判定，否则徽标说的和实际用的可能不是同一份。
	credential := a.rdcliCredential()
	source := a.rdcliSourceOf(credential)
	if base == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "未配置信令地址（rdcli.signal_url）"})
		return
	}
	resp := map[string]any{
		"signal_url":      base,
		"auth_configured": credential != "",
		"auth_source":     source,
	}
	cli := signal.NewClient(base, credential)
	cli.HTTP = netx.NewClient(5 * time.Second)

	authRequired, err := cli.Verify(ctx)
	switch {
	case err == nil:
		resp["ok"] = true
		resp["verified"] = true
		resp["auth_required"] = authRequired
		switch {
		case authRequired && source == AuthSourceDevice:
			resp["hint"] = "已用本机设备凭据通过服务端校验。"
		case authRequired:
			resp["hint"] = "服务端启用了共享口令，本机口令已校验通过。"
		default:
			resp["hint"] = "服务端未启用鉴权（任何客户端均可连接，建议公网部署时开启注册或设置 -auth）。"
		}

	case errors.Is(err, signal.ErrAuthMismatch):
		// 最需要说清楚的一种失败：服务在、网络通，纯粹是凭据问题。
		// 账户令牌失效、设备凭据被吊销、口令写错的处理方式完全不同，必须分开提示。
		resp["ok"] = false
		resp["auth_mismatch"] = true
		resp["auth_required"] = true
		switch {
		case source == AuthSourceDevice:
			resp["error"] = "设备凭据未通过服务端校验（可能已被吊销）"
			resp["hint"] = "重新激活：若已配置「共享口令」点「激活本机」即可自助注册；" +
				"否则用管理员签发的一次性注册码重新激活（注册码在服务端日志里，一次性有效）。"
		default:
			resp["error"] = "服务端要求鉴权，本机未配置任何凭据或口令"
			resp["hint"] = "在「共享口令」填入与 123go-relay -auth 完全相同的口令后保存，" +
				"即可免注册码自助注册；或用服务端日志里的一次性注册码点「激活本机」。"
		}

	case errors.Is(err, signal.ErrVerifyUnsupported):
		// 旧版服务端没有 /api/verify：只能退回只探存活，并如实说明"未校验凭据"。
		resp["verified"] = false
		herr := probeHealth(base)
		if herr == nil {
			resp["ok"] = true
			resp["auth_required"] = nil
			resp["hint"] = "服务端版本较旧（无 /api/verify），只能确认服务存活，未能校验凭据。" +
				"建议与服务端同步升级。"
			break
		}
		resp["ok"] = false
		if errors.Is(herr, signal.ErrNotSignalService) {
			markNotSignalService(resp, base)
			break
		}
		resp["error"] = fmt.Sprintf("信令服务不可达: %v", herr)
		resp["hint"] = "核对地址与端口；服务端是否已启动、安全组是否放行；" +
			"若走的是 nginx 路径前缀反代，确认前缀与 location 完全一致（含结尾斜杠写法）。"

	case errors.Is(err, signal.ErrNotSignalService):
		// 443 已被别的站点占用、又漏写路径前缀时的典型症状：
		// 地址能连通（甚至是 200），但应答不是本服务的。
		resp["ok"] = false
		markNotSignalService(resp, base)

	default:
		resp["ok"] = false
		resp["error"] = fmt.Sprintf("信令服务不可达: %v", err)
		resp["hint"] = "核对地址与端口；服务端是否已启动、安全组是否放行。"
	}
	writeJSON(w, http.StatusOK, resp)
}

// markNotSignalService 标注「地址连得通，但应答不是 123go 信令服务」。
//
// 这是复用已有域名 443 时最容易踩的坑：nginx 上同域名的其它站点也有 /api/ 路由，
// 地址少写了路径前缀就会打到那边，出现一个看起来「通」实则无效的结果。
// 提示要直接指向修法（补前缀），而不是笼统说「不可达」。
func markNotSignalService(resp map[string]any, base string) {
	resp["not_signal"] = true
	resp["error"] = signal.ErrNotSignalService.Error()
	resp["hint"] = fmt.Sprintf("当前地址 %s 的应答里没有 auth_required 字段。"+
		"若 443 已被其它站点占用、你是在它上面挂路径反代的，请把地址补成带前缀的形式"+
		"（例如 https://你的域名/relay，前缀必须与 nginx 的 location 一致）。", base)
}

// probeHealth 只探存活的回退路径（旧服务端）。返回 nil 表示服务在。
//
// 不只看状态码：必须确认响应体是 123go 信令的形态（带 auth_required 字段）。
// 否则「复用了已有域名的 443、却漏写 nginx 路径前缀」时会打到同域名的其它站点，
// 那边 /api/health 可能返回 200，于是给出一个假的「已连接（未校验口令）」。
func probeHealth(base string) error {
	cli := netx.NewClient(5 * time.Second)
	r, err := cli.Get(base + "/api/health")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("健康检查返回 %d", r.StatusCode)
	}
	var v struct {
		AuthRequired *bool `json:"auth_required"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&v); err != nil || v.AuthRequired == nil {
		return signal.ErrNotSignalService
	}
	return nil
}

// fileToken 把屏幕会话 ID 映射为文件子通道的中继令牌（受助机共享、操作员浏览）。
//
// 文件通道与屏幕通道共用同一台中继，但令牌必须不同（否则两端会互相抢配对）。
// 屏幕令牌就是 sessionID 本身；文件令牌在它后面加 "-file" 后缀，二者天然区分，
// 又都锚定到同一次协助，保证操作员浏览的是"他正在操控的那台机器"的目录。
func fileToken(sessionID string) string { return sessionID + "-file" }

// fileTokenOp 反向文件子通道令牌：操作员共享本机目录、受助机浏览操作员文件。
//
// 与 fileToken 共用同一屏幕会话 ID，但通道名不同（-opfile），因此两条文件通道
// 互不干扰——受助机既能把文件给操作员（正向），也能从操作员那里取文件（反向），
// 实现真正的双向传输。反向通道同样只跟本次屏幕会话绑定，多主机下互不串台。
func fileTokenOp(sessionID string) string { return sessionID + "-opfile" }

// startFileHost 起动某条文件子通道的“接收端”：在指定通道上经中继接收对端推送的文件，
// 落到本机临时 inbox（os.TempDir()/123go-inbox/<会话ID>），每批收完写入系统剪贴板（剪切）。
// 不再提供远端目录列举（列目录在跨网络/权限场景下极不稳，已彻底移除）。
// reverse=false 为正向（受助机接收，操作员发送）；reverse=true 为反向（操作员接收，受助机发送）。
// 令牌在 sessionID 后加 "-file" / "-opfile" 后缀区分两条通道。
// 请求体：{machine_code, session_id, token}；token 可空（服务端 AuthFunc 对空 token 放行）。
func (a *App) startFileHost(w http.ResponseWriter, r *http.Request, reverse bool) {
	var req struct {
		MachineCode string `json:"machine_code"`
		SessionID   string `json:"session_id"`
		Token       string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MachineCode == "" || req.SessionID == "" {
		httpError(w, http.StatusBadRequest, "参数缺失（需要 machine_code 与 session_id）")
		return
	}
	if a.cfg.Rdcli.RelayURL == "" {
		httpError(w, http.StatusBadRequest, "未配置中继地址（rdcli.relay_url）")
		return
	}
	ft := fileToken(req.SessionID)
	if reverse {
		ft = fileTokenOp(req.SessionID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	slot := a.files.start(ft, cancel)
	go func() {
		err := remote.HostFile(ctx, a.cfg.Rdcli.RelayURL, ft, a.rdcliCredential(), a.onFilesReceived(ft))
		// 必须用 release（身份比对）而非 stop：同 token 被重新共享时，本 goroutine
		// 会因旧 ctx 被取消而返回，此刻表里登记的已是【新接收端】的槽位，
		// 无条件 stop 会把刚接棒的新接收端当场杀掉（双向传输随后全部等不到对方）。
		a.files.release(ft, slot)
		if err != nil && ctx.Err() == nil {
			log.Printf("[remote] 文件接收端 %s 中断: %v", ft, err)
		}
	}()
	a.audit("remote_file_receive", req.MachineCode, ft, "ok", req.SessionID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "machine_code": req.MachineCode, "session_id": req.SessionID, "reverse": reverse, "inbox": remote.InboxDir(ft)})
}

// onFilesReceived 一批文件收完的统一收尾：写入系统剪贴板（剪切），并把真实结果
// 回填到接收进度（RecvSnapshot → /api/remote/file/inbox），让前端「收到的文件」
// 面板动态提示成功/失败——取代早期写死的「已自动放入剪贴板」静态文案。
// 剪贴板不受支持的平台（如 macOS）会返回错误，此时由“打开接收目录”兜底。
func (a *App) onFilesReceived(ft string) func([]string) {
	return func(paths []string) {
		if len(paths) == 0 {
			return
		}
		if e := setOSClipboardFilesCut(paths); e != nil {
			log.Printf("[remote] 文件已接收但无法写入系统剪贴板(%v)，请打开接收目录手动复制: %v", e, paths)
			remote.SetClipboardStatus(ft, false, e.Error())
		} else {
			log.Printf("[remote] 已将 %d 个接收文件写入系统剪贴板（剪切），可在任意目录 Ctrl+V 粘贴", len(paths))
			remote.SetClipboardStatus(ft, true, "")
		}
	}
}

// startFileInboxAuto 在屏幕共享建立时自动起动对应文件接收端（无需用户手动点“开始共享”）。
func (a *App) startFileInboxAuto(sessionID string, reverse bool) {
	ft := fileToken(sessionID)
	if reverse {
		ft = fileTokenOp(sessionID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	slot := a.files.start(ft, cancel)
	go func() {
		err := remote.HostFile(ctx, a.cfg.Rdcli.RelayURL, ft, a.rdcliCredential(), a.onFilesReceived(ft))
		// 同 startFileHost：必须身份比对手工释放，防止旧接收端退出时误杀新接收端。
		a.files.release(ft, slot)
		if err != nil && ctx.Err() == nil {
			log.Printf("[remote] 文件接收端 %s 中断: %v", ft, err)
		}
	}()
}

// handleRemoteFileHost 受助机侧：把本机目录经中继共享给操作员（正向通道）。
// 文件通道跟随当前屏幕共享的「机器码 + 会话 ID」，多主机下互不串台。
func (a *App) handleRemoteFileHost(w http.ResponseWriter, r *http.Request) {
	a.startFileHost(w, r, false)
}

// handleRemoteOpFileHost 操作员侧：把本机目录经中继共享给受助机（反向通道）。
// 操作员需在「操作员·接入协助」连上某次会话后才能共享，session_id 取自该会话。
func (a *App) handleRemoteOpFileHost(w http.ResponseWriter, r *http.Request) {
	a.startFileHost(w, r, true)
}

// stopFileHost 停止本机在指定文件子通道上的目录共享。
// reverse=false 停正向，reverse=true 停反向。请求体：{machine_code, session_id}
func (a *App) stopFileHost(w http.ResponseWriter, r *http.Request, reverse bool) {
	var req struct {
		MachineCode string `json:"machine_code"`
		SessionID   string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		httpError(w, http.StatusBadRequest, "参数缺失（需要 session_id）")
		return
	}
	ft := fileToken(req.SessionID)
	if reverse {
		ft = fileTokenOp(req.SessionID)
	}
	a.files.stop(ft)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRemoteFileHostStop 停止受助机正向文件共享。
func (a *App) handleRemoteFileHostStop(w http.ResponseWriter, r *http.Request) {
	a.stopFileHost(w, r, false)
}

// handleRemoteOpFileHostStop 停止操作员反向文件共享。
func (a *App) handleRemoteOpFileHostStop(w http.ResponseWriter, r *http.Request) {
	a.stopFileHost(w, r, true)
}

// serveFileViewer 操作员或受助机作为 viewer 经中继浏览对端共享的目录。
// reverse=false 为操作员浏览受助机（正向），reverse=true 为受助机浏览操作员（反向）。
// query: ?machine_code=XXXX&session_id=YYYY&token=ZZZZ
func (a *App) serveFileViewer(w http.ResponseWriter, r *http.Request, reverse bool) {
	machineCode := r.URL.Query().Get("machine_code")
	sessionID := r.URL.Query().Get("session_id")
	if machineCode == "" || sessionID == "" {
		httpError(w, http.StatusBadRequest, "缺少 machine_code 或 session_id")
		return
	}
	if a.cfg.Rdcli.RelayURL == "" {
		httpError(w, http.StatusBadRequest, "未配置中继地址（rdcli.relay_url）")
		return
	}
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
	defer cancel()
	ft := fileToken(sessionID)
	if reverse {
		ft = fileTokenOp(sessionID)
	}
	// 鉴权凭据由桌面端代浏览器向中继完成握手（浏览器侧不持有凭据，查询 token 不再用于鉴权）。
	if err := remote.ServeFileWS(ctx, conn, a.cfg.Rdcli.RelayURL, ft, a.rdcliCredential()); err != nil {
		log.Printf("[remote] 文件通道 %s 结束: %v", ft, err)
	}
}

// handleRemoteFile 操作员侧：浏览器 WS 与受助机正向文件通道互转。
func (a *App) handleRemoteFile(w http.ResponseWriter, r *http.Request) {
	a.serveFileViewer(w, r, false)
}

// handleRemoteOpFile 受助机侧：浏览器 WS 与操作员反向文件通道互转。
func (a *App) handleRemoteOpFile(w http.ResponseWriter, r *http.Request) {
	a.serveFileViewer(w, r, true)
}

// ---- 接收 inbox 查询 / 打开 / 清理（前端“收到的文件”面板用） ----

// handleRemoteFileInbox 列出某次会话的正向、反向两条接收 inbox 的内容（含进行中的接收进度）。
// 返回 {forward:{dir,files:[{name,size}],progress:{...}}, reverse:{...}}；目录不存在时 files 为空。
func (a *App) handleRemoteFileInbox(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session_id")
	if sid == "" {
		httpError(w, http.StatusBadRequest, "缺少 session_id")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"forward": listInboxProgress(remote.InboxDir(sid+"-file"), remote.RecvSnapshot(sid+"-file")),
		"reverse": listInboxProgress(remote.InboxDir(sid+"-opfile"), remote.RecvSnapshot(sid+"-opfile")),
	})
}

// listInboxProgress 把 inbox 目录列表与接收进度快照合并成一个响应对象。
func listInboxProgress(dir string, prog remote.RecvProgress) map[string]any {
	box := listInbox(dir)
	box["progress"] = prog
	return box
}

// handleRemoteFileInboxClean 删除某条接收 inbox（仅删本程序自创的临时目录，绝不波及用户其它目录）。
func (a *App) handleRemoteFileInboxClean(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Reverse   bool   `json:"reverse"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		httpError(w, http.StatusBadRequest, "缺少 session_id")
		return
	}
	tok := req.SessionID + "-file"
	if req.Reverse {
		tok = req.SessionID + "-opfile"
	}
	dir := remote.InboxDir(tok)
	if !isSafeInbox(dir) {
		httpError(w, http.StatusBadRequest, "非法接收目录")
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		httpError(w, http.StatusInternalServerError, "清理失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": dir})
}

// handleRemoteFileInboxOpen 在系统文件管理器中打开某条接收 inbox（剪贴板不支持平台的兜底）。
func (a *App) handleRemoteFileInboxOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Reverse   bool   `json:"reverse"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		httpError(w, http.StatusBadRequest, "缺少 session_id")
		return
	}
	tok := req.SessionID + "-file"
	if req.Reverse {
		tok = req.SessionID + "-opfile"
	}
	dir := remote.InboxDir(tok)
	if !isSafeInbox(dir) {
		httpError(w, http.StatusBadRequest, "非法接收目录")
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		httpError(w, http.StatusInternalServerError, "无法创建目录: "+err.Error())
		return
	}
	if err := openFolder(dir); err != nil {
		httpError(w, http.StatusInternalServerError, "打开目录失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": dir})
}

// listInbox 列出 inbox 目录下的文件（不递归，接收文件都落在根）。
func listInbox(dir string) map[string]any {
	resp := map[string]any{"dir": dir, "files": []any{}, "exists": false}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return resp
	}
	resp["exists"] = true
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, map[string]any{
			"name": filepath.Base(e.Name()),
			"size": info.Size(),
		})
	}
	resp["files"] = list
	return resp
}

// isSafeInbox 确保目录确实落在 os.TempDir()/123go-inbox 之下，防止误删用户目录。
func isSafeInbox(dir string) bool {
	dir = filepath.Clean(dir)
	base := filepath.Clean(filepath.Join(os.TempDir(), "123go-inbox"))
	return strings.HasPrefix(dir, base+string(os.PathSeparator)) || dir == base
}
