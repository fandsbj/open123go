// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"

	"open123go/internal/sshx"
)

// 本文件集中处理「拷贝时保留源权限」（POSIX 语义，等价于 cp -p），
// 覆盖四条路径：远端→远端（程序内剪贴板粘贴）、远端→本机、
// 本机→远端（拖拽上传 / 系统剪贴板粘贴）、本机目录打包下载（zip 条目权限）。
//
// 为什么需要它：SFTP 的 Create/Mkdir 不带属性，服务端按 0666&^umask（通常 0644）
// 建文件、0777&^umask（通常 0755）建目录。于是副本里 0755 的脚本丢掉可执行位、
// 0700 的私有目录变成人人可进、0600 的密钥变成 0644——在 Linux 上尤其致命
// （脚本无法执行、SSH 拒绝权限过宽的私钥）。这里在内容写完后逐项把权限改回来。
//
// 三条约束（改动前务必先读）：
//  1. 目录权限必须**等内容全部写完后**再设置，且按「深→浅」倒序：形如 0500/0555
//     的源目录若先收紧，随后往里写文件会直接 EACCES 失败。
//  2. 只在源端能给出**可信**权限位时才套用。Windows 上 os.FileInfo.Mode().Perm()
//     是 Go 的合成值（普通文件 0666、只读 0444），照搬会让远端文件变成 0666
//     （所有人可写），因此 Windows 作为源时不套用，保持目标端默认权限。
//  3. 设置权限失败**不算拷贝失败**：非 POSIX 目标（Windows 目录、不支持 SETSTAT 的
//     SFTP 服务端）只能尽力而为——内容已经正确传完，权限失败记一行告警即可。

// permItem 待恢复的权限项：目标路径 + 源端权限。
type permItem struct {
	Path string
	Mode os.FileMode
}

// remoteCopyMode 取远端条目的权限位；ok=false 表示服务端未上报（非 Unix 服务端）。
func remoteCopyMode(fi os.FileInfo) (os.FileMode, bool) { return sshx.RemoteMode(fi) }

// localCopyMode 取本地源条目的权限位；ok=false 表示该平台权限位不可信。
// Windows 的 Mode().Perm() 是合成值（普通文件 0666、只读 0444），套用到远端会把
// 文件变成人人可写，故不套用；此时目标端保持自身默认（文件 0644 / 目录 0755）。
func localCopyMode(fi os.FileInfo) (os.FileMode, bool) {
	if runtime.GOOS == "windows" || fi == nil {
		return 0, false
	}
	m := fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	return m, true
}

// applyRemotePerm 在远端恢复权限（尽力而为，失败不计入拷贝失败）。
func applyRemotePerm(sess *sshx.Session, p string, m os.FileMode, tag string) {
	if m == 0 {
		return
	}
	if err := sess.Chmod(p, m); err != nil {
		warnPerm(tag, p, err)
	}
}

// applyLocalPerm 在本机恢复权限（尽力而为，失败不计入拷贝失败）。
func applyLocalPerm(p string, m os.FileMode, tag string) {
	if m == 0 {
		return
	}
	if err := chmodLocal(p, m); err != nil {
		warnPerm(tag, p, err)
	}
}

// chmodLocal 把权限位套用到本机路径。
// Windows 只有「只读」这一位可映射（os.Chmod 仅切换该属性），因此源端属主不可写
// → 置只读，属主可写 → 清除只读位；其余位在 Windows 上无对应语义，静默忽略。
// POSIX 平台直接交给 os.Chmod（Go 会自行把 os.ModeSetuid 等映射成 S_ISUID 等）。
func chmodLocal(p string, m os.FileMode) error {
	if runtime.GOOS == "windows" {
		if m&0o200 == 0 {
			return os.Chmod(p, 0o444)
		}
		return os.Chmod(p, 0o666)
	}
	return os.Chmod(p, m)
}

// applyDirPerms 按「深→浅」倒序恢复目录权限（见文件头约束 1）。
// 顺序用路径层级近似（不访问文件系统），同层之间的相对顺序不影响结果。
func applyDirPerms(items []permItem, apply func(p string, m os.FileMode), tag string) {
	if len(items) == 0 {
		return
	}
	sorted := append([]permItem(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return pathDepth(sorted[i].Path) > pathDepth(sorted[j].Path)
	})
	for _, it := range sorted {
		if it.Mode == 0 {
			continue
		}
		apply(it.Path, it.Mode)
	}
}

// pathDepth 统计路径层级（"/" 与 "\" 都计），用于把目录权限按「深→浅」排序。
func pathDepth(p string) int {
	return strings.Count(p, "/") + strings.Count(p, `\`)
}

// warnPerm 记录一条权限保留失败告警（不中断拷贝，内容已写入）。
func warnPerm(tag, p string, err error) {
	fmt.Fprintf(os.Stderr, "[perm] %s：保留权限失败（文件内容已写入）%s: %v\n", tag, p, err)
}
