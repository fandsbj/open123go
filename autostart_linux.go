// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
)

// autostartDir 返回当前用户 autostart 目录（XDG 规范）。
func autostartDir() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "autostart")
	}
	return filepath.Join(os.Getenv("HOME"), ".config", "autostart")
}

const desktopFile = "123go.desktop"

// autoStartEnabled 返回是否已配置开机自启（desktop 文件存在且未禁用）。
func autoStartEnabled() bool {
	data, err := os.ReadFile(filepath.Join(autostartDir(), desktopFile))
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "X-GNOME-Autostart-enabled=true")
}

// setAutoStart 写入/删除 autostart desktop 文件。
func setAutoStart(enable bool) error {
	dir := autostartDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fp := filepath.Join(dir, desktopFile)
	if !enable {
		// 删除自启项；不存在也视为成功
		_ = os.Remove(fp)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	content := "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=open123go 运维助手\n" +
		"Comment=纯 Go 跨平台运维助手\n" +
		"Exec=" + exe + "\n" +
		"X-GNOME-Autostart-enabled=true\n" +
		"X-GNOME-Autostart-Delay=2\n" +
		"NoDisplay=true\n"
	return os.WriteFile(fp, []byte(content), 0o644)
}
