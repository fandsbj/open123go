// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows && !linux && !darwin

package inject

// 其它平台（BSD 等）当前不提供键鼠注入。
//
// 明确返回空 backend 而不是“假装成功”：上层（/api/remote/capabilities 与前端）
// 据此显示原因，而不是让操作员对着画面点了半天没反应。
//
// 平台覆盖现状：
//   - Windows：SendInput（完整）
//   - Linux：X11 XTEST（Xorg 完整；纯 Wayland 不支持）
//   - macOS：CoreGraphics CGEventPost（经 purego，需辅助功能授权）
func probePlatform() platformProbe {
	return platformProbe{
		reason: "当前平台（BSD 等）尚未实现键鼠注入：可看画面、可对话、可传文件，但键鼠不会作用到受助机。",
	}
}
