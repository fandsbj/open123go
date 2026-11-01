// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package sshx

import (
	"os"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// fakeFileInfo 用于给 RemoteMode 喂入可控的底层属性。
type fakeFileInfo struct {
	mode os.FileMode
	sys  any
}

func (f fakeFileInfo) Name() string       { return "x" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return f.sys }

// TestRemoteModeFromFileStat 校验 SFTP 原始 Mode（Unix 位布局）到 os.FileMode 的换算：
// 低 9 位权限必须原样取出，setuid/setgid/sticky 必须映射到 os.FileMode 的对应位，
// 否则 Chmod 往返会静默丢掉这些位。
func TestRemoteModeFromFileStat(t *testing.T) {
	cases := []struct {
		name string
		raw  uint32
		want os.FileMode
	}{
		{"普通 0644", 0o100644, 0o644},
		{"可执行 0755", 0o100755, 0o755},
		{"私有目录 0700", 0o040700, 0o700},
		{"setuid 4755", 0o104755, 0o755 | os.ModeSetuid},
		{"setgid+sticky 3777", 0o043777, 0o777 | os.ModeSetgid | os.ModeSticky},
		{"全 0 权限以外的 0600", 0o100600, 0o600},
	}
	for _, c := range cases {
		got, ok := RemoteMode(fakeFileInfo{sys: &sftp.FileStat{Mode: c.raw}})
		if !ok {
			t.Fatalf("%s: 应识别出权限，实际 ok=false", c.name)
		}
		if got != c.want {
			t.Fatalf("%s: 得到 %v（%04o），期望 %v（%04o）", c.name, got, got.Perm(), c.want, c.want.Perm())
		}
	}
}

// TestRemoteModeUnknown 覆盖「拿不到可信权限」的三种情形，调用方据此退回默认权限。
func TestRemoteModeUnknown(t *testing.T) {
	// 1) 服务端未上报（原始 Mode 为 0）
	if m, ok := RemoteMode(fakeFileInfo{mode: 0o644, sys: &sftp.FileStat{Mode: 0}}); ok {
		t.Fatalf("原始 Mode 为 0 应视为未知，实际 %v", m)
	}
	// 2) Sys() 非 *sftp.FileStat 且 FileInfo 自带权限位为 0
	if m, ok := RemoteMode(fakeFileInfo{mode: 0, sys: nil}); ok {
		t.Fatalf("权限位为 0 应视为未知，实际 %v", m)
	}
	// 3) nil FileInfo
	if m, ok := RemoteMode(nil); ok {
		t.Fatalf("nil FileInfo 应视为未知，实际 %v", m)
	}
	// 4) 非 SFTP 来源但 FileInfo 自带权限位可信 → 仍应可用
	if m, ok := RemoteMode(fakeFileInfo{mode: 0o750, sys: "not-a-filestat"}); !ok || m.Perm() != 0o750 {
		t.Fatalf("非 SFTP 来源应退回 FileInfo 自带权限位，得到 %v ok=%v", m, ok)
	}
}
