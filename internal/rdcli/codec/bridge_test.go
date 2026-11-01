// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// ---- 内存 BridgeConn（把"页面"这一端在测试里演出来）----

type wireMsg struct {
	mt   int
	data []byte
}

type memConn struct {
	mu      sync.Mutex
	fromGo  []wireMsg
	toGo    chan wireMsg
	closed  bool
	readErr error
}

func newMemConn() *memConn {
	return &memConn{toGo: make(chan wireMsg, 16)}
}

func (m *memConn) WriteJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.WriteMessage(BridgeText, b)
}

func (m *memConn) WriteMessage(mt int, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("连接已关闭")
	}
	m.fromGo = append(m.fromGo, wireMsg{mt: mt, data: append([]byte(nil), data...)})
	return nil
}

func (m *memConn) ReadMessage() (int, []byte, error) {
	select {
	case v := <-m.toGo:
		return v.mt, v.data, nil
	case <-time.After(5 * time.Second):
		return 0, nil, m.readErr
	}
}

func (m *memConn) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

// push 页面 → Go 发一条消息。
func (m *memConn) push(mt int, data []byte) { m.toGo <- wireMsg{mt: mt, data: data} }

func (m *memConn) pushJSON(v any) {
	b, _ := json.Marshal(v)
	m.push(BridgeText, b)
}

// last 取出最后一条 Go → 页面 的消息。
func (m *memConn) last() (wireMsg, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.fromGo) == 0 {
		return wireMsg{}, false
	}
	return m.fromGo[len(m.fromGo)-1], true
}

// countOpen 已收到的 open 指令条数（页面模拟器据此逐条回应）。
func (m *memConn) countOpen() int {
	n := 0
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.fromGo {
		if w.mt != BridgeText {
			continue
		}
		var o bridgeOut
		if json.Unmarshal(w.data, &o) == nil && o.Type == "open" {
			n++
		}
	}
	return n
}

// waitFor 轮询等待 Go 侧发出某类消息（避免测试里写死 sleep）。
func (m *memConn) waitFor(want string, d time.Duration) (bridgeOut, bool) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		msgs := func() []wireMsg {
			m.mu.Lock()
			defer m.mu.Unlock()
			return append([]wireMsg(nil), m.fromGo...)
		}()
		for _, w := range msgs {
			if w.mt != BridgeText {
				continue
			}
			var o bridgeOut
			if json.Unmarshal(w.data, &o) == nil && o.Type == want {
				return o, true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return bridgeOut{}, false
}

// ---- 测试 ----

func TestParseFormatAndIsVideo(t *testing.T) {
	for name, want := range map[string]Format{
		"h264": FormatH264, "H265": FormatH265, "vp9": FormatVP9,
		"jpeg": FormatJPEG, "deflate": FormatDeflate,
	} {
		if got := ParseFormat(name); got != want {
			t.Fatalf("ParseFormat(%q)=%d 期望 %d", name, got, want)
		}
	}
	if ParseFormat("nope") != 0 {
		t.Fatal("未知格式应返回 0")
	}
	if !IsVideo(FormatH265) || IsVideo(FormatJPEG) || IsVideo(FormatDeflate) {
		t.Fatal("IsVideo 判定错误")
	}
}

func TestCapabilitiesMarksVideoUnavailable(t *testing.T) {
	caps := Capabilities(nil)
	for _, c := range caps {
		if c.Video && c.Available {
			t.Fatalf("未探测时 %s 不应标为可用", c.Name)
		}
		if !c.Video && !c.Available {
			t.Fatalf("%s 应始终可用", c.Name)
		}
	}
	got := Capabilities(map[Format]bool{FormatH265: true})
	for _, c := range got {
		if c.Format == FormatH265 && !c.Available {
			t.Fatal("已探测到 h265 可用时应标记可用")
		}
		if c.Format == FormatVP9 && c.Available {
			t.Fatal("未探测到 vp9 时不应标为可用")
		}
	}
}

func TestBridgeSupportedAndOpen(t *testing.T) {
	conn := newMemConn()
	b := NewBridge(conn)
	defer func() { _ = b.Close() }()

	conn.pushJSON(bridgeIn{Type: "hello", Codecs: []string{"h264", "vp9"}})
	sup := b.Supported(time.Second)
	if !sup[FormatH264] || !sup[FormatVP9] {
		t.Fatalf("hello 里的编码能力未生效: %+v", sup)
	}
	if sup[FormatH265] {
		t.Fatal("未上报的 h265 不应可用")
	}

	enc, err := b.Encoder(FormatH264)
	if err != nil {
		t.Fatalf("构造编码器失败: %v", err)
	}
	if _, err := b.Encoder(FormatJPEG); err == nil {
		t.Fatal("非视频格式不应能构造帧编码器")
	}

	// 页面模拟器：每收到一条 open 就回一条 opened（带 avcC）。
	// 必须逐条回应——编码器在尺寸变化时会重新 open，少回一条就会卡 5 秒超时。
	go func() {
		n := 0
		for {
			if c := conn.countOpen(); c > n {
				n = c
				conn.pushJSON(bridgeIn{Type: "opened",
					Desc:     base64.StdEncoding.EncodeToString([]byte{1, 2, 3}),
					Hardware: true})
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	desc, err := enc.Open(1280, 720, 20, 2000)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	if len(desc) != 3 {
		t.Fatalf("解码器描述未回传: %v", desc)
	}
	if !enc.Hardware() {
		t.Fatal("页面上报硬件编码，Hardware() 应为 true")
	}

	cfg, _ := conn.waitFor("open", time.Second)
	if cfg.Codec != "h264" || cfg.Width != 1280 || cfg.Height != 720 || cfg.FPS != 20 || cfg.Kbps != 2000 {
		t.Fatalf("下发的编码参数不对: %+v", cfg)
	}

	// 编码一帧：Go 侧应发出 24B 头 + RGBA，页面回 chunk 后原样返回
	pix := make([]byte, 720*1280*4)
	go func() {
		for {
			m, ok := conn.last()
			if ok && m.mt == BridgeBinary {
				hdr := make([]byte, bridgeChunkHdrLen)
				binary.BigEndian.PutUint32(hdr[0:], 1)
				hdr[4] = 1
				conn.push(BridgeBinary, append(hdr, 0xAA, 0xBB))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	out, err := enc.EncodeFrame(pix, 1280*4, true)
	if err != nil {
		t.Fatalf("EncodeFrame 失败: %v", err)
	}
	if len(out) != 2 || out[0] != 0xAA {
		t.Fatalf("chunk 回传不正确: %v", out)
	}
	m, _ := conn.last()
	if len(m.data) != bridgeHdrLen+len(pix) {
		t.Fatalf("上行帧长度应为 头+像素，实际 %d", len(m.data))
	}
	if binary.BigEndian.Uint32(m.data[4:]) != 1280 || binary.BigEndian.Uint32(m.data[8:]) != 720 {
		t.Fatal("上行帧头尺寸字段不对")
	}
	if binary.BigEndian.Uint32(m.data[12:]) != 1280*4 {
		t.Fatal("上行帧头 stride 不对")
	}
	if m.data[16] != 1 {
		t.Fatal("关键帧标记未置位")
	}

	// 尺寸变化必须自动重开编码器（否则会用旧分辨率继续压，直接花屏）
	small := make([]byte, 320*240*4)
	go func() {
		for {
			m, ok := conn.last()
			if ok && m.mt == BridgeBinary {
				hdr := make([]byte, bridgeChunkHdrLen)
				conn.push(BridgeBinary, append(hdr, 0x01))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if _, err := enc.EncodeFrame(small, 320*4, true); err != nil {
		t.Fatalf("尺寸变化后重开编码器失败: %v", err)
	}
	if enc.(*bridgeEncoder).w != 320 || enc.(*bridgeEncoder).h != 240 {
		t.Fatalf("重开后尺寸未更新: %dx%d", enc.(*bridgeEncoder).w, enc.(*bridgeEncoder).h)
	}
}

// TestBridgeOpenTimeout 页面不回应时必须超时报错，而不是把调用方永久挂住。
func TestBridgeOpenTimeout(t *testing.T) {
	conn := newMemConn()
	b := NewBridge(conn)
	defer func() { _ = b.Close() }()
	conn.pushJSON(bridgeIn{Type: "hello", Codecs: []string{"vp9"}})
	enc, _ := b.Encoder(FormatVP9)
	// 直接把等待窗口压到极短：Open 内部固定等 5 秒，测试里不能真等
	done := make(chan error, 1)
	go func() { _, err := enc.Open(640, 480, 15, 800); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("页面不回应时应超时")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Open 超时保护未生效（挂住了）")
	}
}

// TestBridgeErrorPropagates 页面报错要能传回调用方（否则会静默黑屏）。
func TestBridgeErrorPropagates(t *testing.T) {
	conn := newMemConn()
	b := NewBridge(conn)
	defer func() { _ = b.Close() }()
	conn.pushJSON(bridgeIn{Type: "hello", Codecs: []string{"h265"}})
	enc, _ := b.Encoder(FormatH265)
	go func() {
		if _, ok := conn.waitFor("open", 3*time.Second); !ok {
			return
		}
		conn.pushJSON(bridgeIn{Type: "error", Msg: "浏览器不支持 HEVC 硬编"})
	}()
	if _, err := enc.Open(1920, 1080, 30, 4000); err == nil {
		t.Fatal("页面报错时应返回错误")
	}
}
