// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/relay"
	"open123go/internal/rdcli/signal"
)

// ---- 测试用可控采集器：内容是确定的，便于断言脏矩形 ----

type scriptedCapturer struct {
	mu   sync.Mutex
	w, h int
	buf  []byte
}

func newScriptedCapturer(w, h int) *scriptedCapturer {
	return &scriptedCapturer{w: w, h: h, buf: make([]byte, w*h*4)}
}

// Capture 每次都返回新缓冲（真实采集层亦如此，并顺带覆盖差分器的别名安全）。
func (c *scriptedCapturer) Capture() (*capture.Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, len(c.buf))
	copy(out, c.buf)
	return &capture.Frame{Width: c.w, Height: c.h, Stride: c.w * 4, RGBA: out}, nil
}

func (c *scriptedCapturer) Close() error { return nil }

// fill 在 (x,y,w,h) 填充灰度值 v（v>0 即为“画面发生了变化”）。
func (c *scriptedCapturer) fill(x, y, w, h int, v byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for j := y; j < y+h && j < c.h; j++ {
		for i := x; i < x+w && i < c.w; i++ {
			p := j*c.w*4 + i*4
			c.buf[p], c.buf[p+1], c.buf[p+2], c.buf[p+3] = v, v, v, 0xff
		}
	}
}

// ---- 会话夹具：inproc 信令(hbbs) + 进程内中继(hbbr) + 两端会话 ----

type fixture struct {
	host   *HostSession
	viewer *ViewerSession
	cap    *scriptedCapturer
	svc    *signal.Service
	relay  string // 中继地址（供测试中重建 viewer 复用同一中继）

	frames   chan *proto.Frame
	hostChat chan *proto.Chat // host 收到的（来自 viewer 的）对话
	viewChat chan *proto.Chat // viewer 收到的（来自 host 的）对话
	inputs   chan *proto.Input
}

const testCode = "RD-TEST1" // 临时会话 ID（同时是中继 token）
const testMachineCode = "MC-TEST-HOST" // 受助机机器码（稳定身份）

func startFixture(t *testing.T, w, h int, enc codec.Format, p2p ...bool) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动中继失败: %v", err)
	}
	go func() { _ = relaySrv.Serve(ctx) }()

	svc := signal.NewService(relaySrv.Addr(), nil, auth, relaySrv.Addr())
	cap := newScriptedCapturer(w, h)

	enableP2P := len(p2p) > 0 && p2p[0]
	host, err := NewHost(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode,
		RelayAddr:   relaySrv.Addr(),
		Auth:      auth,
		Capturer:  cap,
		Encoder:   enc,
		TileW:     32,
		TileH:     32,
		P2P:       enableP2P,
	}, &inprocSignal{svc: svc})
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := NewViewer(&Config{
		MachineCode: testMachineCode,
		SessionID:   testCode,
		RelayAddr:   relaySrv.Addr(),
		Auth:      auth,
		P2P:       enableP2P,
	}, &inprocSignal{svc: svc})
	if err != nil {
		t.Fatal(err)
	}

	fx := &fixture{
		host: host, viewer: viewer, cap: cap, svc: svc, relay: relaySrv.Addr(),
		frames:   make(chan *proto.Frame, 256),
		hostChat: make(chan *proto.Chat, 16),
		viewChat: make(chan *proto.Chat, 16),
		inputs:   make(chan *proto.Input, 16),
	}
	host.InputHandler = func(in *proto.Input) { push(fx.inputs, in) }
	host.ChatHandler = func(c *proto.Chat) { push(fx.hostChat, c) }
	viewer.FrameHandler = func(f *proto.Frame) { push(fx.frames, f) }
	viewer.ChatHandler = func(c *proto.Chat) { push(fx.viewChat, c) }

	// 受助机与操作员并发启动：ExchangeKey 需要两端同时在线才能配齐公钥。
	// 但受助机需先完成信令注册，操作员才能配对——先等注册可见再启动操作员。
	errHost := make(chan error, 1)
	errViewer := make(chan error, 1)
	go func() { errHost <- host.Start() }()
	waitUntil(t, 5*time.Second, func() bool { return svc.HasPeer(testMachineCode) }, "host 未在超时内完成信令注册")
	go func() { errViewer <- viewer.Start() }()
	waitErr(t, errHost, 20*time.Second, "host 启动")
	waitErr(t, errViewer, 20*time.Second, "viewer 启动")

	t.Cleanup(func() { host.Stop(); viewer.Stop() })
	return fx
}

func push[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

func waitUntil(t *testing.T, d time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitErr(t *testing.T, ch chan error, d time.Duration, what string) {
	t.Helper()
	select {
	case e := <-ch:
		if e != nil {
			t.Fatalf("%s失败: %v", what, e)
		}
	case <-time.After(d):
		t.Fatalf("%s超时", what)
	}
}

// waitFrame 等待满足条件的帧。
func (fx *fixture) waitFrame(t *testing.T, d time.Duration, cond func(*proto.Frame) bool) *proto.Frame {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case f := <-fx.frames:
			if cond(f) {
				return f
			}
		case <-deadline:
			t.Fatal("等待满足条件的帧超时")
			return nil
		}
	}
}

// settle 排空在途帧并等片刻，让“操作员加入 → 受助机补发关键帧”这轮交互走完。
//
// 必要性：操作员 Start 时会主动请求关键帧，受助机据此整屏补发一帧；若不停等，
// 这次关键帧会把紧随其后的画面变化一并吸收，导致断言把关键帧当成增量帧（或反之）。
func (fx *fixture) settle(quiet time.Duration) {
	time.Sleep(quiet)
	for len(fx.frames) > 0 {
		<-fx.frames
	}
}

// TestHostViewerEndToEnd 端到端闭环：受助机采集 → 编码加密 → 中继 → 操作员解密，
// 且操作员回传的键鼠输入被受助机收到。
func TestHostViewerEndToEnd(t *testing.T) {
	fx := startFixture(t, 96, 64, codec.FormatDeflate)

	// 首帧必须是整屏关键帧
	kf := fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	if kf.Width != 96 || kf.Height != 64 {
		t.Fatalf("关键帧尺寸异常: %dx%d", kf.Width, kf.Height)
	}
	if kf.Format != uint32(codec.FormatDeflate) {
		t.Fatalf("关键帧格式应为 deflate，实际 %d", kf.Format)
	}
	if len(kf.Data) == 0 {
		t.Fatal("关键帧数据为空")
	}
	if x, y, w, h := kf.Rect(); x != 0 || y != 0 || w != 96 || h != 64 {
		t.Fatalf("关键帧矩形错误: %d,%d,%d,%d", x, y, w, h)
	}

	// 输入回传
	if err := fx.viewer.SendInput(&proto.Input{Kind: proto.InputDown, X: 10, Y: 20, Buttons: 1}); err != nil {
		t.Fatalf("发送输入失败: %v", err)
	}
	select {
	case in := <-fx.inputs:
		if in.X != 10 || in.Y != 20 || in.Kind != proto.InputDown {
			t.Fatalf("受助机收到的输入不一致: %+v", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("受助机未在超时内收到输入")
	}
}

// TestFrameDiffSendsOnlyDirtyRect 验证“帧差分”真的只发脏矩形：
// 只改左上角一个 8×8 的像素块，操作员应收到一个仅覆盖该图块的小矩形帧。
func TestFrameDiffSendsOnlyDirtyRect(t *testing.T) {
	fx := startFixture(t, 128, 128, codec.FormatDeflate)

	// 先拿到关键帧，确认差分器基线已建立；再等交互稳定
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	fx.settle(400 * time.Millisecond)

	fx.cap.fill(2, 3, 8, 8, 200)

	f := fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return !f.Full() })
	x, y, w, h := f.Rect()
	if x != 0 || y != 0 || w != 32 || h != 32 {
		t.Fatalf("期望仅左上 32×32 图块被标记，实际矩形 %d,%d,%d,%d", x, y, w, h)
	}
	if f.Seq == 0 {
		t.Fatal("增量帧应带递增序号（自适应码率依赖它做确认）")
	}
	if len(f.Data) == 0 {
		t.Fatal("增量帧数据为空")
	}
	// 小图块的数据量必须远小于整屏原始像素（128*128*4 = 64KB）
	if len(f.Data) >= 128*128*4 {
		t.Fatalf("增量帧应显著小于整屏原始数据，实际 %d 字节", len(f.Data))
	}
}

// TestStaticScreenSendsNothing 静止画面应在首帧之后不再产生任何帧（零带宽）。
func TestStaticScreenSendsNothing(t *testing.T) {
	fx := startFixture(t, 128, 128, codec.FormatDeflate)
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	fx.settle(400 * time.Millisecond) // 静止画面下排空后不应再有帧

	time.Sleep(600 * time.Millisecond) // 静止画面下约 12 个采集节拍
	if n := len(fx.frames); n != 0 {
		t.Fatalf("静止画面不应继续发帧，实际 %d 帧", n)
	}
}

// TestChatRoundTripBothDirections 文本对话双向闭环（协助时互传命令）。
func TestChatRoundTripBothDirections(t *testing.T) {
	fx := startFixture(t, 64, 48, codec.FormatDeflate)

	// 操作员 → 受助机
	if err := fx.viewer.SendChat("systemctl restart nginx", true); err != nil {
		t.Fatalf("viewer 发送对话失败: %v", err)
	}
	select {
	case c := <-fx.hostChat:
		if c.Text != "systemctl restart nginx" || !c.ToClipboard || c.From != "viewer" {
			t.Fatalf("受助机收到的对话不一致: %+v", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("受助机未在超时内收到对话")
	}

	// 受助机 → 操作员（含中文与换行）
	text := "已重启完成\n日志：tail -f /var/log/nginx/error.log"
	if err := fx.host.SendChat(text, false); err != nil {
		t.Fatalf("host 发送对话失败: %v", err)
	}
	select {
	case c := <-fx.viewChat:
		if c.Text != text || c.ToClipboard || c.From != "host" {
			t.Fatalf("操作员收到的对话不一致: %+v", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("操作员未在超时内收到对话")
	}
}

// TestViewerJoinTriggersKeyframe 操作员中途加入时，受助机必须补发整屏关键帧——
// 否则画布永远只有零散碎片。
func TestViewerJoinTriggersKeyframe(t *testing.T) {
	fx := startFixture(t, 96, 96, codec.FormatDeflate)

	// 等第一帧关键帧过去，并把后续帧排空（受助机已进入增量模式）
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	fx.settle(400 * time.Millisecond)
	fx.cap.fill(40, 40, 8, 8, 120) // 制造一点变化，确保不是“静止无帧”的假象
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return !f.Full() })

	// 操作员要求刷新（真实场景：画布尺寸变化 / 花屏 / 重新加入）
	if err := fx.viewer.RequestKeyframe(); err != nil {
		t.Fatalf("请求关键帧失败: %v", err)
	}
	kf := fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	if x, y, w, h := kf.Rect(); x != 0 || y != 0 || w != 96 || h != 96 {
		t.Fatalf("关键帧矩形应覆盖整屏，实际 %d,%d,%d,%d", x, y, w, h)
	}
}

// TestJPEGEncoderPath 有损编码路径同样可闭环（格式号如实上报）。
func TestJPEGEncoderPath(t *testing.T) {
	fx := startFixture(t, 64, 64, codec.FormatJPEG)
	kf := fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	if kf.Format != uint32(codec.FormatJPEG) {
		t.Fatalf("关键帧格式应为 jpeg，实际 %d", kf.Format)
	}
	if len(kf.Data) < 4 || kf.Data[0] != 0xFF || kf.Data[1] != 0xD8 {
		t.Fatalf("JPEG 数据缺少 SOI 标记: %v", kf.Data[:minInt(4, len(kf.Data))])
	}
}

// TestHostTelemetryAvailable 会话对外可读到自适应码率档位（UI 展示用）。
func TestHostTelemetryAvailable(t *testing.T) {
	fx := startFixture(t, 64, 64, codec.FormatDeflate)
	fx.waitFrame(t, 5*time.Second, func(f *proto.Frame) bool { return f.Full() })
	tel := fx.host.Telemetry()
	if tel.Rate.FPS <= 0 || tel.Rate.Scale < 1 {
		t.Fatalf("档位不合理: %+v", tel.Rate)
	}
	if tel.BacklogB < 0 {
		t.Fatalf("积压不应为负: %d", tel.BacklogB)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
