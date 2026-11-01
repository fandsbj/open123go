// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build !windows

package update

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// applyAsset 在非 Windows 平台：解压资产到临时目录，将其中可执行文件改名覆盖当前
// 进程映像（exe），随后原地重启自身完成升级。
//
// 注意：不能直接解压到 exe 所在目录后 exec 旧路径——那只会重启「旧二进制」。
// 必须把解压出的新二进制改名覆盖 exe（Linux 允许覆盖运行中的可执行文件，内核在
// 旧进程退出前仍持有原 inode），再 syscall.Exec(exe, …) 用新文件替换进程映像。
func applyAsset(path string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	// 解压到 exe 同目录下的临时子目录（同文件系统，后续 rename 原子且必成功）。
	tmp, err := os.MkdirTemp(dir, ".123go-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	switch {
	case strings.HasSuffix(path, ".tar.gz"):
		if err := extractTarGz(path, tmp); err != nil {
			return err
		}
	case strings.HasSuffix(path, ".zip"):
		if err := extractZip(path, tmp); err != nil {
			return err
		}
	default:
		return fmt.Errorf("不支持的升级包格式: %s", path)
	}

	// 升级包约定顶层含一个名为 123go 的可执行文件；若未找到则回退到与当前 exe 同名。
	newbin := filepath.Join(tmp, "123go")
	if _, err := os.Stat(newbin); err != nil {
		newbin = filepath.Join(tmp, filepath.Base(exe))
	}
	fi, err := os.Stat(newbin)
	if err != nil || fi.IsDir() {
		return fmt.Errorf("升级包内未找到可执行文件（期望 %s）", filepath.Join(tmp, "123go"))
	}
	// 保留原文件权限位，确保覆盖后仍为可执行。
	if err := os.Chmod(newbin, fi.Mode().Perm()); err != nil {
		return err
	}
	// 覆盖当前可执行文件（Linux 允许覆写运行中的文件）。
	if err := os.Rename(newbin, exe); err != nil {
		return fmt.Errorf("覆盖可执行文件失败: %w", err)
	}
	// 清理：临时解压目录与下载的升级包。
	_ = os.RemoveAll(tmp)
	_ = os.Remove(path)
	// 原地重启：用刚覆盖的新二进制替换当前进程映像。
	return syscall.Exec(exe, os.Args, os.Environ())
}
