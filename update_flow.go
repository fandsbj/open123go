// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"open123go/internal/config"
	"open123go/internal/update"
	"open123go/internal/version"
)

// updateBaseURL 线上版本清单/资产根地址；可由环境变量 123GO_UPDATE_BASE 覆盖
// （例如内网/测试环境指向自有服务器）。
var updateBaseURL = update.DefaultBaseURL

func initUpdate() {
	if v := os.Getenv("123GO_UPDATE_BASE"); v != "" {
		updateBaseURL = v
	}
}

// runUpdateCheck 检查更新；manual=true 为用户主动触发（总是下载并安装），
// manual=false 为启动静默检查（受 24h 冷却限制，避免频繁弹出 UAC/通知）。
// 社区版默认无更新源（updateBaseURL 为空）：未配置 123GO_UPDATE_BASE 时
// 跳过检查并如实提示，避免静默失败让用户以为「点了没反应」。
func runUpdateCheck(manual bool) {
	if updateBaseURL == "" {
		if manual && trayInst != nil {
			trayInst.ShowNotification("检查更新",
				"社区版未配置更新源。自托管部署可设置环境变量 123GO_UPDATE_BASE 指向自有更新服务器后重试。")
		} else {
			log.Printf("[update] 未配置更新源（123GO_UPDATE_BASE），跳过检查")
		}
		return
	}
	if !manual && !updateCooldownElapsed() {
		log.Printf("[update] 静默检查处于冷却期，跳过本次下载")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := update.Check(ctx, updateBaseURL, version.AppVersion)
	if err != nil {
		log.Printf("[update] 检查失败: %v", err)
		if manual && trayInst != nil {
			trayInst.ShowNotification("检查更新失败", err.Error())
		}
		return
	}
	if !info.HasUpdate {
		if manual && trayInst != nil {
			trayInst.ShowNotification("open123go 运维助手", "当前已是最新版本 v"+info.Current)
		}
		return
	}
	msg := "发现新版本 v" + info.Latest
	if info.Notes != "" {
		msg += "：" + info.Notes
	}
	if trayInst != nil {
		trayInst.ShowNotification("发现新版本", msg)
	}
	markUpdateOffered()
	go downloadAndApply(info)
}

// downloadAndApply 下载资产、校验 sha256，随后应用（安装）。
func downloadAndApply(info *update.Info) {
	tmp := filepath.Join(os.TempDir(), info.AssetName)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := update.Download(ctx, info.AssetURL, tmp, nil); err != nil {
		log.Printf("[update] 下载失败: %v", err)
		if trayInst != nil {
			trayInst.ShowNotification("更新下载失败", err.Error())
		}
		return
	}
	if err := update.VerifyChecksum(tmp, info.Checksum); err != nil {
		log.Printf("[update] 校验失败: %v", err)
		os.Remove(tmp)
		if trayInst != nil {
			trayInst.ShowNotification("更新校验失败", err.Error())
		}
		return
	}
	if trayInst != nil {
		trayInst.ShowNotification("正在安装更新", "即将重启以完成升级…")
	}
	// 给通知一个显示窗口，随后应用（Windows 启动安装包后由 doQuit 退出释放旧文件）。
	time.Sleep(800 * time.Millisecond)
	if err := update.Apply(tmp); err != nil {
		log.Printf("[update] 应用失败: %v", err)
		if trayInst != nil {
			trayInst.ShowNotification("更新安装失败", err.Error())
		}
		return
	}
	// Windows：Apply 已 detached 启动安装包，父进程退出以释放被占用的旧 exe。
	if runtime.GOOS == "windows" {
		doQuit()
	}
}

// ---- 静默检查冷却（24h）----

const updateStateName = "update-check.json"

func updateStatePath() string {
	return filepath.Join(config.Dir(), updateStateName)
}

func updateCooldownElapsed() bool {
	data, err := os.ReadFile(updateStatePath())
	if err != nil {
		return true
	}
	var s struct {
		LastOffer int64 `json:"last_offer"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return true
	}
	return time.Since(time.Unix(s.LastOffer, 0)) > 24*time.Hour
}

func markUpdateOffered() {
	data, _ := json.Marshal(struct {
		LastOffer int64 `json:"last_offer"`
	}{time.Now().Unix()})
	_ = os.WriteFile(updateStatePath(), data, 0o644)
}

// ---- HTTP 端点（供 WebUI / 浮窗托盘调用）----

func handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if updateBaseURL == "" {
		writeUpdateJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "社区版未配置更新源：请设置环境变量 123GO_UPDATE_BASE 指向自有更新服务器",
			"has_update": false,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := update.Check(ctx, updateBaseURL, version.AppVersion)
	if err != nil {
		writeUpdateJSON(w, http.StatusBadGateway, map[string]any{"error": "检查更新失败: " + err.Error()})
		return
	}
	writeUpdateJSON(w, http.StatusOK, info)
}

func handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeUpdateJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "仅支持 POST"})
		return
	}
	if updateBaseURL == "" {
		writeUpdateJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":     "社区版未配置更新源：请设置环境变量 123GO_UPDATE_BASE 指向自有更新服务器",
			"has_update": false,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	info, err := update.Check(ctx, updateBaseURL, version.AppVersion)
	if err != nil {
		writeUpdateJSON(w, http.StatusBadGateway, map[string]any{"error": "检查更新失败: " + err.Error()})
		return
	}
	if !info.HasUpdate {
		writeUpdateJSON(w, http.StatusOK, map[string]any{"has_update": false, "current": info.Current, "latest": info.Latest})
		return
	}
	go downloadAndApply(info)
	writeUpdateJSON(w, http.StatusOK, map[string]any{
		"has_update": true,
		"started":    true,
		"latest":     info.Latest,
		"asset_url":  info.AssetURL,
	})
}

func writeUpdateJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
