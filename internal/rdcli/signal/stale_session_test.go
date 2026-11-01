// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"bytes"
	"strings"
	"testing"
)

func fixedPub(b byte) []byte {
	pub := make([]byte, 32)
	pub[0] = b
	return pub
}

// TestCreateSessionSameMachineReregisters 固定「长期有效」会话 ID 的核心回归：
// 上次共享因进程被杀 / 断网没走 RevokeSession 时，服务端残留旧条目。同一台机器
// 再次开始共享必须幂等重登记（换新公钥、续期），而不是 400「会话已存在」把用户
// 挡在门外；不同机器码占用同一 ID 仍必须拒绝（防两台机器串台）。
func TestCreateSessionSameMachineReregisters(t *testing.T) {
	svc := NewService("relay.example.com:18443", nil, "", "relay.example.com:18443")
	const mc, sid = "MC-A", "SESS-FIXED1"

	if err := svc.CreateSession(mc, sid, fixedPub(1)); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	// 模拟残留：同机同 ID 再次创建（每轮会话公钥都会重新生成）。
	if err := svc.CreateSession(mc, sid, fixedPub(2)); err != nil {
		t.Fatalf("同机重登记不应报错（残留条目场景）: %v", err)
	}
	res, err := svc.Pair(mc, sid)
	if err != nil {
		t.Fatalf("重登记后 Pair 失败: %v", err)
	}
	if !bytes.Equal(res.PubKey, fixedPub(2)) {
		t.Fatal("重登记后应换上本轮新公钥，操作员拿到的不能是旧公钥")
	}
	// 异机占用：换台机器冒用同一固定 ID，必须拒绝。
	if err := svc.CreateSession("MC-B", sid, fixedPub(3)); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("异机占用同 ID 应报「已存在」，实际 %v", err)
	}
}

// TestCreateSession400CarriesReason 服务端 400 的 body 带具体原因时，客户端必须
// 原样透出（「hbbs 返回 400：会话 X 已存在（被机器 Y 占用）」），不能只报笼统的
// 「hbbs 返回 400」——用户没法靠状态码排查。
func TestCreateSession400CarriesReason(t *testing.T) {
	base := newTestService(t, "")
	c := newProbeClient(base, "")

	if err := c.CreateSession("MC-A", "SESS-DUP2", fixedPub(1)); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	err := c.CreateSession("MC-B", "SESS-DUP2", fixedPub(2))
	if err == nil {
		t.Fatal("异机占用同 ID 应失败")
	}
	if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("400 应透出服务端原因「已存在」，实际 %q", err)
	}
}
