// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// osClipFile 操作系统原生剪贴板中的一条文件/目录（来自资源管理器/访达的复制操作）。
type osClipFile struct {
	Path  string `json:"path"` // 本机绝对路径
	IsDir bool   `json:"is_dir"`
}

// clipCandidate 一条剪贴板读取候选：要么是某个外部工具，要么是本进程内实现。
// Linux 需要按可用性逐个尝试多种工具（wl-clipboard / xclip / xsel），并额外提供
// 一个不依赖外部程序的内建实现；Windows 与 macOS 的剪贴板能力内建，不使用该类型。
type clipCandidate struct {
	tool string
	args []string
	// builtin 非 nil 表示这一项由本进程直接实现（Linux 上是内建 X11 客户端），
	// 此时不查 PATH、不执行任何外部程序。
	builtin func() (string, error)
}

// resolveClipText 按候选顺序尝试读取剪贴板文本，返回第一个非空结果。
//
// cands 为候选；lookup 返回工具绝对路径（空串表示未安装，跳过该候选）；
// read 执行一次外部工具读取并返回 stdout（执行失败或无内容时返回空串）。语义：
//   - 第一个读到非空的候选胜出（多工具回退）；
//   - 有候选路径确实可用、但全部读空 → ("", nil)，表示「剪贴板里没有文本」，不是错误；
//   - 所有通道都不可用 → 返回 notInstalled 或最近一次硬错误，让上层给出可执行的指引。
//
// 之所以把这段决策抽成平台无关函数：Linux 的多工具回退是最容易写错的地方
// （早期实现只按 WAYLAND_DISPLAY 二选一，只装了另一个工具的会话会永远读到空串，
// 用户看到的现象是「粘贴毫无反应且毫无提示」），抽出来后可在任意平台用假实现覆盖。
func resolveClipText(cands []clipCandidate, notInstalled error,
	lookup func(string) string, read func(string, ...string) string) (string, error) {
	var lastErr error
	toolUsable := false
	for _, c := range cands {
		if c.builtin != nil {
			s, err := c.builtin()
			if err != nil {
				lastErr = err
				continue
			}
			if s != "" {
				return s, nil
			}
			continue
		}
		if lookup(c.tool) == "" {
			continue
		}
		toolUsable = true
		if s := read(c.tool, c.args...); s != "" {
			return s, nil
		}
	}
	if toolUsable {
		// 有工具能用却读到空 = 选区里确实没有文本
		return "", nil
	}
	if lastErr != nil {
		// 工具全缺、内建实现也失败（例如没有 DISPLAY）：把真实原因带出去，
		// 前端据此展示可执行的指引并尝试浏览器兜底。
		return "", lastErr
	}
	return "", notInstalled
}

// parseURIList 把 text/uri-list（或 GNOME 的 x-special/gnome-copied-files）
// 文本解析为本机文件/目录列表。
//
// 两种格式都是每行一个 URI，GNOME 变体首行是 copy/cut，故逐行处理时忽略空行、
// 以 # 开头的注释行、以及任何不以 file:// 开头的行即可同时兼容两者。
// 放在平台无关文件里，便于在任意平台跑单元测试。
func parseURIList(s string) []osClipFile {
	if s == "" {
		return nil
	}
	var out []osClipFile
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue // 注释或空行
		}
		if !strings.HasPrefix(line, "file://") {
			continue // GNOME 的 copy/cut 首行等
		}
		p := strings.TrimPrefix(line, "file://")
		if dec, e := url.PathUnescape(p); e == nil {
			p = dec
		}
		fi, err := os.Stat(p)
		isDir := err == nil && fi.IsDir()
		out = append(out, osClipFile{Path: p, IsDir: isDir})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// handleClipboardOSFiles GET /api/clipboard/os-files
// 读取操作系统原生剪贴板中的文件/目录列表（在 Windows 资源管理器 / Linux 文件管理器 /
// macOS 访达 中复制的文件与目录），返回 {files:[{path,is_dir}]}。
// 这是「从系统复制 → 在远端目录右键粘贴/Ctrl+V 上传」功能的数据来源。
func (a *App) handleClipboardOSFiles(w http.ResponseWriter, r *http.Request) {
	// 双保险：即便底层原生调用异常（理论上已被 osClipboardFiles 内部 recover 兜住），
	// 这里再兜一层，确保 /api/clipboard/os-files 永远不会让进程崩溃。
	defer func() {
		if rec := recover(); rec != nil {
			writeJSON(w, http.StatusOK, map[string]any{"files": []osClipFile{}, "error": "剪贴板读取被系统拒绝"})
		}
	}()
	files, err := osClipboardFiles()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"files": []osClipFile{}, "error": err.Error()})
		return
	}
	if files == nil {
		files = []osClipFile{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

// handleClipboardOSText GET /api/clipboard/os-text
// 读取操作系统原生剪贴板中的纯文本，返回 {text}。
//
// 为什么放在后端而不是前端：WebView2 对 navigator.clipboard.readText() 会弹出
// 「http://127.0.0.1:xxxxx 想要 查看复制到剪贴板的文本和图像 [阻止][允许]」的原生
// 权限框，且 glaze v0.0.26 未暴露 PermissionRequested 钩子，无法在 Go 侧自动放行。
// 由本机 Go 进程直接读 OS 剪贴板则完全无提示，且不依赖页面焦点。
func (a *App) handleClipboardOSText(w http.ResponseWriter, r *http.Request) {
	// 与 os-files 同样的双保险：底层原生调用异常也不让 HTTP 层崩溃
	defer func() {
		if rec := recover(); rec != nil {
			writeJSON(w, http.StatusOK, map[string]any{"text": "", "error": "剪贴板读取被系统拒绝"})
		}
	}()
	text, err := osClipboardText()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"text": "", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text})
}

// handleSetClipboardOSText POST /api/clipboard/os-text {text}
// 把 text 写入操作系统原生剪贴板，返回 {ok:true}。
func (a *App) handleSetClipboardOSText(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := setOSClipboardText(req.Text); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleClipboardUploadOS POST /api/clipboard/upload-os
// 把操作系统剪贴板中的本机文件/目录（paths）批量上传到远端 dest_dir。
// 复用本地→远端的递归上传逻辑（uploadOneLocalToRemote），目录会保留顶层目录名并自动建树。
// 响应为 NDJSON 进度流（与 /api/sftp/upload-local 一致），便于前端复用 streamTransfer。
func (a *App) handleClipboardUploadOS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session   string   `json:"session"`   // 目标远程会话 ID
		DestDir   string   `json:"dest_dir"`  // 远端目标目录
		Paths     []string `json:"paths"`     // 本机文件/目录绝对路径列表
		Overwrite bool     `json:"overwrite"` // false 时目标已存在则跳过整个源
		Resume    bool     `json:"resume"`    // true 时按目标端已有大小断点续传
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	if len(req.Paths) == 0 {
		httpError(w, http.StatusBadRequest, "paths 不能为空")
		return
	}
	destDir := req.DestDir
	if destDir == "" {
		destDir = "/"
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")

	ctx := r.Context()
	copied, failed, skipped := 0, 0, 0
	// 预扫描全部源，让多源上传共用一条总体进度
	var total int64
	for _, p := range req.Paths {
		if p == "" {
			continue
		}
		total += uploadTotalLocalBytes(p)
	}
	prog := newXferProgress(ctx, w, total)
	for _, p := range req.Paths {
		if p == "" || ctx.Err() != nil {
			break
		}
		c, f, s := a.uploadOneLocalToRemote(ctx, sess, p, destDir, req.Overwrite, req.Resume, prog, w)
		copied += c
		failed += f
		skipped += s
	}
	aborted := ctx.Err() != nil
	writeXferLine(w, xferDone{Done: true, Copied: copied, Failed: failed, Skipped: skipped, Aborted: aborted})
	if aborted {
		a.audit("upload-os", "系统剪贴板 "+strconv.Itoa(len(req.Paths))+" 项 → "+destDir, "已中止", "abort", req.Session)
		return
	}
	a.audit("upload-os", "系统剪贴板 "+strconv.Itoa(len(req.Paths))+" 项 → "+destDir, "文件/目录",
		result2str(failed == 0 && skipped == 0), req.Session)
}
