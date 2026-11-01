// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package relay

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"open123go/internal/rdcli/transport"
)

func TestRelayPairAndForward(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srv, err := New("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ctx)

	a, err := Dial(ctx, srv.Addr(), "tok-1", "")
	if err != nil {
		t.Fatalf("a 连接失败: %v", err)
	}
	defer a.Close()
	b, err := Dial(ctx, srv.Addr(), "tok-1", "")
	if err != nil {
		t.Fatalf("b 连接失败: %v", err)
	}
	defer b.Close()

	if err := transport.WriteFrame(a, []byte("hello-relay")); err != nil {
		t.Fatal(err)
	}
	got, err := transport.ReadFrame(b)
	if err != nil {
		t.Fatalf("b 读取失败: %v", err)
	}
	if string(got) != "hello-relay" {
		t.Fatalf("转发内容不一致: %q", got)
	}
}

// newRelayForTest 起一个指定口令的进程内中继。
func newRelayForTest(t *testing.T, auth string) *Server {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	srv, err := NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ctx)
	return srv
}

// TestReadHandshakeLineDropsNothing 固定「握手读取不得预读」这一性质。
//
// 这是 bufio.Reader 的经典坑：它会把换行之后的字节一并读进自己的缓冲区，而握手
// 完成后连接会被直接交给 pump 从**裸连接**拷贝，那些字节就永久丢了——表现为
// “配对成功但首帧解密失败”，极难定位。故这里断言换行之后的内容仍留在底层 reader 里；
// 若把实现改回 bufio.Reader，本用例必然失败。
func TestReadHandshakeLineDropsNothing(t *testing.T) {
	const payload = "PAYLOAD-AFTER-HANDSHAKE"
	r := strings.NewReader("RDRT token123\n" + payload)
	line, err := readHandshakeLine(r)
	if err != nil {
		t.Fatalf("读握手行失败: %v", err)
	}
	if line != "RDRT token123" {
		t.Fatalf("握手行内容不符: %q", line)
	}
	rest, _ := io.ReadAll(r)
	if string(rest) != payload {
		t.Fatalf("握手读取吞掉了后续数据: 得到 %q，期望 %q", rest, payload)
	}
}

// TestHandshakeAckReportsAuthMismatch 口令不对时必须给出明确原因，而不是静默断开——
// 静默断开会让用户去查网络和防火墙，而问题其实在配置里。
func TestHandshakeAckReportsAuthMismatch(t *testing.T) {
	srv := newRelayForTest(t, "s3cret")
	ctx := context.Background()

	ok, err := Dial(ctx, srv.Addr(), "tok", "s3cret")
	if err != nil {
		t.Fatalf("口令正确却连接失败: %v", err)
	}
	defer ok.Close()

	for _, bad := range []string{"", "wrong"} {
		_, err := Dial(ctx, srv.Addr(), "tok", bad)
		if err == nil {
			t.Fatalf("口令 %q 应被拒绝", bad)
		}
		if !strings.Contains(err.Error(), "共享口令") {
			t.Fatalf("口令 %q 的错误信息应点明是共享口令问题，实际: %v", bad, err)
		}
	}
}

// TestLegacyHandshakeStillAccepted 老客户端（RDRT 前缀、不读应答）必须继续可用：
// 服务端在老握手上**一个字节都不该回**，否则那行文本会被老客户端当成第一个密文帧。
func TestLegacyHandshakeStillAccepted(t *testing.T) {
	srv := newRelayForTest(t, "s3cret")
	a := legacyDial(t, srv.Addr(), "tok-legacy", "s3cret")
	defer a.Close()
	b := legacyDial(t, srv.Addr(), "tok-legacy", "s3cret")
	defer b.Close()

	// 配对成功后 a 不应收到任何服务端应答
	_ = a.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	buf := make([]byte, 32)
	if n, err := a.Read(buf); err == nil {
		t.Fatalf("老握手不应收到服务端应答，却读到 %q", buf[:n])
	}
	_ = a.SetReadDeadline(time.Time{})

	if err := transport.WriteFrame(a, []byte("legacy-ok")); err != nil {
		t.Fatal(err)
	}
	got, err := transport.ReadFrame(b)
	if err != nil {
		t.Fatalf("老握手链路读帧失败: %v", err)
	}
	if string(got) != "legacy-ok" {
		t.Fatalf("老握手链路转发内容不符: %q", got)
	}
}

// legacyDial 用**老握手**（RDRT 前缀、不读应答）连接，模拟未升级的客户端。
func legacyDial(t *testing.T, addr, token, auth string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	line := handshakePrefix + token
	if auth != "" {
		line += " " + auth
	}
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	return c
}

// TestHandshakeAndFirstFrameInOneWrite 握手与第一个数据帧在**同一次 Write** 中到达时，
// 首帧不得被吞掉（bufio 预读的真实后果）。
func TestHandshakeAndFirstFrameInOneWrite(t *testing.T) {
	srv := newRelayForTest(t, "")
	ctx := context.Background()

	// 先让一端进入等待，保证第二个连接一到就配对。
	waiter, err := Dial(ctx, srv.Addr(), "tok-one", "")
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()

	const payload = "first-frame"
	raw, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	blob := make([]byte, 0, 32+4+len(payload))
	blob = append(blob, []byte(handshakePrefixAck+"tok-one\n")...)
	blob = binary.BigEndian.AppendUint32(blob, uint32(len(payload)))
	blob = append(blob, payload...)
	if _, err := raw.Write(blob); err != nil {
		t.Fatal(err)
	}
	if err := readAck(raw, 2*time.Second); err != nil {
		t.Fatalf("握手应答异常: %v", err)
	}

	got, err := transport.ReadFrame(waiter)
	if err != nil {
		t.Fatalf("等待端读首帧失败（首帧被握手预读吞掉了？）: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("首帧内容不符: %q", got)
	}
}

// TestClassifyAck 应答行解析。
func TestClassifyAck(t *testing.T) {
	if err := classifyAck(okLine); err != nil {
		t.Fatalf("%q 应被接受: %v", okLine, err)
	}
	err := classifyAck(errPrefix + "共享口令不匹配（服务端 -auth 与客户端 rdcli.auth 必须一致）")
	if err == nil || !strings.Contains(err.Error(), "共享口令") {
		t.Fatalf("拒绝应答应带出原因，实际 %v", err)
	}
	if err := classifyAck("HTTP/1.1 400 Bad Request"); err == nil {
		t.Fatal("非本协议的应答应报错，避免把打错端口当成成功")
	}
}
