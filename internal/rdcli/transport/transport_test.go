// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package transport

import (
	"context"
	"testing"
	"time"
)

// echoServer 接受一条 Link，回显收到的所有帧（直到关闭）。
func echoServer(t *testing.T, ln Listener, done chan struct{}) {
	t.Helper()
	ctx := context.Background()
	for {
		l, err := ln.Accept(ctx)
		if err != nil {
			close(done)
			return
		}
		go func(c Link) {
			defer c.Close()
			for {
				f, err := ReadFrame(c)
				if err != nil {
					return
				}
				if err := WriteFrame(c, f); err != nil {
					return
				}
			}
		}(l)
	}
}

func TestQUICRoundTrip(t *testing.T) {
	cert, err := GenerateSelfSigned("rdcli")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ListenQUIC("127.0.0.1:0", ServerTLS(cert), baseQUICConfig())
	if err != nil {
		t.Fatalf("ListenQUIC: %v", err)
	}
	defer srv.Close()
	done := make(chan struct{})
	go echoServer(t, srv, done)

	cli, err := DialQUIC(context.Background(), srv.Addr().String(), ClientTLSInsecure("rdcli"), baseQUICConfig())
	if err != nil {
		t.Fatalf("DialQUIC: %v", err)
	}
	defer cli.Close()

	payload := []byte("hello-quic-frame")
	if err := WriteFrame(cli, payload); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(cli)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("QUIC 回显不一致: %q", got)
	}
}

func TestKCPRoundTrip(t *testing.T) {
	key := []byte("rdcli-kcp-secret-1234567890")
	srv, err := ListenKCP("127.0.0.1:0", key)
	if err != nil {
		t.Fatalf("ListenKCP: %v", err)
	}
	defer srv.Close()
	done := make(chan struct{})
	go echoServer(t, srv, done)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := DialKCP(ctx, srv.Addr().String(), key)
	if err != nil {
		t.Fatalf("DialKCP: %v", err)
	}
	defer cli.Close()

	payload := []byte("hello-kcp-frame")
	if err := WriteFrame(cli, payload); err != nil {
		t.Fatal(err)
	}
	// KCP 握手与重传需要少量时间
	got := make(chan []byte, 1)
	go func() {
		b, e := ReadFrame(cli)
		if e == nil {
			got <- b
		}
	}()
	select {
	case b := <-got:
		if string(b) != string(payload) {
			t.Fatalf("KCP 回显不一致: %q", b)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("KCP 在超时内未收到回显")
	}
}
