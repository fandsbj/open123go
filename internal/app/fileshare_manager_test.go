// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"testing"
)

// TestFileShareManagerReleaseIdentity 回归：同一 token 重复共享（重新共享/操作员重连）
// 时，旧接收端退出必须用 release（身份比对）清理，不得误杀刚接棒的新接收端。
//
// 复现路径（修复前）：start(ft, cancel1) → start(ft, cancel2)（cancel1 被触发，
// 旧接收端 G1 返回）→ G1 无条件 stop(ft) → stop 查表拿到的是 cancel2 → 新接收端
// G2 被当场杀掉 → 该 token 上双向文件传输从此全部等不到对方。
func TestFileShareManagerReleaseIdentity(t *testing.T) {
	m := NewFileShareManager()

	ctx1, cancel1 := context.WithCancel(context.Background())
	slot1 := m.start("tok", cancel1)

	ctx2, cancel2 := context.WithCancel(context.Background())
	slot2 := m.start("tok", cancel2) // 重复共享：旧 ctx1 应被取消

	// 旧接收端被顶掉：ctx1 必须已取消。
	select {
	case <-ctx1.Done():
	default:
		t.Fatal("重复 start 后旧 ctx 未被取消")
	}
	// 新接收端必须仍然存活。
	select {
	case <-ctx2.Done():
		t.Fatal("重复 start 后新 ctx 被误取消")
	default:
	}

	// 旧接收端退出：release 只允许清理「自己仍登记在表」的情况。
	m.release("tok", slot1)
	select {
	case <-ctx2.Done():
		t.Fatal("旧接收端 release 误杀了新接收端")
	default:
	}

	// 新接收端退出：release 清掉自己的槽位。
	m.release("tok", slot2)
	if m.active("tok") {
		t.Fatal("新接收端 release 后槽位未清理")
	}
	if err := ctx2.Err(); err == nil {
		t.Fatal("新接收端 release 后自身 ctx 未取消")
	}

	// 直接 stop：无条件清理（手动停止共享路径）。
	ctx3, cancel3 := context.WithCancel(context.Background())
	m.start("tok2", cancel3)
	m.stop("tok2")
	if err := ctx3.Err(); err == nil {
		t.Fatal("stop 后 ctx 未取消")
	}
	if m.active("tok2") {
		t.Fatal("stop 后槽位未清理")
	}
}
