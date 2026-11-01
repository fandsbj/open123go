// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package proto

import "testing"

// TestControlExtendedRoundTrip 扩展后的 Control 要能带上解码器描述与说明，
// 并且旧端（只有 Kind/W/H）解析新消息时不应出错——向后兼容是硬要求。
func TestControlExtendedRoundTrip(t *testing.T) {
	c := &Control{
		Kind:    CtrlCodecDesc,
		W:       1920,
		H:       1080,
		Format:  3,
		Payload: []byte{0x01, 0x64, 0x00, 0x1f},
		Note:    "h264",
	}
	got := &Control{}
	if err := got.Unmarshal(c.Marshal()); err != nil {
		t.Fatalf("往返失败: %v", err)
	}
	if got.Kind != CtrlCodecDesc || got.W != 1920 || got.H != 1080 {
		t.Fatalf("基础字段丢失: %+v", got)
	}
	if got.Format != 3 || got.Note != "h264" {
		t.Fatalf("扩展字段丢失: %+v", got)
	}
	if len(got.Payload) != 4 || got.Payload[1] != 0x64 {
		t.Fatalf("解码器描述丢失: %v", got.Payload)
	}

	// 只有旧字段时，新增字段应保持零值
	old := &Control{}
	if err := old.Unmarshal((&Control{Kind: CtrlRequestKeyframe}).Marshal()); err != nil {
		t.Fatalf("旧消息解析失败: %v", err)
	}
	if old.Format != 0 || len(old.Payload) != 0 || old.Note != "" {
		t.Fatalf("旧消息不应凭空多出字段: %+v", old)
	}
}

// TestStatsFpsRoundTrip 操作员实测帧率要能随统计一起回传（流畅度评分靠它）。
func TestStatsFpsRoundTrip(t *testing.T) {
	s := &Stats{AckSeq: 42, Kbps: 3000, Drop: 2, Fps: 17}
	got := &Stats{}
	if err := got.Unmarshal(s.Marshal()); err != nil {
		t.Fatalf("往返失败: %v", err)
	}
	if got.AckSeq != 42 || got.Kbps != 3000 || got.Drop != 2 || got.Fps != 17 {
		t.Fatalf("字段丢失: %+v", got)
	}
	// 不填 Fps 时旧端仍能解析（字段 4 缺省为 0）
	legacy := &Stats{}
	if err := legacy.Unmarshal((&Stats{AckSeq: 7, Kbps: 100}).Marshal()); err != nil {
		t.Fatalf("旧统计解析失败: %v", err)
	}
	if legacy.Fps != 0 {
		t.Fatalf("未上报帧率时应为 0，实际 %d", legacy.Fps)
	}
}

// TestControlKindConstants 控制指令取值一旦变动会直接破坏两端互操作，
// 用常量断言钉死（改动必须是显式的、有意识的）。
func TestControlKindConstants(t *testing.T) {
	if CtrlRequestKeyframe != 1 || CtrlP2POffer != 2 || CtrlP2PAck != 3 ||
		CtrlCodecDesc != 4 || CtrlCodecQuery != 5 || CtrlCodecReply != 6 ||
		CtrlP2PConfirm != 7 {
		t.Fatal("控制指令取值被改动，两端会不兼容")
	}
}
