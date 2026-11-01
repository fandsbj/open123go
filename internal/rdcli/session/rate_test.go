// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"testing"
	"time"
)

// newTestController 返回一个时钟可控的控制器（now 指向可变时间点）。
func newTestController() (*Controller, *time.Time) {
	cur := time.Unix(1700000000, 0)
	c := NewController()
	c.now = func() time.Time { return cur }
	return c, &cur
}

func TestControllerInitialState(t *testing.T) {
	c := NewController()
	st := c.State()
	if st.FPS != initFPS || st.Quality != initQuality || st.Scale != minScale {
		t.Fatalf("初始档位不符: %+v", st)
	}
	if got, want := c.Interval(), time.Second/time.Duration(initFPS); got != want {
		t.Fatalf("初始间隔 %v，期望 %v", got, want)
	}
	if c.Observed().Level != "none" {
		t.Fatalf("初始调档动作应为 none，实际 %q", c.Observed().Level)
	}
}

// TestDegradeOrder 锁死“流畅优先”的降档次序：先损画质，再降分辨率，最后才掉帧率。
func TestDegradeOrder(t *testing.T) {
	c := NewController()
	var seq []string
	for i := 0; i < 64; i++ {
		lvl, ok := c.degrade(false)
		if !ok {
			break
		}
		seq = append(seq, lvl)
	}
	want := []string{
		"quality", "quality", "quality", // 70→45（质量地板保护，不再一路打到 20）
		"scale", "scale", "scale", // 1→4
		"fps", "fps", "fps", "fps", "fps", "fps", "fps", // 20→6
	}
	if len(seq) != len(want) {
		t.Fatalf("降档步数 %d，期望 %d：%v", len(seq), len(want), seq)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("第 %d 步降档为 %q，期望 %q（完整序列 %v）", i, seq[i], want[i], seq)
		}
	}
	st := c.State()
	if st.Quality != 45 || st.Scale != 4 || st.FPS != 6 {
		t.Fatalf("降到底后档位不符: %+v", st)
	}
}

// TestRecoverOrder 验证恢复次序与降档严格相反：先找回帧率，再升分辨率，最后补画质。
func TestRecoverOrder(t *testing.T) {
	c := NewController()
	for i := 0; i < 64; i++ {
		if _, ok := c.degrade(false); !ok {
			break
		}
	}
	var seq []string
	for i := 0; i < 64; i++ {
		lvl, ok := c.recover()
		if !ok {
			break
		}
		seq = append(seq, lvl)
	}
	want := []string{
		"fps", "fps", "fps", "fps", "fps", "fps", "fps", "fps", "fps", "fps", "fps", "fps", // 6→30
		"scale", "scale", "scale", // 4→1
		"quality", "quality", "quality", "quality", "quality", // 45→90
	}
	if len(seq) != len(want) {
		t.Fatalf("恢复步数 %d，期望 %d：%v", len(seq), len(want), seq)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("第 %d 步恢复为 %q，期望 %q（完整序列 %v）", i, seq[i], want[i], seq)
		}
	}
	st := c.State()
	if st.FPS != 30 || st.Scale != 1 || st.Quality != 90 {
		t.Fatalf("恢复到顶后档位不符: %+v", st)
	}
}

// TestLosslessDegradeOrder 无损编码器（deflate）默认清晰优先：
// 分辨率与画质一律锁定，降档只压帧率（到 minFPSLegible=3 为止）；
// 恢复序只升帧率，永远不碰分辨率。文字锐利优先——绝不把分辨率拉低到看不清。
func TestLosslessDegradeOrder(t *testing.T) {
	c := NewController()
	c.SetLossless(true)

	// 第一档即帧率（分辨率/画质不动）
	if lvl, ok := c.degrade(false); !ok || lvl != "fps" {
		t.Fatalf("无损清晰优先第一档应为 fps，实际 %q ok=%v", lvl, ok)
	}
	if st := c.State(); st.Scale != 1 || st.Quality != initQuality {
		t.Fatalf("分辨率/画质应锁定不动: %+v", st)
	}

	// 持续降帧率直到地板
	for c.State().FPS > minFPSLegible {
		if _, ok := c.degrade(false); !ok {
			t.Fatal("降帧率阶段提前耗尽")
		}
	}
	if st := c.State(); st.FPS != minFPSLegible {
		t.Fatalf("帧率应停在地板 %d，实际 %d", minFPSLegible, st.FPS)
	}
	// 已到地板：再降应无档可降
	if lvl, ok := c.degrade(false); ok {
		t.Fatalf("帧率到底后应无档可降，实际返回 %q", lvl)
	}
	if st := c.State(); st.Scale != 1 || st.Quality != initQuality {
		t.Fatalf("到底后仍须保持原始分辨率与画质: %+v", st)
	}

	// 恢复：只升帧率，分辨率恒为 1
	for c.State().FPS < maxFPS {
		if _, ok := c.recover(); !ok {
			t.Fatal("恢复帧率阶段提前耗尽")
		}
	}
	if st := c.State(); st.Scale != 1 || st.FPS != maxFPS {
		t.Fatalf("应回到原始分辨率(1)与满帧率(30): %+v", st)
	}
	if _, ok := c.recover(); ok {
		t.Fatal("已到顶不应还能恢复")
	}
}

// TestObserveHysteresisThrottles 同一次调整窗口内的密集观测不得重复调档（防抖动）。
func TestObserveHysteresisThrottles(t *testing.T) {
	c, _ := newTestController()
	over := Sample{LatencyMS: 400}
	c.Observe(over)
	first := c.State()
	for i := 0; i < 20; i++ {
		c.Observe(over)
	}
	if c.State() != first {
		t.Fatalf("滞回窗口内不应重复调档: %+v → %+v", first, c.State())
	}
}

// TestObservePanicDegrade 严重拥塞时一次降多档，尽快把延迟压下来。
func TestObservePanicDegrade(t *testing.T) {
	c, _ := newTestController()
	c.Observe(Sample{LatencyMS: panicLatencyMS + 100})
	if st := c.State(); st.Quality != 45 {
		t.Fatalf("极端延迟应一次降 3 档（70→45，受质量地板限制），实际 %+v", st)
	}
	c2, _ := newTestController()
	c2.Observe(Sample{BacklogB: panicBacklogB + 1})
	if st := c2.State(); st.Quality != 45 {
		t.Fatalf("极端积压应一次降 3 档（70→45，受质量地板限制），实际 %+v", st)
	}
}

// TestObserveRecoverNeedsStreak 有余量也要连续若干轮才升档，避免来回横跳。
func TestObserveRecoverNeedsStreak(t *testing.T) {
	c, now := newTestController()
	// 过载毛刺不降档（overloadStreak），连续两个评估窗口才降
	c.Observe(Sample{LatencyMS: 400})
	if st := c.State(); st.Quality != initQuality {
		t.Fatalf("单窗口过载不应降档，实际 %+v", st)
	}
	*now = now.Add(time.Second)
	c.Observe(Sample{LatencyMS: 400})
	if st := c.State(); st.Quality != 60 {
		t.Fatalf("连续过载应降一档（70→60），实际 %+v", st)
	}
	light := Sample{EncodeMS: 0.1, BacklogB: 0, LatencyMS: 20}

	// 不足 recoverStreak 次：不升档
	for i := 0; i < recoverStreak-1; i++ {
		*now = now.Add(time.Second)
		c.Observe(light)
	}
	if st := c.State(); st != (RateState{FPS: 20, Quality: 60, Scale: 1}) {
		t.Fatalf("未达恢复连击数不应升档，实际 %+v", st)
	}

	// 达标：先找回帧率（恢复次序的第一档）
	*now = now.Add(time.Second)
	c.Observe(light)
	if st := c.State(); st.FPS != 22 {
		t.Fatalf("达连击数后应先恢复帧率，实际 %+v", st)
	}
	if got := c.Observed().Level; got != "fps" {
		t.Fatalf("最近调档动作应为 fps，实际 %q", got)
	}
}

// TestObserveKeyframeGrace 关键帧那一轮的字节/延迟尖峰不得触发降档。
// 无损模式下整屏关键帧动辄几 MB 在途、确认也慢，曾把档位一路打到
// 1/2 分辨率再也回不来——表现为“第一帧清晰、后续全糊”。
func TestObserveKeyframeGrace(t *testing.T) {
	c, _ := newTestController()
	c.SetLossless(true)
	c.Observe(Sample{KF: true, Bytes: 3 << 20, BacklogB: 3 << 20, LatencyMS: panicLatencyMS + 200})
	if st := c.State(); st.Scale != 1 || st.FPS != initFPS {
		t.Fatalf("关键帧瞬时开销不应降档: %+v", st)
	}
}

// TestObserveKeyframeCoolingPreventsAftermathBlur 回归：整屏关键帧那一轮虽被 Grace
// 跳过，但其“在途积压/滞后延迟”的余波曾落到后续评估窗口，把画质一路打到最低档
// （典型表现：首帧清晰、后续全糊）。关键帧冷却窗口内不据网络指标降画质，余波
// 不应压低清晰度；冷却结束后若链路恢复，画质应保持（或升回）初始水平。
func TestObserveKeyframeCoolingPreventsAftermathBlur(t *testing.T) {
	c, now := newTestController() // legibility=false（默认）：画质可降，最能暴露误降
	c.Observe(Sample{KF: true, BacklogB: 5 << 20, EncodeMS: 30})
	if c.State().Quality != initQuality {
		t.Fatalf("关键帧那一轮不应降档，quality=%d", c.State().Quality)
	}
	// 关键帧后 3 个评估窗口：积压/延迟仍高（余波），但仍在冷却窗口（2s）内，
	// 不应把画质打下去（即便网络指标全红）。
	for i := 0; i < 3; i++ {
		*now = now.Add(adjustWindow) // 推进到下一评估窗口
		c.Observe(Sample{BacklogB: 4 << 20, LatencyMS: 450, EncodeMS: 30, Frames: 1})
	}
	if c.State().Quality < initQuality {
		t.Fatalf("关键帧冷却期内不应压低画质（余波误判），quality=%d", c.State().Quality)
	}
	// 冷却结束后积压消化完、链路通畅：画质应保持初始值或更高，绝不应被余波连累。
	*now = now.Add(adjustWindow)
	c.Observe(Sample{BacklogB: 20 << 10, LatencyMS: 70, EncodeMS: 20, Frames: 1})
	if c.State().Quality < initQuality {
		t.Fatalf("链路恢复后画质不应低于初始值，quality=%d", c.State().Quality)
	}
}

// TestObserveSustainedOverloadStillDegrades 毛刺豁免不能吞掉真拥塞：
// 连续过载的窗口必须照常降档。清晰优先下分辨率不动、只压帧率。
func TestObserveSustainedOverloadStillDegrades(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(true)
	c.Observe(Sample{LatencyMS: 400})
	*now = now.Add(time.Second)
	c.Observe(Sample{LatencyMS: 400})
	if st := c.State(); st.Scale != 1 {
		t.Fatalf("清晰优先连续过载分辨率必须保持 1，实际 %+v", st)
	}
	if st := c.State(); st.FPS >= initFPS {
		t.Fatalf("清晰优先连续过载应降帧率，实际 %+v", st)
	}
}

// TestObserveRecoversOnHealthyRelay 健康中继链路（实测延迟 120ms，
// 高于旧恢复阈值 90ms）必须能恢复回满帧率与原始分辨率（清晰优先下分辨率恒为 1）。
func TestObserveRecoversOnHealthyRelay(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(true)
	for {
		if _, ok := c.degrade(false); !ok {
			break
		}
	}
	if st := c.State(); st.FPS == maxFPS {
		t.Fatalf("预置条件失败：应先处于降帧率状态，实际 %+v", st)
	}
	if st := c.State(); st.Scale != 1 {
		t.Fatalf("预置条件失败：清晰优先分辨率应恒为 1，实际 %+v", st)
	}
	for i := 0; i < 300; i++ {
		*now = now.Add(time.Second)
		c.Observe(Sample{EncodeMS: 1, BacklogB: 0, LatencyMS: 120})
	}
	if st := c.State(); st.Scale != 1 || st.FPS != maxFPS {
		t.Fatalf("健康链路应完全恢复档位，实际 %+v", st)
	}
}

func TestObserveRecordsTelemetry(t *testing.T) {
	c, _ := newTestController()
	c.Observe(Sample{EncodeMS: 3.5, Bytes: 4096, BacklogB: 512, LatencyMS: 42, Kbps: 8000})
	tel := c.Observed()
	if tel.LatencyMS != 42 || tel.Kbps != 8000 || tel.BacklogB != 512 || tel.EncodeMS != 3.5 {
		t.Fatalf("遥测记录不符: %+v", tel)
	}
	// 无反馈的观测不应清掉上一次的链路指标
	c.Observe(Sample{EncodeMS: 1, BacklogB: 0})
	if tel := c.Observed(); tel.LatencyMS != 42 || tel.Kbps != 8000 {
		t.Fatalf("零值反馈不应覆盖既有链路指标: %+v", tel)
	}
}

func TestNoteLink(t *testing.T) {
	c := NewController()
	c.NoteLink(128.5, 12345, 0)
	if tel := c.Observed(); tel.LatencyMS != 128.5 || tel.Kbps != 12345 {
		t.Fatalf("NoteLink 未生效: %+v", tel)
	}
	// 延迟为 0 表示“长期无确认”，应清空延迟以免误判为畅通
	c.NoteLink(0, 0, 0)
	if tel := c.Observed(); tel.LatencyMS != 0 {
		t.Fatalf("零延迟应清空延迟状态: %+v", tel)
	}
}

// TestSmoothness 流畅度评分：四项指标各自的扣分都要能反映到分数与原因上。
func TestSmoothness(t *testing.T) {
	base := func() *Controller {
		c := NewController()
		c.mu.Lock()
		c.latencyMS = 50
		c.viewerFps = uint32(c.fps)
		c.mu.Unlock()
		return c
	}
	if s := base().Smoothness(); s.Score < 90 || s.Level != SmoothGood {
		t.Fatalf("指标正常时应为流畅，实际 %+v", s)
	}

	c := base()
	c.NoteLink(900, 1000, 4) // 高延迟 + 操作员只渲染出 4fps
	if s := c.Smoothness(); s.Score > 40 || s.Level != SmoothBad {
		t.Fatalf("高延迟低帧率应判为卡顿，实际 %+v", s)
	}
	if s := c.Smoothness(); s.Reason == "" {
		t.Fatal("卡顿必须给出原因")
	}

	c2 := base()
	c2.NoteLink(200, 1000, uint32(c2.fps))
	if s := c2.Smoothness(); s.Level != SmoothGood && s.Level != SmoothFair {
		t.Fatalf("中等延迟但帧率达标不应判为卡顿，实际 %+v", s)
	}
}

func TestInflightAckAndBacklog(t *testing.T) {
	w := newInflight()
	t0 := time.Unix(1700000000, 0)
	w.add(1, 100, t0)
	w.add(2, 200, t0)
	w.add(3, 300, t0)
	if got := w.pending(); got != 600 {
		t.Fatalf("发送后积压应为 600，实际 %d", got)
	}

	lat, backlog, ok := w.ack(2, t0.Add(50*time.Millisecond))
	if !ok || lat != 50 {
		t.Fatalf("确认延迟应为 50ms，实际 lat=%v ok=%v", lat, ok)
	}
	if backlog != 300 {
		t.Fatalf("确认到第 2 帧后积压应为 300（第 3 帧未确认），实际 %d", backlog)
	}
	if got := w.pending(); got != 300 {
		t.Fatalf("pending 应为 300，实际 %d", got)
	}

	// 未知序号（早于所有记录）不应确认成功
	if _, _, ok := w.ack(0, t0); ok {
		t.Fatal("序号 0 不应确认成功")
	}
}

func TestInflightEviction(t *testing.T) {
	w := newInflight()
	t0 := time.Unix(1700000000, 0)
	total := inflightRing + 10
	for i := 1; i <= total; i++ {
		w.add(uint64(i), 10, t0)
	}
	if len(w.ring) != inflightRing {
		t.Fatalf("环形长度应被限制在 %d，实际 %d", inflightRing, len(w.ring))
	}
	if _, _, ok := w.ack(5, t0); ok {
		t.Fatal("已被挤出的旧序号不应确认成功")
	}
	if _, _, ok := w.ack(uint64(total), t0); !ok {
		t.Fatal("环形内序号应确认成功")
	}
	if got := w.pending(); got != 0 {
		t.Fatalf("确认到最后一帧后积压应为 0，实际 %d", got)
	}
}

func TestInflightReset(t *testing.T) {
	w := newInflight()
	w.add(1, 500, time.Now())
	w.reset()
	if got := w.pending(); got != 0 {
		t.Fatalf("reset 后积压应为 0，实际 %d", got)
	}
	if len(w.ring) != 0 {
		t.Fatalf("reset 后环形应为空，实际 %d", len(w.ring))
	}
}

// TestControllerClampBoundaries 反复过载/恢复都不会越界。
func TestControllerClampBoundaries(t *testing.T) {
	c, now := newTestController()
	heavy := Sample{LatencyMS: 900, BacklogB: panicBacklogB}
	light := Sample{EncodeMS: 0.01, BacklogB: 0, LatencyMS: 10}
	for i := 0; i < 200; i++ {
		*now = now.Add(time.Second)
		c.Observe(heavy)
		st := c.State()
		if st.Quality < 45 || st.Quality > 90 || st.Scale < 1 || st.Scale > 4 || st.FPS < 6 || st.FPS > 30 {
			t.Fatalf("过载后越界: %+v", st)
		}
	}
	for i := 0; i < 400; i++ {
		*now = now.Add(time.Second)
		c.Observe(light)
		st := c.State()
		if st.Quality < 45 || st.Quality > 90 || st.Scale < 1 || st.Scale > 4 || st.FPS < 6 || st.FPS > 30 {
			t.Fatalf("恢复后越界: %+v", st)
		}
	}
}

// TestObserveEncodeDeadZoneRecovers 回归：编码耗时落在恢复死区时档位必须能回升。
//
// 场景：清晰优先下网络过载只把帧率压低（分辨率恒为 1），随后网络恢复但本机
// 编码偏慢（60ms，介于 budget=50ms 与降档线 75ms 之间）。只要没过载就允许升档，
// 帧率能从低位回升——不再出现"受控机是慢虚拟机时画面长期发糊"。
func TestObserveEncodeDeadZoneRecovers(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(true)

	// 网络过载两个窗口 → 清晰优先把帧率压低、分辨率保持 1
	*now = now.Add(time.Second)
	c.Observe(Sample{LatencyMS: 400, BacklogB: 0, EncodeMS: 5})
	*now = now.Add(time.Second)
	c.Observe(Sample{LatencyMS: 400, BacklogB: 0, EncodeMS: 5})
	if st := c.State(); st.Scale != 1 {
		t.Fatalf("前置条件：清晰优先分辨率应恒为 1，实际 %+v", st)
	}
	if st := c.State(); st.FPS >= initFPS {
		t.Fatalf("前置条件：网络过载应把帧率压低，实际 %+v", st)
	}

	// 网络恢复，编码 60ms（死区内：≤75ms 不会降档，旧代码也不满足 <25ms 的恢复线）
	depressed := c.State().FPS
	for i := 0; i < recoverStreak; i++ {
		*now = now.Add(time.Second)
		c.Observe(Sample{LatencyMS: 150, BacklogB: 0, EncodeMS: 60})
	}
	if st := c.State(); st.FPS <= depressed {
		t.Fatalf("死区内应允许恢复（升帧率，从 %d 回升），实际档位 %+v", depressed, st)
	}
}

// TestObserveCPUOnlyOverloadLowersFPSNotScale 回归：只有本机编码慢（网络正常）时，
// 必须降帧率而不是降分辨率——分辨率一降文字就糊，与无损/看得清的诉求冲突。
func TestObserveCPUOnlyOverloadLowersFPSNotScale(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(true)

	// 编码 100ms（>1.5×budget=75ms），延迟/积压完全正常：连续两窗后降帧率
	for i := 0; i < 3; i++ {
		*now = now.Add(time.Second)
		c.Observe(Sample{LatencyMS: 100, BacklogB: 0, EncodeMS: 100})
	}
	st := c.State()
	if st.Scale != 1 {
		t.Fatalf("CPU 过载不应动分辨率，实际 %+v", st)
	}
	if st.FPS >= initFPS {
		t.Fatalf("CPU 过载应降帧率，实际档位 %+v", st)
	}
}

// TestLegibilityFloorNeverScales 锁死清晰优先的底线要求：即便在极端拥塞的链路
// （高延迟 + 巨大积压，对应中继这种高延迟场景），分辨率也绝不允许降采样，
// 只把帧率压到地板（minFPSLegible）。文字必须始终清晰可读——慢可以忍，看不清不行。
func TestLegibilityFloorNeverScales(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(true) // 无损默认清晰优先

	heavy := Sample{LatencyMS: panicLatencyMS + 300, BacklogB: panicBacklogB + (1 << 20)}
	for i := 0; i < 200; i++ {
		*now = now.Add(time.Second)
		c.Observe(heavy)
		st := c.State()
		if st.Scale != 1 {
			t.Fatalf("第 %d 轮：清晰优先下分辨率绝不能为 %d（必须恒为 1）", i, st.Scale)
		}
		if st.Quality != initQuality {
			t.Fatalf("第 %d 轮：清晰优先下画质不应被改动，实际 %d", i, st.Quality)
		}
	}
	st := c.State()
	if st.FPS != minFPSLegible {
		t.Fatalf("极端拥塞帧率应停在地板 %d，实际 %d", minFPSLegible, st.FPS)
	}
}

// TestLegibleLossyJPEGNeverScales 锁死 JPEG（有损）清晰优先的底线：即便在极端
// 拥塞的链路（高延迟 + 巨大积压，对应中继场景），分辨率也绝不允许降采样；
// 帧率先压到地板，随后画质最多退到可读地板 legibleMinQuality——绝不能像旧的
// “流畅优先”那样停在低质量+高倍降采样把文字糊到无法辨认（用户实测复现）。
func TestLegibleLossyJPEGNeverScales(t *testing.T) {
	c, now := newTestController()
	c.SetLossless(false) // JPEG：有损
	c.SetLegibility(true)

	heavy := Sample{LatencyMS: panicLatencyMS + 300, BacklogB: panicBacklogB + (1 << 20)}
	for i := 0; i < 300; i++ {
		*now = now.Add(time.Second)
		c.Observe(heavy)
		st := c.State()
		if st.Scale != 1 {
			t.Fatalf("第 %d 轮：JPEG 清晰优先下分辨率绝不能为 %d（必须恒为 1）", i, st.Scale)
		}
		if st.Quality < legibleMinQuality {
			t.Fatalf("第 %d 轮：画质 %d 低于可读地板 %d", i, st.Quality, legibleMinQuality)
		}
	}
	st := c.State()
	if st.FPS != minFPSLegible {
		t.Fatalf("极端拥塞帧率应停在地板 %d，实际 %d", minFPSLegible, st.FPS)
	}
	if st.Quality != legibleMinQuality {
		t.Fatalf("帧率到底后画质应退到可读地板 %d，实际 %d", legibleMinQuality, st.Quality)
	}

	// 拥塞解除：按逆序先恢复画质回 initQuality，再升帧率。
	for i := 0; i < recoverStreak; i++ {
		*now = now.Add(time.Second)
		c.Observe(Sample{LatencyMS: 60, BacklogB: 0, EncodeMS: 5})
	}
	if st := c.State(); st.Quality != initQuality {
		t.Fatalf("链路恢复后画质应先回到初始档 %d，实际 %+v", initQuality, st)
	}
}
