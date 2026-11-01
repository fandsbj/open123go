// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package secret

import "errors"

// dpapiSupported 非 Windows 平台没有 DPAPI，主密钥改用 0600 密钥文件
// （设置 123GO_MASTER_PASSWORD 可改为口令派生、主密钥不落盘）。
func dpapiSupported() bool { return false }

// dpapiLoadOrCreate 非 Windows 平台不支持。
func dpapiLoadOrCreate(string) ([]byte, error) {
	return nil, errors.New("DPAPI 仅在 Windows 可用")
}
