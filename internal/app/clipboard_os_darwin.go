// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build darwin

package app

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// 系统剪贴板文件读取（macOS）：通过 osascript 调用 AppKit 的 NSPasteboard，
// 读取其中复制的文件/目录（访达复制产生的 NSURL 列表），返回其 POSIX 路径。
// osascript 为系统内置，无需额外依赖。

const darwinClipScript = `use framework "AppKit"
set pb to current application's NSPasteboard's generalPasteboard
set theFiles to pb's readObjectsForClasses:{current application's NSURL} options:(missing value)
set out to ""
repeat with aURL in theFiles
	set out to out & (POSIX path of aURL) & linefeed
end repeat
return out`

func osClipboardFiles() ([]osClipFile, error) {
	b, err := exec.Command("osascript", "-e", darwinClipScript).Output()
	if err != nil {
		return nil, nil // 剪贴板无文件或脚本失败，优雅降级
	}
	s := string(b)
	if s == "" {
		return nil, nil
	}
	var out []osClipFile
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if dec, e := url.PathUnescape(line); e == nil {
			line = dec
		}
		fi, err := os.Stat(line)
		isDir := err == nil && fi.IsDir()
		out = append(out, osClipFile{Path: line, IsDir: isDir})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// osClipboardText 读取 macOS 剪贴板纯文本（pbpaste 为系统内置，无需额外依赖）。
// 剪贴板里没有文本时 pbpaste 输出空串且退出码为 0，故非 nil 的 err 属真失败，
// 返回错误让前端能给出提示（而不是静默无反应）。
func osClipboardText() (string, error) {
	b, err := exec.Command("pbpaste").Output()
	if err != nil {
		return "", fmt.Errorf("读取系统剪贴板失败: %w", err)
	}
	return string(b), nil
}

// setOSClipboardText 写入 macOS 剪贴板纯文本（pbcopy 为系统内置）。
func setOSClipboardText(text string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("写入系统剪贴板失败: %w", err)
	}
	return nil
}

// setOSClipboardFilesCut macOS 不支持直接以文件列表写入访达剪贴板（需 Cocoa/ObjC），
// 故返回错误，由前端“打开接收目录”兜底手动复制。
func setOSClipboardFilesCut(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	return fmt.Errorf("macOS 暂不支持自动写入文件剪切板，请打开接收目录手动复制：%v", paths)
}

// openFolder 在访达中打开目录（剪贴板不支持平台的兜底）。
func openFolder(dir string) error {
	return exec.Command("open", dir).Start()
}
