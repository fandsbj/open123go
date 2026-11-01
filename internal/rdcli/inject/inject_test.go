// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package inject

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"open123go/internal/rdcli/proto"
)

// TestExtendedScan 锁死扩展键判定。
//
// 重点在“不该是扩展键的一个都不能是”：set-1 里 0x1c/0x1d/0x38 分别被
// Enter 与小键盘回车、左右 Ctrl、左右 Alt 共用，前端已归一成同一扫描码，
// 一旦误判为扩展键，主 Enter / Ctrl / Alt 会全部失灵（远程操作直接不可用）。
func TestExtendedScan(t *testing.T) {
	mustExtended := []int{0x48, 0x4b, 0x4d, 0x50, 0x53, 0x5b, 0x5c}
	for _, s := range mustExtended {
		if !extendedScan(s) {
			t.Fatalf("扫描码 0x%02x 应为扩展键（否则方向键/Delete/Win 会变成小键盘）", s)
		}
	}
	mustPlain := []int{0x01, 0x0e, 0x0f, 0x1c, 0x1d, 0x2a, 0x36, 0x38, 0x39, 0x1e, 0x2c}
	for _, s := range mustPlain {
		if extendedScan(s) {
			t.Fatalf("扫描码 0x%02x 不应为扩展键（否则主键位会失灵）", s)
		}
	}
}

// TestExtendedScanExcludesSharedKeys 回归：共用扫描码必须留在“非扩展”一侧。
//
// 0x35 在主键区是 `/`，前端 SCAN 表里也只被 Slash 使用；它曾被误列入扩展表，
// 后果是 Windows 上按 `/` 会打出小键盘除号（EXTENDEDKEY 让它变成 KP_Divide），
// 在 X11 上则映射到 keycode 106 而不是 61 —— 命令里带斜杠就全废了。
func TestExtendedScanExcludesSharedKeys(t *testing.T) {
	for _, sc := range []int{0x35, 0x37} {
		if extendedScan(sc) {
			t.Fatalf("扫描码 0x%02x 不能算扩展键：它与主区按键共用，判错会让主键位失灵", sc)
		}
	}
	if kc, ok := xKeycode(0x35); !ok || kc != 61 {
		t.Fatalf("`/` 应映射到 X11 keycode 61，实际 %d(ok=%v)", kc, ok)
	}
}

// TestXKeycodeSpotChecks 关键键位的 X11 映射（evdev 约定：主键区 keycode = 扫描码+8）。
func TestXKeycodeSpotChecks(t *testing.T) {
	want := map[int]byte{
		0x01: 9,   // Esc
		0x02: 10,  // 1
		0x0c: 20,  // -
		0x1c: 36,  // Enter（主回车，不是小键盘）
		0x1d: 37,  // Ctrl（左）
		0x2a: 50,  // LShift
		0x35: 61,  // /
		0x39: 65,  // Space
		0x3b: 67,  // F1
		0x48: 111, // ↑（扩展键，不能简单 +8，否则会撞上小键盘 8）
		0x53: 119, // Delete
		0x5b: 133, // 左 Win
	}
	for sc, w := range want {
		got, ok := xKeycode(sc)
		if !ok || got != w {
			t.Fatalf("扫描码 0x%02x 应映射到 keycode %d，实际 %d(ok=%v)", sc, w, got, ok)
		}
	}
	if _, ok := xKeycode(0); ok {
		t.Fatal("扫描码 0 应被判为非法")
	}
	if _, ok := xKeycode(0x200); ok {
		t.Fatal("超出 set-1 范围的扫描码应被判为非法")
	}
}

// TestXKeycodeCoversFrontendTable 用前端**真实**的 SCAN 表做覆盖守卫。
//
// 这是本包最有价值的一条测试：前端每加一个键位（新 e.code），后端如果忘了补映射，
// 表现是“按这个键远程毫无反应”——极难从现象反推。这里直接读 web/remote.html
// 的 SCAN 表，逐个验证都有合法 X11 keycode，把漂移挡在提交前。
func TestXKeycodeCoversFrontendTable(t *testing.T) {
	scans, err := frontendScans()
	if err != nil {
		t.Skipf("跳过：读不到前端页面（%v）", err)
	}
	if len(scans) < 60 {
		t.Fatalf("从前端解析到的键位只有 %d 个，SCAN 表可能被改动或解析失效", len(scans))
	}
	for code, sc := range scans {
		kc, ok := xKeycode(sc)
		if !ok {
			t.Errorf("前端会上报 %s(0x%02x)，但 X11 映射表里没有它（远程按这个键会毫无反应）", code, sc)
			continue
		}
		if kc == 0 {
			t.Errorf("%s(0x%02x) 映射到了非法 keycode 0", code, sc)
		}
	}
}

// TestInjectorWithoutBackend 验证“平台不支持”是一条显式路径而非静默失败。
// 这里刻意构造零值 Injector（不取平台后端），以免测试真的注入系统输入。
func TestInjectorWithoutBackend(t *testing.T) {
	in := &Injector{}
	if err := in.Handle(&proto.Input{Kind: proto.InputMove, X: 1, Y: 2}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("无平台后端时应返回 ErrUnsupported，实际 %v", err)
	}
	if err := in.Handle(nil); err != nil {
		t.Fatalf("nil 事件应被忽略，实际 %v", err)
	}
	if err := in.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	// Close 后静默丢弃：会话收尾阶段的事件不应再报错刷屏
	if err := in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x1e, Down: true}); err != nil {
		t.Fatalf("Close 后应静默丢弃，实际 %v", err)
	}
}

func TestInjectorUnknownKindIgnored(t *testing.T) {
	in := newStubInjector(&stubBackend{})
	if err := in.Handle(&proto.Input{Kind: 99}); err != nil {
		t.Fatalf("未知事件类型应静默忽略，实际 %v", err)
	}
}

// newStubInjector 构造带后端、键鼠全开的注入器（等价 New() 但不触碰真实系统输入）。
func newStubInjector(b backend) *Injector {
	in := &Injector{b: b}
	in.SetInputAllow(true, true)
	return in
}

// TestInjectorMapsReferenceToDesktop 验证坐标换算。
//
// 场景：DPI 虚拟化下采集是 1280×720 而桌面色标是 1920×1080，若不换算，
// 操作员把鼠标点到画面右下角，受助机光标只会走到屏幕的 2/3 处。
func TestInjectorMapsReferenceToDesktop(t *testing.T) {
	b := &sizingStub{sw: 1920, sh: 1080}
	in := newStubInjector(b)

	// 未设置参考尺寸：原样透传（保持旧行为，不引入意外缩放）
	if err := in.Handle(&proto.Input{Kind: proto.InputMove, X: 640, Y: 360}); err != nil {
		t.Fatal(err)
	}
	if b.gotX != 640 || b.gotY != 360 {
		t.Fatalf("未设参考尺寸时应原样透传，实际 (%d,%d)", b.gotX, b.gotY)
	}

	// 参考尺寸小于桌面：按比例放大
	in.SetReference(1280, 720)
	if err := in.Handle(&proto.Input{Kind: proto.InputMove, X: 640, Y: 360}); err != nil {
		t.Fatal(err)
	}
	if b.gotX != 960 || b.gotY != 540 {
		t.Fatalf("640x360@1280x720 应换算为 960x540，实际 (%d,%d)", b.gotX, b.gotY)
	}

	// 参考尺寸等于桌面：必须逐像素相等（不能因整数除法丢 1px，否则指针永远差一点）
	in.SetReference(1920, 1080)
	if err := in.Handle(&proto.Input{Kind: proto.InputMove, X: 1919, Y: 1079}); err != nil {
		t.Fatal(err)
	}
	if b.gotX != 1919 || b.gotY != 1079 {
		t.Fatalf("尺寸一致时不应换算，实际 (%d,%d)", b.gotX, b.gotY)
	}
}

// TestInjectorKeyDispatch 验证按键事件把扫描码与扩展位一起传下去。
func TestInjectorKeyDispatch(t *testing.T) {
	b := &sizingStub{}
	in := newStubInjector(b)
	if err := in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x48, Down: true}); err != nil {
		t.Fatal(err)
	}
	if b.gotScan != 0x48 || !b.gotExt || !b.gotDown {
		t.Fatalf("↑ 按下应为 scan=0x48 ext=true down=true，实际 scan=0x%02x ext=%v down=%v",
			b.gotScan, b.gotExt, b.gotDown)
	}
}

// TestInjectorInputAllowGating 回归：受助机侧「键盘 / 鼠标」勾选关闭后，
// 对应的按下/移动/滚轮事件必须被静默丢弃；释放（up）不受开关限制——
// 否则“按下→取消勾选→松开”会让受助机的鼠标键/修饰键永久卡在按下状态。
func TestInjectorInputAllowGating(t *testing.T) {
	// 关鼠标：移动/按下/滚轮全部不落到后端，也不记账（OS 层根本没按下，无需释放）
	b := &sizingStub{}
	in := newStubInjector(b)
	in.SetInputAllow(true, false)
	_ = in.Handle(&proto.Input{Kind: proto.InputMove, X: 1, Y: 1})
	if b.gotX == 1 {
		t.Fatal("鼠标关闭后移动事件不应注入")
	}
	_ = in.Handle(&proto.Input{Kind: proto.InputDown, Buttons: 1})
	if b.gotButton != 0 {
		t.Fatal("鼠标关闭后按下事件不应注入")
	}
	in.SetInputAllow(true, true)
	in.ReleaseAll()
	if b.gotButton != 0 {
		t.Fatalf("关鼠标期间被拦下的按下未到 OS 层，ReleaseAll 不应补发，实际 gotButton=%d", b.gotButton)
	}

	// 关键盘：按下不落到后端、不记账；重新打开后 ReleaseAll 也不补发
	b = &sizingStub{}
	in = newStubInjector(b)
	in.SetInputAllow(false, true)
	_ = in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x2a, Down: true})
	if b.gotScan != 0 {
		t.Fatal("键盘关闭后按下事件不应注入")
	}
	in.SetInputAllow(true, true)
	in.ReleaseAll()
	if b.gotScan != 0 {
		t.Fatalf("关键盘期间被拦下的按下未到 OS 层，ReleaseAll 不应补发，实际 scan=0x%02x", b.gotScan)
	}

	// 按下在前、关闭在后、松开在后：释放必须照常送达（防卡键的核心场景）
	b = &sizingStub{}
	in = newStubInjector(b)
	_ = in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x2a, Down: true})
	if b.gotScan != 0x2a || !b.gotDown {
		t.Fatalf("键盘开启时按下应注入，实际 scan=0x%02x down=%v", b.gotScan, b.gotDown)
	}
	in.SetInputAllow(false, true)
	_ = in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x2a, Down: false})
	if b.gotScan != 0x2a || b.gotDown {
		t.Fatalf("键盘关闭后松开仍应送达（防卡键），实际 scan=0x%02x down=%v", b.gotScan, b.gotDown)
	}
	// 鼠标同理：开启→按下→关闭→松开，释放照常送达
	in.SetInputAllow(true, true)
	_ = in.Handle(&proto.Input{Kind: proto.InputDown, Buttons: 2})
	if b.gotButton != 2 {
		t.Fatalf("鼠标开启时按下应注入，实际 gotButton=%d", b.gotButton)
	}
	in.SetInputAllow(true, false)
	_ = in.Handle(&proto.Input{Kind: proto.InputUp, Buttons: 2})
	if b.gotButton != 2 {
		t.Fatalf("鼠标关闭后松开仍应送达（防卡键），实际 gotButton=%d", b.gotButton)
	}
}

// frontendScans 从 web/remote.html 的 SCAN 表解析 code → PS/2 set-1 扫描码。
func frontendScans() (map[string]int, error) {
	path := filepath.Join("..", "..", "..", "web", "remote.html")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	const marker = "const SCAN={"
	start := bytes.Index(b, []byte(marker))
	if start < 0 {
		return nil, errors.New("未找到 SCAN 表")
	}
	body := b[start+len(marker):]
	if end := bytes.Index(body, []byte("};")); end >= 0 {
		body = body[:end]
	}
	// 表里形如 KeyA:0x1e,Digit1:0x02,...，也只可能是这种形式。
	re := regexp.MustCompile(`([A-Za-z][A-Za-z0-9]*)\s*:\s*(0x[0-9a-fA-F]+)`)
	out := map[string]int{}
	for _, m := range re.FindAllSubmatch(body, -1) {
		v, err := strconv.ParseInt(string(m[2]), 0, 32)
		if err != nil || v <= 0 || v > 0xff {
			continue
		}
		out[string(m[1])] = int(v)
	}
	return out, nil
}

// stubBackend 空实现，便于在不触碰真实系统输入的前提下验证事件分派。
type stubBackend struct{}

func (stubBackend) move(int, int) error       { return nil }
func (stubBackend) button(int, bool) error    { return nil }
func (stubBackend) wheel(int) error           { return nil }
func (stubBackend) key(int, bool, bool) error { return nil }

// sizingStub 记录收到的输入，并自报桌面尺寸（实现 screenSizer）。
type sizingStub struct {
	sw, sh int

	gotX, gotY      int
	gotScan         int
	gotExt, gotDown bool
	gotButton       int
	gotWheel        int
}

func (s *sizingStub) move(x, y int) error        { s.gotX, s.gotY = x, y; return nil }
func (s *sizingStub) button(b int, _ bool) error { s.gotButton = b; return nil }
func (s *sizingStub) wheel(d int) error          { s.gotWheel = d; return nil }
func (s *sizingStub) key(scan int, down, ext bool) error {
	s.gotScan, s.gotDown, s.gotExt = scan, down, ext
	return nil
}
func (s *sizingStub) screenSize() (int, int, bool) { return s.sw, s.sh, true }

// TestHandleReleaseAllDoesNotDeadlock 回归：Handle 处理 InputReleaseAll 时曾
// 在持有 in.mu 的情况下调用 ReleaseAll——而 ReleaseAll 会再次 Lock；
// sync.Mutex 不可重入 → 永久死锁。该事件的触发条件是操作员**切换窗口失焦**
// （前端 blur → releaseHostKeys）或焦点进入输入框；死锁后所有键鼠事件全部
// 阻塞在锁上，表现为「画面照常动、键鼠全部失效」。修复方式是拆出
// releaseAllLocked（已持锁版本）供 Handle 内部复用。
func TestHandleReleaseAllDoesNotDeadlock(t *testing.T) {
	in := newStubInjector(&sizingStub{})
	done := make(chan struct{})
	go func() {
		_ = in.Handle(&proto.Input{Kind: proto.InputReleaseAll})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Handle(InputReleaseAll) 2 秒未返回：死锁回归（Handle 持锁调 ReleaseAll 再 Lock）")
	}
	// 急救之后注入器必须仍然可用：后续键鼠事件要能正常处理。
	if err := in.Handle(&proto.Input{Kind: proto.InputKey, Key: 0x2a, Down: true}); err != nil {
		t.Fatalf("ReleaseAll 后注入器应仍可用，实际报错: %v", err)
	}
	if err := in.Handle(&proto.Input{Kind: proto.InputMove, X: 10, Y: 10}); err != nil {
		t.Fatalf("ReleaseAll 后鼠标事件应正常处理，实际报错: %v", err)
	}
}
