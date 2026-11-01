// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows && !linux && !darwin

package capture

import "fmt"

// 其它平台（BSD 等）本期未实现原生采集，newPlatformCapturer 返回错误，
// 调用方应改用 NewHeadlessCapturer 做协议联调。
func newPlatformCapturer() (Capturer, error) {
	return nil, fmt.Errorf("当前平台暂不支持原生屏幕采集，请使用 headless 采集器做联调")
}
