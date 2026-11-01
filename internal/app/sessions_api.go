// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"encoding/json"
	"net/http"
	"strconv"

	"open123go/internal/clientdb"
)

// ===== 连接会话（SSH/SFTP 书签，SQLite 本地库，支持增删改查） =====

// connSessionView 连接会话的对外视图：**不含任何明文凭据**，
// 仅用 *Set 布尔位告知前端「已保存」，前端据此显示占位提示。
// 明文只在后端内存与连接时刻出现，不再经 HTTP 往返。
type connSessionView struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	User         string   `json:"user"`
	AuthType     string   `json:"auth_type"`
	ProxyType    string   `json:"proxy_type"`
	ProxyAddr    string   `json:"proxy_addr"`
	ProxyUser    string   `json:"proxy_user"`
	PasswordSet  bool     `json:"password_set"`
	KeySet       bool     `json:"private_key_set"`
	ProxyPassSet bool     `json:"proxy_pass_set"`
	LockedFields []string `json:"locked_fields,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
}

func viewConnSession(s clientdb.ConnSession) connSessionView {
	return connSessionView{
		ID: s.ID, Name: s.Name, Host: s.Host, Port: s.Port, User: s.User, AuthType: s.AuthType,
		ProxyType: s.ProxyType, ProxyAddr: s.ProxyAddr, ProxyUser: s.ProxyUser,
		PasswordSet: s.Password != "", KeySet: s.PrivateKey != "", ProxyPassSet: s.ProxyPass != "",
		LockedFields: s.LockedFields, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
}

func (a *App) handleListConnSessions(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	list, err := a.db.ListConns()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]connSessionView, 0, len(list))
	for _, s := range list {
		views = append(views, viewConnSession(s))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": views, "secret": a.secretInfo})
}

// connUpsertReq 连接会话保存请求。
//
// 凭据字段用指针区分「未提供」（保持原有值）与「显式清空」（传空串），
// 这样前端不必、也不会把已保存的密码取回来再回传。
type connUpsertReq struct {
	Name         string  `json:"name"`
	Host         string  `json:"host"`
	Port         int     `json:"port"`
	User         string  `json:"user"`
	AuthType     string  `json:"auth_type"`
	ProxyType    string  `json:"proxy_type"`
	ProxyAddr    string  `json:"proxy_addr"`
	ProxyUser    string  `json:"proxy_user"`
	Password     *string `json:"password"`
	PrivateKey   *string `json:"private_key"`
	ProxyPass    *string `json:"proxy_pass"`
	ClearSecrets bool    `json:"clear_secrets"` // 主动清除全部已保存凭据
}

// handleUpsertConnSession POST /api/connsessions
func (a *App) handleUpsertConnSession(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	var req connUpsertReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if req.Name == "" {
		httpError(w, http.StatusBadRequest, "书签名称不能为空")
		return
	}
	// 取原记录用于「留空即不修改」的凭据回填；不存在则视为新建。
	var cur clientdb.ConnSession
	if old, err := a.db.GetConn(req.Name); err == nil && old != nil {
		cur = *old
	}
	s := clientdb.ConnSession{
		Name: req.Name, Host: req.Host, Port: req.Port, User: req.User, AuthType: req.AuthType,
		ProxyType: req.ProxyType, ProxyAddr: req.ProxyAddr, ProxyUser: req.ProxyUser,
	}
	if !req.ClearSecrets {
		s.Password = pickSecret(req.Password, cur.Password)
		s.PrivateKey = pickSecret(req.PrivateKey, cur.PrivateKey)
		s.ProxyPass = pickSecret(req.ProxyPass, cur.ProxyPass)
	}
	saved, err := a.db.UpsertConn(&s)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, viewConnSession(*saved))
}

// pickSecret 凭据字段的三态语义：未提供 → 沿用旧值；提供（含空串）→ 用新值。
func pickSecret(v *string, cur string) string {
	if v == nil {
		return cur
	}
	return *v
}

func (a *App) handleDeleteConnSession(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	if err := a.db.DeleteConn(r.PathValue("name")); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ===== 远程协助会话（书签，SQLite 本地库，支持增删改查） =====

func (a *App) handleListRemoteSessions(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	list, err := a.db.ListRemotes()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": list})
}

func (a *App) handleUpsertRemoteSession(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	var s clientdb.RemoteSession
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		httpError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if s.Name == "" {
		httpError(w, http.StatusBadRequest, "书签名称不能为空")
		return
	}
	saved, err := a.db.UpsertRemote(&s)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (a *App) handleDeleteRemoteSession(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	if err := a.db.DeleteRemote(r.PathValue("name")); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ===== 运维审计日志 =====

func (a *App) handleAuditList(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	list, err := a.db.AuditList(limit, r.URL.Query().Get("type"))
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": list})
}

// handleAuditClear 清空本地审计日志。
func (a *App) handleAuditClear(w http.ResponseWriter, r *http.Request) {
	if a.db == nil {
		httpError(w, http.StatusServiceUnavailable, "本地数据库不可用")
		return
	}
	if err := a.db.AuditPurge(); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
