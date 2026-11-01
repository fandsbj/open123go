// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// markChromiumProfileClean 在启动浏览器之前，把该 profile 上一次的「未正常关闭」
// 标记改回正常退出。若不做这一步，程序退出时强杀浏览器（SIGKILL / taskkill /F）
// 会在 Preferences 里留下 exit_type="Crashed"，下次启动 Chromium 会弹
// 「是否恢复页面？」气泡并恢复上次会话的标签页——而旧标签页指向的是上一次
// 运行的旧端口（127.0.0.1:随机端口），服务早已不在，页面必然报 "Failed to fetch"。
//
// 首次运行时 Preferences 尚不存在，无需处理；解析/写回失败都静默跳过
// （最坏情况只是又弹一次恢复气泡，不影响功能）。
func markChromiumProfileClean(profile string) {
	if profile == "" {
		return
	}
	p := filepath.Join(profile, "Default", "Preferences")
	data, err := os.ReadFile(p)
	if err != nil {
		return // 首次运行尚无 Preferences
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	prof, ok := m["profile"].(map[string]interface{})
	if !ok {
		prof = map[string]interface{}{}
		m["profile"] = prof
	}
	prof["exit_type"] = "Normal"
	prof["exited_cleanly"] = true
	out, err := json.Marshal(m)
	if err != nil {
		return
	}
	// 先写临时文件再改名，避免写到一半被读到半截 JSON。
	tmp := p + ".tmp"
	if os.WriteFile(tmp, out, 0o600) == nil {
		if os.Rename(tmp, p) == nil {
			return
		}
	}
	_ = os.WriteFile(p, out, 0o600)
}
