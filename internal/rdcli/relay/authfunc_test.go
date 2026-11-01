// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package relay

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestAuthFuncTakesOverAuthDecision AuthFunc 一旦注入就完全接管鉴权判断。
//
// 为什么要单测这条：中继与信令必须共用同一套鉴权结论。若中继只看 AuthSecret
// （而启用设备凭据时它通常是空的），就会出现"信令放行、一中继就被拒"的割裂，
// 而现象是"能连上但一直黑屏"，极难定位到鉴权层。
func TestAuthFuncTakesOverAuthDecision(t *testing.T) {
	srv := newRelayForTest(t, "") // 刻意不设共享口令
	var seen []string
	srv.AuthFunc = func(cred string) error {
		seen = append(seen, cred)
		if cred == "c1.good.cred" {
			return nil
		}
		return errors.New("设备凭据无效或已被吊销（请在客户端用注册码重新激活）")
	}
	ctx := context.Background()

	// 正确凭据：应能建连并配对转发
	a, err := Dial(ctx, srv.Addr(), "tok-auth", "c1.good.cred")
	if err != nil {
		t.Fatalf("正确凭据应放行: %v", err)
	}
	defer a.Close()
	b, err := Dial(ctx, srv.Addr(), "tok-auth", "c1.good.cred")
	if err != nil {
		t.Fatalf("正确凭据应放行: %v", err)
	}
	defer b.Close()
	if _, err := a.Write([]byte("hello-authfunc")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := b.Read(buf)
	if err != nil {
		t.Fatalf("配对后应能转发: %v", err)
	}
	if string(buf[:n]) != "hello-authfunc" {
		t.Fatalf("转发内容不一致: %q", buf[:n])
	}

	// 错/缺凭据：必须拒绝，且原因要透传到客户端（指向"重新激活"）
	for _, bad := range []string{"", "c1.deadbeef.wrong", "老口令"} {
		_, err := Dial(ctx, srv.Addr(), "tok-auth2", bad)
		if err == nil {
			t.Fatalf("凭据 %q 应被拒绝", bad)
		}
		if !strings.Contains(err.Error(), "重新激活") {
			t.Fatalf("拒绝原因应透传到客户端，实际: %v", err)
		}
	}
	if len(seen) == 0 {
		t.Fatal("AuthFunc 未被调用")
	}
}

// TestAuthFuncNotSetKeepsLegacyBehavior 不注入 AuthFunc 时行为与历史完全一致：
// 口令为空即放行，设了口令则比对。
func TestAuthFuncNotSetKeepsLegacyBehavior(t *testing.T) {
	open := newRelayForTest(t, "")
	c, err := Dial(context.Background(), open.Addr(), "tok-open", "")
	if err != nil {
		t.Fatalf("未设口令应放行: %v", err)
	}
	defer c.Close()

	locked := newRelayForTest(t, "s3cret")
	if _, err := Dial(context.Background(), locked.Addr(), "tok-x", ""); err == nil {
		t.Fatal("设了口令却不带时应拒绝")
	}
}
