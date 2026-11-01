// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows && !linux && !darwin

package app

import "errors"

// 其他平台暂不支持系统剪贴板文件读取，返回空（功能不可用，但不报错）。
func osClipboardFiles() ([]osClipFile, error) { return nil, nil }

// 其他平台暂不支持系统剪贴板文本读取。
func osClipboardText() (string, error) { return "", nil }

// 其他平台暂不支持系统剪贴板文本写入。
func setOSClipboardText(text string) error {
	return errors.New("当前平台不支持写入系统剪贴板")
}

// 其他平台不支持文件剪切板，由前端“打开接收目录”兜底。
func setOSClipboardFilesCut(paths []string) error {
	return errors.New("当前平台不支持写入文件剪贴板")
}

// openFolder 尝试用通用命令打开目录。
func openFolder(dir string) error {
	return errors.New("当前平台无法自动打开目录")
}
