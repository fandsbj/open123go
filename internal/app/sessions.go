// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"open123go/internal/clientdb"
	"open123go/internal/proxy"
	"open123go/internal/sshx"
)

// createSessionReq 创建会话请求体（前端连接表单）。
// 注意：凭据（Password/PrivateKey/ProxyPass）可以完全不提供，此时按 Name
// 从本地库取出并解密——前端不再持有明文密码。
type createSessionReq struct {
	Name       string `json:"name"` // 关联的连接会话书签名（审计用，可选）
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password"`
	PrivateKey string `json:"private_key"`
	ProxyType  string `json:"proxy_type"` // none | socks5 | http | https
	ProxyAddr  string `json:"proxy_addr"`
	ProxyUser  string `json:"proxy_user"`
	ProxyPass  string `json:"proxy_pass"`
}

// lookupCreds 按书签名取出并解密连接凭据——这是「使用时自动解密」的唯一入口。
// 返回 (nil, nil) 表示没有该书签（调用方按自带凭据继续，或最终报缺少凭据）。
func (a *App) lookupCreds(name string) (*clientdb.ConnSession, error) {
	name = strings.TrimSpace(name)
	if a.db == nil || name == "" {
		return nil, nil
	}
	s, err := a.db.GetConn(name)
	if err != nil || s == nil {
		return nil, nil // 未保存为书签
	}
	if len(s.LockedFields) > 0 {
		return nil, fmt.Errorf("书签「%s」的%s无法解密（主密钥与密文不匹配，可能来自其他电脑或其他系统用户），请重新输入后保存", name, strings.Join(s.LockedFields, "、"))
	}
	return s, nil
}

// fillFrom 用已保存的书签补齐本次连接缺失的字段（已提供的以调用方为准）。
func (r *createSessionReq) fillFrom(s *clientdb.ConnSession) {
	if s == nil {
		return
	}
	for _, p := range []struct {
		dst *string
		src string
	}{
		{&r.Host, s.Host}, {&r.User, s.User}, {&r.Password, s.Password},
		{&r.PrivateKey, s.PrivateKey}, {&r.ProxyType, s.ProxyType},
		{&r.ProxyAddr, s.ProxyAddr}, {&r.ProxyUser, s.ProxyUser}, {&r.ProxyPass, s.ProxyPass},
	} {
		if *p.dst == "" {
			*p.dst = p.src
		}
	}
	if r.Port == 0 {
		r.Port = s.Port
	}
}

// handleCreateSession POST /api/sessions
func (a *App) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	// 未提供凭据时按书签名解密取用（前端连接书签即走这条路径）
	if req.Password == "" && req.PrivateKey == "" && req.Name != "" {
		stored, err := a.lookupCreds(req.Name)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.fillFrom(stored)
	}
	if req.Host == "" {
		httpError(w, http.StatusBadRequest, "主机地址不能为空")
		return
	}
	spec := sshx.ConnSpec{
		Host:       req.Host,
		Port:       req.Port,
		User:       req.User,
		Password:   req.Password,
		PrivateKey: req.PrivateKey,
		Proxy: proxy.Spec{
			Type: req.ProxyType,
			Addr: proxy.NormalizeAddr(req.ProxyAddr, 1080),
			User: req.ProxyUser,
			Pass: req.ProxyPass,
		},
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sess, err := a.mgr.Connect(ctx, spec)
	if err != nil {
		a.audit("connect", req.Host, req.User, "error", req.Name)
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.audit("connect", req.Host, req.User, "ok", req.Name)
	// SSH 连接成功即视为连上；SFTP 子系统不可用时保留会话（终端可用），
	// 前端据 sftp_unavailable 给出警告；SSH 失败则上面已报错（两者皆不可用）。
	resp := map[string]any{"id": sess.ID}
	if sess.HostKeyNew {
		resp["host_key_new"] = true
	}
	if sess.SftpErr != "" {
		resp["sftp_unavailable"] = true
		resp["sftp_error"] = sess.SftpErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleListSessions GET /api/sessions
func (a *App) handleListSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"sessions": a.mgr.List()})
}

// handleCloseSession DELETE /api/sessions/{id}
func (a *App) handleCloseSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s, err := a.mgr.Get(id); err == nil && s != nil {
		a.audit("disconnect", s.Spec.Host, s.Spec.User, "ok", "")
	}
	a.mgr.Remove(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSessionStatus GET /api/session/status?session=<id>
// 返回该 SSH/SFTP 会话的实时连接状态：state（connected/reconnecting/disconnected）、
// seq（状态变化序号，每次发生状态事件自增）、event（最近一次状态变化文案），
// 供前端轮询后在界面展示「连接已断开 / 已重连」等状态提示。
func (a *App) handleSessionStatus(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess.StateInfo())
}
