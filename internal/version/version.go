// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package version

// 构建版本信息：由 build_all.sh 通过 -ldflags "-X" 注入 git 短哈希+脏标记，
// 供前端页面显示（/api/version），彻底解决「部署的到底是新是旧」无法肉眼判断的问题——
// 本轮多个生产反馈（付费无反应、手机号未回显、详情无反应）根因都是旧构建仍在运行。

// Build 为构建时注入的版本串（如 "d4967c0" / "d4967c0-dirty"）；未注入时为 "dev"。
var Build = "dev"

// AppVersion 为「市场版本号」，用于在线升级比较（与 Build 的 git 哈希不同）。
// 由 build_windows_dist.sh / build_all.sh 通过 -ldflags "-X 123go/internal/version.AppVersion=..."
// 注入（取自 git tag，如 stable-20261001 → 2026.10.1）。未注入时回退 1.0.0。
// 仅当线上 ver.txt 中的版本号大于此值时才触发升级下载。
var AppVersion = "1.0.0"
