// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import "testing"

func TestSignalPair(t *testing.T) {
	s := New("relay.example:8443")
	// 受助机建立一次会话：机器码 + 临时会话 ID + 本轮公钥。
	if err := s.CreateSession("mc-1", "sess-1", make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if !s.HasPeer("mc-1") {
		t.Fatal("host 应在线")
	}
	pair, err := s.Pair("mc-1", "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if pair.RelayAddr != "relay.example:8443" {
		t.Fatalf("中继地址错误: %s", pair.RelayAddr)
	}
	if pair.Token != "sess-1" { // token 即会话 ID（两端共用的中继配对令牌）
		t.Fatalf("token 应为会话 ID，实际: %s", pair.Token)
	}
	if len(pair.PubKey) != 32 {
		t.Fatalf("公钥长度错误: %d", len(pair.PubKey))
	}

	// 机器码与会话不匹配应失败。
	if _, err := s.Pair("mc-2", "sess-1"); err == nil {
		t.Fatal("机器码不匹配也应失败")
	}
	// 不存在的会话应失败。
	if _, err := s.Pair("mc-1", "offline"); err == nil {
		t.Fatal("对不存在会话配对应失败")
	}

	// 撤销后不应再可配对。
	if err := s.RevokeSession("mc-1", "sess-1"); err != nil {
		t.Fatal(err)
	}
	if s.HasSession("mc-1", "sess-1") {
		t.Fatal("撤销后会话不应存在")
	}
	if _, err := s.Pair("mc-1", "sess-1"); err == nil {
		t.Fatal("撤销后配对应失败")
	}
}
