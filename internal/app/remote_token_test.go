// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import "testing"

// TestFileTokenOp 验证正向/反向文件通道令牌派生正确且互不相同。
// 双向传输依赖这两条互不干扰的通道（受助机共享 vs 操作员共享）。
func TestFileTokenOp(t *testing.T) {
	const sid = "RD-ABC"
	if got := fileToken(sid); got != "RD-ABC-file" {
		t.Fatalf("fileToken = %q，期望 RD-ABC-file", got)
	}
	if got := fileTokenOp(sid); got != "RD-ABC-opfile" {
		t.Fatalf("fileTokenOp = %q，期望 RD-ABC-opfile", got)
	}
	if fileToken(sid) == fileTokenOp(sid) {
		t.Fatal("正向与反向通道令牌不能相同，否则两条文件通道会互相抢配对")
	}
}
