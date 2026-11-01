// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
	"open123go/internal/remote"
)

// TestStopNotifiesViewer 验证：受助机停止共享后，操作员（viewer）必须在短时内通过
// CtrlSessionEnd 收到“会话结束”信号（v.Done() 关闭），而不是傻等链路重连 60s。
// 这是「控制端还不知道对方已停」的直接回归测试。
func TestStopNotifiesViewer(t *testing.T) {
	fx := startFixture(t, 64, 48, codec.FormatDeflate)
	// 先确保链路已建立（收到首帧）
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return true })

	// 受助机停止共享
	fx.host.Stop()

	select {
	case <-fx.viewer.Done():
		// 期望：CtrlSessionEnd 已送达，Done 在数秒内关闭
		t.Log("viewer 已收到会话结束通知")
	case <-time.After(5 * time.Second):
		t.Fatal("受助机停止后，操作员 5s 内仍未收到结束通知（CtrlSessionEnd 未送达）")
	}
}

// TestFileTransferOverRelay 验证文件传输「中继子通道」端到端可用：
// 一端经 internal/remote.HostFile 接收，另一端直接以 relay.Dial 模拟浏览器桥推送
// （与前端 FileSender 的 pack 协议一致：每条消息 = u32 长度 + 负载）。
func TestFileTransferOverRelay(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const token = "RD-FILE-TOKEN"
	var mu sync.Mutex
	var received []string
	onRecv := func(paths []string) {
		mu.Lock()
		received = append(received, paths...)
		mu.Unlock()
	}
	go func() {
		_ = remote.HostFile(ctx, relaySrv.Addr(), token, auth, onRecv)
	}()

	// 等接收端在信令侧完成 relay 配对登记（relay.Dial 会阻塞等配对）
	time.Sleep(300 * time.Millisecond)

	// 发送端：模拟前端 FileSender，经中继推送一个文件
	conn, err := relay.Dial(ctx, relaySrv.Addr(), token, auth)
	if err != nil {
		t.Fatalf("发送端连接中继失败: %v", err)
	}
	defer conn.Close()

	writeMsg := func(b []byte) {
		var ln [4]byte
		binary.BigEndian.PutUint32(ln[:], uint32(len(b)))
		conn.Write(ln[:])
		conn.Write(b)
	}
	// 与前端 FileSender.pack 一致：控制消息为 JSON，size 是数字（f.size 本就是 JS number）。
	type putMsgT struct {
		T    string `json:"t"`
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	putJSON := func(v any) { b, _ := json.Marshal(v); writeMsg(b) }
	putJSON(map[string]string{"t": "begin"})
	putJSON(putMsgT{T: "put", Path: "hello.txt", Size: 11})
	writeMsg([]byte("hello world")) // 文件内容（单分片，与前端 pack(data) 等价）
	putJSON(map[string]string{"t": "done"})

	// 等待接收端 onReceived
	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("文件传输超时：接收端未收到文件")
		case <-time.After(50 * time.Millisecond):
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("期望收到 1 个文件，实际 %d", len(received))
	}
	data, err := os.ReadFile(received[0])
	if err != nil {
		t.Fatalf("读取接收文件失败: %v", err)
	}
	if !bytes.Equal(data, []byte("hello world")) {
		t.Fatalf("文件内容不一致: %q", string(data))
	}
}

// TestHostStartWithStaleFixedSessionID 固定会话 ID + 上次异常退出（没走
// RevokeSession）在服务端残留旧条目：受助机再次「开始共享」必须自愈成功
// （客户端撤销残留后重试 / 服务端同机幂等重登记），而不是报
// 「建立会话失败: hbbs 返回 400」。用户报告的直接回归。
func TestHostStartWithStaleFixedSessionID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()
	svc := signal.NewService(relaySrv.Addr(), nil, auth, relaySrv.Addr())

	// 预埋残留：同机同 ID、上一轮的旧公钥（模拟进程被杀没撤销）。
	stalePub := make([]byte, 32)
	stalePub[0] = 0xAA
	if err := svc.CreateSession(testMachineCode, testCode, stalePub); err != nil {
		t.Fatalf("预埋残留条目失败: %v", err)
	}

	cap := newScriptedCapturer(64, 48)
	host, err := NewHost(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode, // 固定 ID：两次共享用同一个
		RelayAddr:   relaySrv.Addr(),
		Auth:        auth,
		Capturer:    cap,
		Encoder:     codec.FormatDeflate,
		TileW:       32,
		TileH:       32,
	}, &inprocSignal{svc: svc})
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := NewViewer(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode,
		RelayAddr:   relaySrv.Addr(),
		Auth:        auth,
	}, &inprocSignal{svc: svc})
	if err != nil {
		t.Fatal(err)
	}

	errHost := make(chan error, 1)
	errViewer := make(chan error, 1)
	go func() { errHost <- host.Start() }()
	// 关键断言：残留条目没有挡住信令注册（若 CreateSession 仍 400，这里永远等不到）。
	waitUntil(t, 5*time.Second, func() bool { return svc.HasPeer(testMachineCode) }, "残留条目下 host 未完成信令注册（自愈失败）")
	go func() { errViewer <- viewer.Start() }()
	waitErr(t, errHost, 20*time.Second, "host 启动")
	waitErr(t, errViewer, 20*time.Second, "viewer 启动")
	t.Cleanup(func() { host.Stop(); viewer.Stop() })
}
