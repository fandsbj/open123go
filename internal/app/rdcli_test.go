// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"open123go/internal/config"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/inject"
	"open123go/internal/rdcli/proto"
	rdsignal "open123go/internal/rdcli/signal"
)

func newRemoteApp() *App {
	return &App{
		cfg:   &config.Config{},
		rdcli: NewRdcliManager(),
		files: NewFileShareManager(),
	}
}

// TestRemoteCapabilities 能力接口必须如实上报键鼠注入支持与编码器清单。
func TestRemoteCapabilities(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleRemoteCapabilities(rec, httptest.NewRequest(http.MethodGet, "/api/remote/capabilities", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		InjectSupported bool `json:"inject_supported"`
		Encoders        []struct {
			Name     string `json:"name"`
			Format   uint32 `json:"format"`
			Lossless bool   `json:"lossless"`
		} `json:"encoders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.InjectSupported != inject.Supported() {
		t.Fatalf("键鼠注入能力上报不一致: %v vs %v", resp.InjectSupported, inject.Supported())
	}
	if len(resp.Encoders) < 2 {
		t.Fatalf("应至少有 2 个编码器，实际 %+v", resp.Encoders)
	}
	names := map[string]bool{}
	for _, e := range resp.Encoders {
		names[e.Name] = true
		if e.Format == 0 {
			t.Fatalf("编码器 %s 格式号不应为 0", e.Name)
		}
	}
	if !names["jpeg"] || !names["deflate"] {
		t.Fatalf("编码器清单缺少 jpeg/deflate: %v", names)
	}
}

// TestShareStartRejectedWithoutSignal 未配置信令地址时受助机发起被拒，
// 且不触发任何真实采集/连接（安全可测的关键）。
func TestShareStartRejectedWithoutSignal(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/remote/share", nil)
	a.handleShareStart(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("期望 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "signal_url") {
		t.Fatalf("错误信息应指向 signal_url 配置项: %s", rec.Body.String())
	}
}

func TestViewerWSRejectedWithoutCode(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleViewerWS(rec, httptest.NewRequest(http.MethodGet, "/api/remote/viewer", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 code 应 400，实际 %d", rec.Code)
	}
}

func TestViewerWSRejectedWithoutSignal(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleViewerWS(rec, httptest.NewRequest(http.MethodGet, "/api/remote/viewer?code=RD-1", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未配置信令应 400，实际 %d", rec.Code)
	}
}

func TestHostEventsWSRejectedWithoutCode(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleHostEventsWS(rec, httptest.NewRequest(http.MethodGet, "/api/remote/events", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 code 应 400，实际 %d", rec.Code)
	}
}

func TestShareStopRequiresCode(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleShareStop(rec, httptest.NewRequest(http.MethodPost, "/api/remote/share/stop", strings.NewReader("{}")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 code 应 400，实际 %d", rec.Code)
	}
}

// TestFileHostValidatesRoot 共享目录必须真实存在，避免用户以为在共享其实没有。
func TestFileHostValidatesRoot(t *testing.T) {
	a := newRemoteApp()
	body := `{"machine_code":"MC-TEST","session_id":"RD-TEST","root":"/definitely/not/here/123go"}`
	rec := httptest.NewRecorder()
	a.handleRemoteFileHost(rec, httptest.NewRequest(http.MethodPost, "/api/remote/file/host", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("不存在的目录应 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFileHostRejectedWithoutRelay(t *testing.T) {
	a := newRemoteApp()
	dir := t.TempDir()
	body := `{"machine_code":"MC-TEST","session_id":"RD-TEST","root":` + strconv.Quote(dir) + `}`
	rec := httptest.NewRecorder()
	a.handleRemoteFileHost(rec, httptest.NewRequest(http.MethodPost, "/api/remote/file/host", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未配置中继应 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "relay_url") {
		t.Fatalf("错误信息应指向 relay_url: %s", rec.Body.String())
	}
}

func TestFileShareManagerLifecycle(t *testing.T) {
	m := NewFileShareManager()
	stopped := 0
	m.start("c1", func() { stopped++ })
	if !m.active("c1") {
		t.Fatal("start 后应处于活跃状态")
	}
	// 同 code 重复发起：旧的先被取消，避免两个 host 抢同一中继配对槽位
	m.start("c1", func() { stopped++ })
	if stopped != 1 {
		t.Fatalf("重复发起应停掉旧共享，实际停止 %d 次", stopped)
	}
	m.stop("c1")
	if m.active("c1") {
		t.Fatal("stop 后不应再活跃")
	}
	if stopped != 2 {
		t.Fatalf("stop 应取消一次，实际累计 %d", stopped)
	}
	m.stop("不存在的码") // 幂等，不应 panic
}

func TestRelayCheckWithoutSignalURL(t *testing.T) {
	a := newRemoteApp()
	rec := httptest.NewRecorder()
	a.handleRelayCheck(rec, httptest.NewRequest(http.MethodGet, "/api/remote/relaycheck", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("relaycheck 应返回 200 + ok:false，实际 %d", rec.Code)
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.OK || resp.Error == "" {
		t.Fatalf("未配置信令时应 ok=false 且给出原因，实际 %+v", resp)
	}
}

// TestEncodeFrameHeader 锁死 app → 浏览器的帧头二进制布局（前端按同一偏移解析）。
func TestEncodeFrameHeader(t *testing.T) {
	f := &proto.Frame{
		Width: 1920, Height: 1080, Format: uint32(codec.FormatDeflate),
		Data: make([]byte, 7), X: 64, Y: 32, W: 256, H: 128, Kind: 1, Seq: 9,
	}
	h := encodeFrameHeader(f)
	if len(h) != frameHeaderLen {
		t.Fatalf("帧头长度应为 %d，实际 %d", frameHeaderLen, len(h))
	}
	if h[0] != frameMagic {
		t.Fatalf("magic 应为 0x%02x，实际 0x%02x", frameMagic, h[0])
	}
	if h[1] != byte(codec.FormatDeflate) {
		t.Fatalf("format 字段错误: %d", h[1])
	}
	if got := binary.BigEndian.Uint32(h[4:]); got != 9 {
		t.Fatalf("seq 应为 9，实际 %d", got)
	}
	if x, y := binary.BigEndian.Uint16(h[8:]), binary.BigEndian.Uint16(h[10:]); x != 64 || y != 32 {
		t.Fatalf("矩形坐标错误: %d,%d", x, y)
	}
	if w, hh := binary.BigEndian.Uint16(h[12:]), binary.BigEndian.Uint16(h[14:]); w != 256 || hh != 128 {
		t.Fatalf("矩形尺寸错误: %d,%d", w, hh)
	}
	if fw, fh := binary.BigEndian.Uint16(h[16:]), binary.BigEndian.Uint16(h[18:]); fw != 1920 || fh != 1080 {
		t.Fatalf("整屏尺寸错误: %d,%d", fw, fh)
	}
	if n := binary.BigEndian.Uint32(h[20:]); n != 7 {
		t.Fatalf("payload 长度应为 7，实际 %d", n)
	}
}

// TestEncodeFrameHeaderLegacyRect 旧端只填 Width/Height 时，帧头矩形应回退整屏。
func TestEncodeFrameHeaderLegacyRect(t *testing.T) {
	f := &proto.Frame{Width: 800, Height: 600, Format: uint32(codec.FormatJPEG), Data: []byte{1, 2}}
	h := encodeFrameHeader(f)
	if x, y := binary.BigEndian.Uint16(h[8:]), binary.BigEndian.Uint16(h[10:]); x != 0 || y != 0 {
		t.Fatalf("矩形原点应为 0,0，实际 %d,%d", x, y)
	}
	if w, hh := binary.BigEndian.Uint16(h[12:]), binary.BigEndian.Uint16(h[14:]); w != 800 || hh != 600 {
		t.Fatalf("矩形应回退整屏，实际 %d,%d", w, hh)
	}
}

func TestEncoderFormatMapping(t *testing.T) {
	if encoderFormat("jpeg") != codec.FormatJPEG || encoderFormat("JPEG") != codec.FormatJPEG {
		t.Fatal("jpeg 映射错误（应大小写不敏感）")
	}
	if encoderFormat("") != codec.FormatDeflate || encoderFormat("deflate") != codec.FormatDeflate {
		t.Fatal("默认应映射为无损 deflate")
	}
	if codec.NewEncoder(encoderFormat("???")).Lossless() != true {
		t.Fatal("未知编码器名应回退无损 deflate")
	}
}

func TestEnsureEnrolledNeedAuthWhenNoCredential(t *testing.T) {
	svc := rdsignal.NewService("relay.example.com:18443", nil, "shared-on-server", "relay.example.com:18443")
	svc.SetAuthPolicy(rdsignal.AuthPolicy{
		RequireAuth:    true,
		SharedSecret:   "shared-on-server",
	})
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()

	a := newRemoteApp()
	a.cfg.Rdcli.SignalURL = ts.URL
	// 三无：无账户令牌、无设备凭据、无共享口令。
	if err := a.ensureEnrolled(context.Background()); err == nil {
		t.Fatal("无凭据时应报 ErrNeedSharedPassword，却通过了")
	} else if !errors.Is(err, ErrNeedSharedPassword) {
		t.Fatalf("应报 ErrNeedSharedPassword，实际 %v", err)
	}
}
