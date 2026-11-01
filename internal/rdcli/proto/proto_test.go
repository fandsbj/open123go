// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package proto

import (
	"bytes"
	"testing"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	env := &Envelope{Type: MsgFrame, From: "host-1", To: "viewer-9", Body: []byte{1, 2, 3, 4}}
	b := env.Marshal()
	got := &Envelope{}
	if err := got.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got.Type != MsgFrame || got.From != "host-1" || got.To != "viewer-9" || !bytes.Equal(got.Body, env.Body) {
		t.Fatalf("Envelope 往返不一致: %+v", got)
	}
}

func TestRegisterRoundTrip(t *testing.T) {
	m := &Register{ID: "abc", Name: "受助机", PubKey: make([]byte, 32)}
	b := m.Marshal()
	got := &Register{}
	if err := got.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got.ID != m.ID || got.Name != m.Name || !bytes.Equal(got.PubKey, m.PubKey) {
		t.Fatalf("Register 往返不一致: %+v", got)
	}
}

func TestRelayRoundTrip(t *testing.T) {
	m := &Relay{Token: "tk-123", ServerAddr: "relay.example:8443", Stun: []string{"stun:1", "stun:2"}}
	b := m.Marshal()
	got := &Relay{}
	if err := got.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got.Token != m.Token || got.ServerAddr != m.ServerAddr || len(got.Stun) != 2 {
		t.Fatalf("Relay 往返不一致: %+v", got)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	m := &Frame{Width: 1920, Height: 1080, Format: 0, Data: bytes.Repeat([]byte{0x7F, 0x80, 0x00, 0xFF}, 100)}
	b := m.Marshal()
	got := &Frame{}
	if err := got.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got.Width != 1920 || got.Height != 1080 || !bytes.Equal(got.Data, m.Data) {
		t.Fatalf("Frame 往返不一致: %+v", got)
	}
}

func TestInputRoundTrip(t *testing.T) {
	m := &Input{Kind: 4, X: 100, Y: 200, Buttons: 1, Key: 0x41, Down: true}
	b := m.Marshal()
	got := &Input{}
	if err := got.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got.Kind != 4 || got.X != 100 || got.Y != 200 || !got.Down || got.Key != 0x41 {
		t.Fatalf("Input 往返不一致: %+v", got)
	}
}

// TestFrameRectRoundTrip 验证脏矩形增量帧的新字段往返一致。
func TestFrameRectRoundTrip(t *testing.T) {
	m := &Frame{
		Width: 1920, Height: 1080, Format: 2,
		Data: []byte{9, 8, 7},
		X:    64, Y: 128, W: 256, H: 192,
		Kind: 1, Seq: 4321,
	}
	got := &Frame{}
	if err := got.Unmarshal(m.Marshal()); err != nil {
		t.Fatal(err)
	}
	if got.X != 64 || got.Y != 128 || got.W != 256 || got.H != 192 || got.Kind != 1 || got.Seq != 4321 {
		t.Fatalf("Frame 矩形字段往返不一致: %+v", got)
	}
	if x, y, w, h := got.Rect(); x != 64 || y != 128 || w != 256 || h != 192 {
		t.Fatalf("Rect() 解算错误: %d,%d,%d,%d", x, y, w, h)
	}
	if got.Full() {
		t.Fatal("Kind=1 应为增量帧")
	}
}

// TestFrameLegacyCompat 旧端只发 1-4 号字段（无矩形信息）时，
// Rect() 必须回退为整屏且 Full() 为 true，保证向后兼容。
func TestFrameLegacyCompat(t *testing.T) {
	m := &Frame{Width: 800, Height: 600, Format: 0, Data: []byte{1}}
	got := &Frame{}
	if err := got.Unmarshal(m.Marshal()); err != nil {
		t.Fatal(err)
	}
	if x, y, w, h := got.Rect(); x != 0 || y != 0 || w != 800 || h != 600 {
		t.Fatalf("旧端帧应回退整屏，实际 %d,%d,%d,%d", x, y, w, h)
	}
	if !got.Full() {
		t.Fatal("旧端帧应视为关键帧")
	}
}

func TestChatRoundTrip(t *testing.T) {
	m := &Chat{From: "viewer", Text: "systemctl restart nginx", TS: 1727000000123, ToClipboard: true}
	got := &Chat{}
	if err := got.Unmarshal(m.Marshal()); err != nil {
		t.Fatal(err)
	}
	if got.From != m.From || got.Text != m.Text || got.TS != m.TS || !got.ToClipboard {
		t.Fatalf("Chat 往返不一致: %+v", got)
	}
	// 中文与换行必须无损
	m2 := &Chat{From: "host", Text: "第一行\n第二行：中文/emoji ✅"}
	got2 := &Chat{}
	if err := got2.Unmarshal(m2.Marshal()); err != nil {
		t.Fatal(err)
	}
	if got2.Text != m2.Text {
		t.Fatalf("Chat 文本往返不一致: %q", got2.Text)
	}
}

func TestStatsAndControlRoundTrip(t *testing.T) {
	s := &Stats{AckSeq: 98765, Kbps: 4321, Drop: 3}
	gotS := &Stats{}
	if err := gotS.Unmarshal(s.Marshal()); err != nil {
		t.Fatal(err)
	}
	if gotS.AckSeq != 98765 || gotS.Kbps != 4321 || gotS.Drop != 3 {
		t.Fatalf("Stats 往返不一致: %+v", gotS)
	}

	c := &Control{Kind: CtrlRequestKeyframe, W: 1280, H: 800}
	gotC := &Control{}
	if err := gotC.Unmarshal(c.Marshal()); err != nil {
		t.Fatal(err)
	}
	if gotC.Kind != CtrlRequestKeyframe || gotC.W != 1280 || gotC.H != 800 {
		t.Fatalf("Control 往返不一致: %+v", gotC)
	}
}

// TestEnvelopeCarriesChatAndStats 验证新消息能通过外层信封承载（会话层实际用到的形态）。
func TestEnvelopeCarriesChatAndStats(t *testing.T) {
	chat := &Chat{From: "viewer", Text: "ls -al /var/log"}
	env := &Envelope{Type: MsgChat, From: "viewer", To: "RD-1", Body: chat.Marshal()}
	got := &Envelope{}
	if err := got.Unmarshal(env.Marshal()); err != nil {
		t.Fatal(err)
	}
	if got.Type != MsgChat {
		t.Fatalf("信封类型错误: %v", got.Type)
	}
	back := &Chat{}
	if err := back.Unmarshal(got.Body); err != nil {
		t.Fatal(err)
	}
	if back.Text != chat.Text {
		t.Fatalf("信封内 Chat 不一致: %q", back.Text)
	}
}
