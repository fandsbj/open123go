// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"io"
	"testing"
	"time"

	"open123go/internal/rdcli/relay"
)

// TestRelayRawRoundTrip 诊断：两端裸 relay.Dial（同 token），B 写数据看 A 能否收到。
// 用于隔离「中继是否真的把 second 的数据 pipe 给 first」。
func TestRelayRawRoundTrip(t *testing.T) {
	const auth = "secret"
	rs, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = rs.Serve(ctx) }()

	const tok = "DIAG-TOK"
	aDone := make(chan error, 1)
	go func() {
		connA, e := relay.Dial(ctx, rs.Addr(), tok, auth)
		if e != nil {
			t.Logf("A dial 失败: %v", e)
			aDone <- e
			return
		}
		defer connA.Close()
		buf := make([]byte, 4)
		if _, e := io.ReadFull(connA, buf); e != nil {
			aDone <- e
			return
		}
		t.Logf("A 收到: %q", string(buf))
		if string(buf) != "PING" {
			aDone <- io.ErrClosedPipe
			return
		}
		aDone <- nil
	}()

	time.Sleep(200 * time.Millisecond)
	connB, err := relay.Dial(ctx, rs.Addr(), tok, auth)
	if err != nil {
		t.Fatalf("B dial 失败: %v", err)
	}
	defer connB.Close()
	if _, err := connB.Write([]byte("PING")); err != nil {
		t.Fatalf("B 写失败: %v", err)
	}
	select {
	case e := <-aDone:
		if e != nil {
			t.Fatalf("A 收数据失败: %v", e)
		}
		t.Log("中继双向回环 OK")
	case <-time.After(5 * time.Second):
		t.Fatal("A 5s 内未收到 B 的数据（中继未 pipe）")
	}
}
