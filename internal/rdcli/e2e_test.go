// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package rdcli

import (
	"bytes"
	"context"
	"testing"
	"time"

	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// TestEndToEndRelayPairing 端到端验证完整链路：
//
//	signal 握手 → relay 配对 → crypto 端到端加密 → proto 帧传输。
//
// 这是“受助机屏幕 → 操作员”的最小可运行闭环（中继只搬密文）。
func TestEndToEndRelayPairing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1) 启动 hbbr 中继
	relaySrv, err := relay.New("127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go relaySrv.Serve(ctx)

	// 2) 启动 hbbs 信令，告知前端中继地址
	sig := signal.New(relaySrv.Addr())

	// 3) 双方生成 NaCl 密钥；受助机建立一次性会话（机器码 + 临时会话 ID）
	const (
		e2eMachine = "MC-HOST"
		e2eSession = "RD-E2E"
	)
	hostKP, _ := crypto.GenerateKeyPair()
	viewerKP, _ := crypto.GenerateKeyPair()
	if err := sig.CreateSession(e2eMachine, e2eSession, hostKP.PublicBytes()); err != nil {
		t.Fatal(err)
	}

	// 4) viewer 请求配对，拿到 token(=会话 ID)、中继地址、host 公钥
	pair, err := sig.Pair(e2eMachine, e2eSession)
	if err != nil {
		t.Fatalf("配对请求失败: %v", err)
	}
	if pair.RelayAddr != relaySrv.Addr() {
		t.Fatalf("中继地址不一致: %s", pair.RelayAddr)
	}
	if pair.Token != e2eSession {
		t.Fatalf("配对令牌应为会话 ID，实际: %s", pair.Token)
	}

	// 5) 双方各自连中继并握手（同 token 配对）
	hostConn, err := relay.Dial(ctx, pair.RelayAddr, pair.Token, "")
	if err != nil {
		t.Fatalf("host 连接中继失败: %v", err)
	}
	defer hostConn.Close()
	viewerConn, err := relay.Dial(ctx, pair.RelayAddr, pair.Token, "")
	if err != nil {
		t.Fatalf("viewer 连接中继失败: %v", err)
	}
	defer viewerConn.Close()

	// 6) 互取对端公钥，构造端到端加密会话
	hostPub := pair.PubKey            // 受助机本轮临时公钥（CreateSession 登记）
	viewerPub := viewerKP.PublicBytes() // 操作员公钥
	hostSess, _ := crypto.NewSession(hostKP, viewerPub)
	viewerSess, _ := crypto.NewSession(viewerKP, hostPub)

	// 7) 受助机采集一帧 → 加密 → 经中继发往操作员
	cap := capture.NewHeadlessCapturer(32, 24)
	f, err := cap.Capture()
	if err != nil {
		t.Fatal(err)
	}
	frame := &proto.Frame{Width: uint32(f.Width), Height: uint32(f.Height), Format: 0, Data: f.RGBA}
	body := frame.Marshal()
	env := &proto.Envelope{Type: proto.MsgFrame, From: e2eMachine, To: e2eMachine, Body: body}
	sealed, err := hostSess.Seal(env.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.WriteFrame(hostConn, sealed); err != nil {
		t.Fatalf("host 发送失败: %v", err)
	}

	// 8) 操作员接收 → 解密 → 解析出 Frame
	incoming, err := transport.ReadFrame(viewerConn)
	if err != nil {
		t.Fatalf("viewer 接收失败: %v", err)
	}
	plain, err := viewerSess.Open(incoming)
	if err != nil {
		t.Fatalf("viewer 解密失败: %v", err)
	}
	gotEnv := &proto.Envelope{}
	if err := gotEnv.Unmarshal(plain); err != nil {
		t.Fatal(err)
	}
	gotFrame := &proto.Frame{}
	if err := gotFrame.Unmarshal(gotEnv.Body); err != nil {
		t.Fatal(err)
	}
	if gotFrame.Width != 32 || gotFrame.Height != 24 {
		t.Fatalf("帧尺寸错误: %dx%d", gotFrame.Width, gotFrame.Height)
	}
	if !bytes.Equal(gotFrame.Data, frame.Data) {
		t.Fatal("帧像素数据在端到端加密传输后不一致")
	}

	// 9) 操作员反向发一个输入事件（验证双向）
	input := &proto.Input{Kind: 1, X: 100, Y: 200, Buttons: 1}
	ib := input.Marshal()
	ienv := &proto.Envelope{Type: proto.MsgInput, From: e2eMachine, To: e2eMachine, Body: ib}
	isealed, _ := viewerSess.Seal(ienv.Marshal())
	if err := transport.WriteFrame(viewerConn, isealed); err != nil {
		t.Fatal(err)
	}
	hin, err := transport.ReadFrame(hostConn)
	if err != nil {
		t.Fatalf("host 接收输入失败: %v", err)
	}
	hplain, err := hostSess.Open(hin)
	if err != nil {
		t.Fatalf("host 解密输入失败: %v", err)
	}
	henv := &proto.Envelope{}
	if err := henv.Unmarshal(hplain); err != nil {
		t.Fatal(err)
	}
	gotInput := &proto.Input{}
	if err := gotInput.Unmarshal(henv.Body); err != nil {
		t.Fatal(err)
	}
	if gotInput.X != 100 || gotInput.Y != 200 {
		t.Fatalf("输入事件不一致: %+v", gotInput)
	}
}
