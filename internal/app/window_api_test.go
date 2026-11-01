// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRemoteCapabilitiesVideoCodecs 能力接口必须如实反映视频编码的可用情况。
//
// 这条断言盯的是一个很容易犯的错：把 H.264/H.265/VP9 无条件列成"可用"。
// 它们能不能用只有运行时才知道（需要浏览器页面登记编码桥），
// 未探测时一律标为不可用，UI 据此置灰，用户就不会选了才发现没生效。
func TestRemoteCapabilitiesVideoCodecs(t *testing.T) {
	a := newTestApp(t)
	rec := getJSON(a.Handler(), "/api/remote/capabilities")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Encoders []struct {
			Name      string `json:"name"`
			Video     bool   `json:"video"`
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"encoders"`
		P2P bool `json:"p2p_enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v (%s)", err, rec.Body.String())
	}
	seen := map[string]bool{}
	for _, e := range resp.Encoders {
		seen[e.Name] = true
		if e.Video && e.Available {
			t.Fatalf("未探测时 %s 不应标为可用", e.Name)
		}
		if !e.Available && e.Reason == "" {
			t.Fatalf("%s 不可用时必须给出原因", e.Name)
		}
	}
	for _, n := range []string{"deflate", "jpeg", "h264", "h265", "vp9"} {
		if !seen[n] {
			t.Fatalf("编码器清单缺少 %s: %v", n, seen)
		}
	}
	// P2P 闸门（开源版）：无账户/付费区分，默认对所有用户开放打洞（10s 超时回落中继）；
	// 用户可在 config.json 把 rdcli.p2p 设为 false 强制仅中继。此处未手动关闭，应为 true。
	if !resp.P2P {
		t.Fatal("开源版默认应尝试 P2P 打洞（连接免费，超时自动回落中继）")
	}
}

// TestStunServersFallback 未配置 rdcli.stun 时应回落到内置默认列表。
//
// 守的是"自动选路"这条主线：不回落的话，绝大多数用户（不会去配 STUN）
// 每次打洞都拿自己的私网地址去发布，跨公网必失败，UI 上却显示"P2P 已开启"。
// 配了的用户则必须原样用他配的，不能被默认覆盖。
func TestStunServersFallback(t *testing.T) {
	a := newTestApp(t)
	if len(a.stunServers()) == 0 {
		t.Fatal("未配置时应回落到内置 STUN 列表")
	}
	a.profilesMu.Lock()
	a.cfg.Rdcli.Stun = []string{"stun:my.example.com:3478"}
	a.profilesMu.Unlock()
	got := a.stunServers()
	if len(got) != 1 || got[0] != "stun:my.example.com:3478" {
		t.Fatalf("已配置时应原样使用: %v", got)
	}
}

// TestWindowOpenRequiresOpener 没有注入窗口能力时必须明确报 501，
// 而不是假装成功——否则用户点了"独立窗口"什么都没发生，无从排查。
func TestWindowOpenRequiresOpener(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/window/open",
		strings.NewReader(`{"page":"/remote.html"}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未注入 opener 时应返回 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestWindowOpenCallsOpener 注入后必须按请求打开，并补上缺省尺寸。
func TestWindowOpenCallsOpener(t *testing.T) {
	a := newTestApp(t)
	var got WindowSpec
	a.SetWindowOpener(func(s WindowSpec) error { got = s; return nil })
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/window/open",
		strings.NewReader(`{"page":"/remote.html?role=viewer"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if got.Page != "/remote.html?role=viewer" {
		t.Fatalf("页面未透传: %+v", got)
	}
	if got.Width <= 0 || got.Height <= 0 {
		t.Fatalf("缺省尺寸未补齐: %+v", got)
	}
}

// TestWindowSizeRoundTrip 尺寸记忆读写（独立窗口与主界面不同源，
// 只能落在后端文件里，这里验证这一条通路真的能存能取）。
func TestWindowSizeRoundTrip(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/window/size",
		strings.NewReader(`{"width":1440,"height":900}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %s", rec.Body.String())
	}
	rec2 := getJSON(a.Handler(), "/api/window/size")
	var got uiWindowState
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Width != 1440 || got.Height != 900 {
		t.Fatalf("尺寸记忆不一致: %+v", got)
	}
}
