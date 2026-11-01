// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"net/http"
	"strings"

	"open123go/internal/config"
)

// handleListProfiles GET /api/profiles → 返回已保存的连接配置列表
// （兼容旧接口；凭据一律脱敏，不再回传明文密码/私钥）
func (a *App) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	a.profilesMu.Lock()
	defer a.profilesMu.Unlock()
	out := make([]config.Profile, len(a.cfg.Profiles))
	copy(out, a.cfg.Profiles)
	for i := range out {
		out[i].Password = ""
		out[i].PrivateKey = ""
		out[i].ProxyPass = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

// handleUpsertProfile POST /api/profiles {Profile} → 按 name upsert 并持久化
func (a *App) handleUpsertProfile(w http.ResponseWriter, r *http.Request) {
	var p config.Profile
	if err := decodeJSON(r, &p); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(p.Name) == "" {
		httpError(w, http.StatusBadRequest, "name 不能为空")
		return
	}
	if p.Port <= 0 {
		p.Port = 22
	}

	a.profilesMu.Lock()
	defer a.profilesMu.Unlock()
	found := -1
	for i, ep := range a.cfg.Profiles {
		if ep.Name == p.Name {
			found = i
			break
		}
	}
	if found >= 0 {
		a.cfg.Profiles[found] = p
	} else {
		a.cfg.Profiles = append(a.cfg.Profiles, p)
	}
	if err := a.cfg.Save(); err != nil {
		httpError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": p})
}

// handleDeleteProfile DELETE /api/profiles/{name} → 按 name 删除并持久化
func (a *App) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httpError(w, http.StatusBadRequest, "name 不能为空")
		return
	}
	a.profilesMu.Lock()
	defer a.profilesMu.Unlock()
	kept := a.cfg.Profiles[:0]
	removed := false
	for _, ep := range a.cfg.Profiles {
		if ep.Name == name {
			removed = true
			continue
		}
		kept = append(kept, ep)
	}
	a.cfg.Profiles = kept
	if !removed {
		httpError(w, http.StatusNotFound, "未找到配置: "+name)
		return
	}
	if err := a.cfg.Save(); err != nil {
		httpError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
