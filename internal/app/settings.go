// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"open123go/internal/config"
)

// ThemeDefault 默认界面风格。
const ThemeDefault = "deep"

// localPathMaxLen 本地目录路径长度上限（防止配置文件被写入异常长串）。
const localPathMaxLen = 4096

// themeWhitelist 允许的界面风格标识（与前端 web/index.html 中的同名主题样式一一对应）。
// 服务端做白名单校验，避免配置文件被写入未知值导致前端无样式可用。
var themeWhitelist = map[string]string{
	"deep":     "深空蓝",
	"midnight": "午夜紫",
	"forest":   "暗夜森林",
	"graphite": "石墨灰",
	"light":    "明亮白",
	"contrast": "高对比",
}

// ValidTheme 报告主题标识是否受支持。
func ValidTheme(t string) bool {
	_, ok := themeWhitelist[strings.TrimSpace(strings.ToLower(t))]
	return ok
}

// normalizeTheme 归一化主题标识；非法或为空时回落默认主题。
func normalizeTheme(t string) string {
	t = strings.TrimSpace(strings.ToLower(t))
	if ValidTheme(t) {
		return t
	}
	return ThemeDefault
}

// normalizeLocalPath 归一化「上次使用的本机目录」：
// 空串表示清空（回到缺省主目录）；仅接受绝对路径（相对路径会随进程工作目录变化，
// 语义不稳定），做 Clean 后返回；其它情况返回 ok=false 由调用方拒绝。
func normalizeLocalPath(p string) (string, bool) {
	if p == "" {
		return "", true
	}
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false // 纯空白视为非法，避免误判为「清空」
	}
	if len(p) > localPathMaxLen || strings.ContainsRune(p, 0) {
		return "", false
	}
	if !filepath.IsAbs(p) {
		return "", false
	}
	return filepath.Clean(p), true
}

// usableDir 报告 p 当前是否是一个可打开的目录（不存在 / 不是目录 → false）。
// 注意：即使返回 false，记录本身也要保留——临时未挂载的目录（U 盘、网络盘、
// 同步目录、被临时改名的目录）恢复后应自动重新生效，见 savedLocalDir。
func usableDir(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// savedLocalDir 返回「上次使用的本机目录」记录中当前仍可用的那一个；不可用或无记录时返回 ""。
// 这是 /api/local/ls 不带 path 时的权威默认值（其次才是用户主目录）。
func (a *App) savedLocalDir() string {
	a.profilesMu.Lock()
	p := a.cfg.LocalPath
	a.profilesMu.Unlock()
	if usableDir(p) {
		return p
	}
	return ""
}

// handleGetSettings GET /api/settings → 界面设置（风格主题 + 上次本机目录 + 加密/落盘状态）
func (a *App) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	a.profilesMu.Lock()
	theme := normalizeTheme(a.cfg.Theme)
	localPath := a.cfg.LocalPath
	a.profilesMu.Unlock()
	// local_path_valid：目录当前是否可用，前端据此决定直接打开还是回落主目录；
	// 为 false 时前端只回落本次会话，**不会**把缺省目录写回记录。
	valid := usableDir(localPath)
	resp := map[string]any{
		"theme":            theme,
		"local_path":       localPath,
		"local_path_valid": valid,
		// 凭据加密后端（backend/label/key_id/path/error），UI 用于展示
		// 「密码已加密保存」并在密钥不可用时给出明确原因。
		"secret": a.secretInfo,
		// 落盘位置，便于用户备份/迁移/自查
		"config_path": config.Path(),
	}
	if a.db != nil {
		resp["db_path"] = a.db.Path()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUpdateSettings POST /api/settings 局部更新界面设置并持久化。
// 请求体字段均可选（未提供即保持不变）：
//
//	{"theme":"deep"}                  仅更新风格（非法值 400）
//	{"local_path":"/home/fds"}        仅更新本机目录（必须是绝对路径，空串表示清除）
func (a *App) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Theme     *string `json:"theme"`
		LocalPath *string `json:"local_path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Theme == nil && body.LocalPath == nil {
		httpError(w, http.StatusBadRequest, "请求体未包含可更新的设置项（theme / local_path）")
		return
	}
	if body.Theme != nil && !ValidTheme(*body.Theme) {
		httpError(w, http.StatusBadRequest, "不支持的风格: "+*body.Theme)
		return
	}
	var newPath string
	if body.LocalPath != nil {
		p, ok := normalizeLocalPath(*body.LocalPath)
		if !ok {
			httpError(w, http.StatusBadRequest, "本地目录必须是绝对路径: "+*body.LocalPath)
			return
		}
		newPath = p
	}

	a.profilesMu.Lock()
	if body.Theme != nil {
		a.cfg.Theme = normalizeTheme(*body.Theme)
	}
	if body.LocalPath != nil {
		a.cfg.LocalPath = newPath
	}
	theme, localPath := a.cfg.Theme, a.cfg.LocalPath
	err := a.cfg.Save()
	a.profilesMu.Unlock()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "theme": theme, "local_path": localPath})
}
