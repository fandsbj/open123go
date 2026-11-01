// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package x11clip

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
)

// fakeX 是一个假 X server：实现 Backend，记录收到的请求，并按测试脚本投递事件。
//
// 这样做的价值：X11 选区区协议最容易出错的地方（数据编码、TARGETS 内容、
// INCR 分块边界、多候选回退顺序）都能在没有 X server 的机器上跑回归测试 ——
// 真机上真正容易写错的正是这些逻辑，而不是「把字节发给 X server」这一步。
type fakeX struct {
	mu       sync.Mutex
	atomNext xproto.Atom
	atoms    map[string]xproto.Atom

	events chan any

	ownerSet []xproto.Atom
	converts []convertCall
	changes  []changeCall
	sent     [][]byte
	watched  []xproto.Window

	win           xproto.Window
	maxReq        int
	getPropN      int
	getReply      func(call convertCall) (byte, xproto.Atom, uint32, []byte, error)
	onConvert     func(f *fakeX, c convertCall)
	ownerOverride *xproto.Window
}

type convertCall struct {
	sel       xproto.Atom
	target    xproto.Atom
	prop      xproto.Atom
	requestor xproto.Window
}

type changeCall struct {
	mode   byte
	win    xproto.Window
	prop   xproto.Atom
	typ    xproto.Atom
	format byte
	data   []byte
}

func newFakeX() *fakeX {
	return &fakeX{
		atomNext: 100, // 避开 1..68 的 X 预定义原子
		atoms:    map[string]xproto.Atom{},
		events:   make(chan any, 512),
		win:      0x5000,
		maxReq:   4096,
	}
}

// atom 查名字对应的原子 id（客户端已 intern 过，故必然存在）。
func (f *fakeX) atom(t *testing.T, name string) xproto.Atom {
	t.Helper()
	if name == "STRING" {
		return xproto.AtomString // X 预定义原子，客户端不会 intern
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.atoms[name]
	if !ok {
		t.Fatalf("原子 %q 未被 intern（客户端应当主动取过）", name)
	}
	return a
}

func (f *fakeX) push(ev any) { f.events <- ev } // 缓冲 512，测试用例的事件量远小于此

func (f *fakeX) InternAtom(name string) (xproto.Atom, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.atoms[name]; ok {
		return a, nil
	}
	a := f.atomNext
	f.atomNext++
	f.atoms[name] = a
	return a, nil
}

func (f *fakeX) CreateClipboardWindow() (xproto.Window, error) { return f.win, nil }
func (f *fakeX) MaxRequestBytes() int                          { return f.maxReq }

func (f *fakeX) WatchProperty(win xproto.Window) error {
	f.mu.Lock()
	f.watched = append(f.watched, win)
	f.mu.Unlock()
	return nil
}

func (f *fakeX) SetSelectionOwner(sel xproto.Atom, owner xproto.Window) error {
	f.mu.Lock()
	f.ownerSet = append(f.ownerSet, sel)
	f.mu.Unlock()
	return nil
}

func (f *fakeX) GetSelectionOwner(sel xproto.Atom) (xproto.Window, error) {
	f.mu.Lock()
	ov := f.ownerOverride
	f.mu.Unlock()
	if ov != nil {
		return *ov, nil
	}
	return f.win, nil
}

func (f *fakeX) ConvertSelection(sel, target, prop xproto.Atom, requestor xproto.Window) error {
	c := convertCall{sel: sel, target: target, prop: prop, requestor: requestor}
	f.mu.Lock()
	f.converts = append(f.converts, c)
	cb := f.onConvert
	f.mu.Unlock()
	if cb != nil {
		cb(f, c) // 由测试决定如何应答（拒答 / 立即给数据 / 走 INCR）
	}
	return nil
}

func (f *fakeX) GetProperty(del bool, win xproto.Window, prop xproto.Atom, offset, length uint32) (byte, xproto.Atom, uint32, []byte, error) {
	f.mu.Lock()
	f.getPropN++
	cb := f.getReply
	f.mu.Unlock()
	if cb == nil {
		return 8, xproto.AtomNone, 0, nil, nil
	}
	return cb(convertCall{prop: prop, requestor: win})
}

func (f *fakeX) ChangeProperty(mode byte, win xproto.Window, prop, typ xproto.Atom, format byte, data []byte) error {
	f.mu.Lock()
	f.changes = append(f.changes, changeCall{mode: mode, win: win, prop: prop, typ: typ, format: format, data: append([]byte(nil), data...)})
	f.mu.Unlock()
	return nil
}

func (f *fakeX) SendEvent(dest xproto.Window, ev []byte) error {
	f.mu.Lock()
	f.sent = append(f.sent, append([]byte(nil), ev...))
	f.mu.Unlock()
	return nil
}

func (f *fakeX) WaitForEvent() (any, error) {
	ev, ok := <-f.events
	if !ok {
		return nil, errors.New("fake: 连接已关闭")
	}
	return ev, nil
}

// ---- 断言辅助 ----

func (f *fakeX) changeList() []changeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]changeCall(nil), f.changes...)
}

func (f *fakeX) sentList() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.sent...)
}

func (f *fakeX) convertList() []convertCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]convertCall(nil), f.converts...)
}

// waitFor 轮询等待条件成立，避免用固定 sleep 造成偶发失败。
func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", desc)
}

// decodeAtoms 解出 32bit 属性里的原子列表（xgb 线上编码为小端）。
func decodeAtoms(b []byte) []xproto.Atom {
	out := make([]xproto.Atom, 0, len(b)/4)
	for i := 0; i+4 <= len(b); i += 4 {
		out = append(out, xproto.Atom(uint32(b[i])|uint32(b[i+1])<<8|uint32(b[i+2])<<16|uint32(b[i+3])<<24))
	}
	return out
}

func notifyEvent(sel, target, prop xproto.Atom, requestor xproto.Window) xproto.SelectionNotifyEvent {
	return xproto.SelectionNotifyEvent{Selection: sel, Target: target, Property: prop, Requestor: requestor}
}

// propNotify 「对方刚写入属性」的通知（读取方据此去读下一块）。
func propNotify(prop xproto.Atom) xproto.PropertyNotifyEvent {
	return xproto.PropertyNotifyEvent{Atom: prop, State: xproto.PropertyNewValue}
}

// firstChange 从记录里找出符合条件的第一条属性写入。
func firstChange(chs []changeCall, typ xproto.Atom) (changeCall, bool) {
	for _, ch := range chs {
		if ch.typ == typ {
			return ch, true
		}
	}
	return changeCall{}, false
}

// ---- 用例 ----

// TestWriteThenServeText 覆盖最核心的链路：自己当 owner，并在别人来取数据时把内容交出去。
func TestWriteThenServeText(t *testing.T) {
	f := newFakeX()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	const text = "hello 世界 😀"
	if err := c.Write(text); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	if n := len(f.ownerSet); n != 1 {
		t.Fatalf("应声明 1 次选区所有权，实际 %d", n)
	}
	if got := f.ownerSet[0]; got != f.atom(t, "CLIPBOARD") {
		t.Fatalf("应在 CLIPBOARD 上声明所有权，实际原子 %d", got)
	}

	// 模拟另一个程序来取文本
	prop := f.atom(t, "123GO_CLIP_SEL")
	f.push(xproto.SelectionRequestEvent{
		Requestor: 0x1234, Selection: f.atom(t, "CLIPBOARD"),
		Target: f.atom(t, "UTF8_STRING"), Property: prop,
	})
	waitFor(t, "应答取数请求", func() bool { return len(f.changeList()) >= 1 })

	ch := f.changeList()[0]
	if ch.win != 0x1234 {
		t.Fatalf("数据应写到请求方窗口(0x1234)，实际 0x%x", ch.win)
	}
	if ch.prop != prop || ch.typ != f.atom(t, "UTF8_STRING") || ch.format != 8 {
		t.Fatalf("属性/类型/格式不符: prop=%d typ=%d format=%d", ch.prop, ch.typ, ch.format)
	}
	if string(ch.data) != text {
		t.Fatalf("数据不一致:\n want %q\n got  %q", text, ch.data)
	}

	// 必须回 SelectionNotify，否则请求方会一直等
	waitFor(t, "回 SelectionNotify", func() bool { return len(f.sentList()) >= 1 })
	ev := xproto.SelectionNotifyEventNew(f.sentList()[0]).(xproto.SelectionNotifyEvent)
	if ev.Requestor != 0x1234 || ev.Selection != f.atom(t, "CLIPBOARD") ||
		ev.Target != f.atom(t, "UTF8_STRING") || ev.Property != prop {
		t.Fatalf("SelectionNotify 内容不符: %+v", ev)
	}
}

// TestServeTargets 校验 TARGETS 应答：必须含自身与 TIMESTAMP，并列出所有可提供的类型。
func TestServeTargets(t *testing.T) {
	f := newFakeX()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	if err := c.Write("x"); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	f.push(xproto.SelectionRequestEvent{
		Requestor: 0x99, Selection: f.atom(t, "CLIPBOARD"),
		Target: f.atom(t, "TARGETS"), Property: xproto.AtomNone, // 未指定属性名 → 应回落到 target 名
	})
	waitFor(t, "应答 TARGETS", func() bool { return len(f.changeList()) >= 1 })

	ch := f.changeList()[0]
	if ch.prop != f.atom(t, "TARGETS") {
		t.Fatalf("请求方未指定属性名时应用 target 作属性名，实际原子 %d", ch.prop)
	}
	if ch.typ != xproto.AtomAtom || ch.format != 32 {
		t.Fatalf("TARGETS 应为 32bit ATOM，实际 type=%d format=%d", ch.typ, ch.format)
	}
	got := map[xproto.Atom]bool{}
	for _, a := range decodeAtoms(ch.data) {
		got[a] = true
	}
	for _, name := range []string{"TARGETS", "TIMESTAMP", "UTF8_STRING", "TEXT", "STRING"} {
		if !got[f.atom(t, name)] {
			t.Fatalf("TARGETS 缺少 %s（实际 %v）", name, decodeAtoms(ch.data))
		}
	}
}

// TestServeUnknownTargetFails 不支持的 target 必须以 Property=None 明确失败。
func TestServeUnknownTargetFails(t *testing.T) {
	f := newFakeX()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	if err := c.Write("x"); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	rtf, _ := f.InternAtom("text/rtf")
	f.push(xproto.SelectionRequestEvent{
		Requestor: 0x77, Selection: f.atom(t, "CLIPBOARD"), Target: rtf, Property: f.atom(t, "123GO_CLIP_SEL"),
	})
	waitFor(t, "失败应答", func() bool { return len(f.sentList()) >= 1 })
	ev := xproto.SelectionNotifyEventNew(f.sentList()[0]).(xproto.SelectionNotifyEvent)
	if ev.Property != xproto.AtomNone {
		t.Fatalf("不支持的 target 应回 Property=None，实际 %d", ev.Property)
	}
	if len(f.changeList()) != 0 {
		t.Fatalf("不支持的 target 不应写属性，实际 %d 次", len(f.changeList()))
	}
}

// TestReadText 覆盖读取链路：发 ConvertSelection → 收 SelectionNotify → 读属性。
func TestReadText(t *testing.T) {
	f := newFakeX()
	const text = "从别处复制的文本"
	f.onConvert = func(f *fakeX, c convertCall) {
		f.push(notifyEvent(c.sel, c.target, c.prop, c.requestor))
	}
	f.getReply = func(convertCall) (byte, xproto.Atom, uint32, []byte, error) {
		return 8, f.atom(t, "UTF8_STRING"), 0, []byte(text), nil
	}
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	got, err := c.Read("text/plain")
	if err != nil {
		t.Fatalf("Read 失败: %v", err)
	}
	if got != text {
		t.Fatalf("读到 %q，期望 %q", got, text)
	}
	cs := f.convertList()
	if len(cs) != 1 || cs[0].sel != f.atom(t, "CLIPBOARD") || cs[0].target != f.atom(t, "UTF8_STRING") {
		t.Fatalf("应只发起一次 CLIPBOARD/UTF8_STRING 转换，实际 %+v", cs)
	}
}

// TestReadRefusedThenPrimary 前一个选区拒答时应继续尝试下一个（Linux 惯例的 PRIMARY 回退）。
func TestReadRefusedThenPrimary(t *testing.T) {
	f := newFakeX()
	const text = "PRIMARY 里的选中文本"
	f.onConvert = func(f *fakeX, c convertCall) {
		if c.sel == xproto.AtomPrimary && c.target == f.atom(t, "UTF8_STRING") {
			f.push(notifyEvent(c.sel, c.target, c.prop, c.requestor))
			return
		}
		f.push(notifyEvent(c.sel, c.target, xproto.AtomNone, c.requestor)) // 拒答
	}
	f.getReply = func(convertCall) (byte, xproto.Atom, uint32, []byte, error) {
		return 8, f.atom(t, "UTF8_STRING"), 0, []byte(text), nil
	}
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	got, err := c.Read("text/plain")
	if err != nil {
		t.Fatalf("Read 失败: %v", err)
	}
	if got != text {
		t.Fatalf("读到 %q，期望 %q", got, text)
	}
	cs := f.convertList()
	if last := cs[len(cs)-1]; last.sel != xproto.AtomPrimary {
		t.Fatalf("最后应尝试 PRIMARY，实际 %+v", cs)
	}
	if len(cs) < 4 {
		t.Fatalf("CLIPBOARD 的 3 个 target 全拒答后才轮到 PRIMARY，实际只发了 %d 次", len(cs))
	}
}

// TestReadNothing 无人拥有选区时返回空且不报错（即「剪贴板里没有文本」）。
func TestReadNothing(t *testing.T) {
	f := newFakeX()
	f.onConvert = func(f *fakeX, c convertCall) {
		f.push(notifyEvent(c.sel, c.target, xproto.AtomNone, c.requestor))
	}
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	got, err := c.Read("text/plain")
	if err != nil || got != "" {
		t.Fatalf("期望 (\"\", nil)，实际 (%q, %v)", got, err)
	}
}

// TestReadINCR 覆盖分块读取：owner 先声明 INCR，之后每块由一个属性变化通知驱动。
func TestReadINCR(t *testing.T) {
	f := newFakeX()
	chunks := []string{"第一块", "第二块", "第三块"}
	f.onConvert = func(f *fakeX, c convertCall) {
		f.push(notifyEvent(c.sel, c.target, c.prop, c.requestor))
	}
	// 第 1 次 GetProperty 返回 INCR 声明；之后每次调用取一块，直到零长度表示结束。
	// 时序要点：客户端每轮都是「先收到属性变化通知，再读属性」，而通知对应的是
	// 「对方刚把数据写进属性」这个动作 —— 所以每次返回数据前补一个通知；
	// 真正的 owner 也是先写属性（触发通知）我们才读得到。
	f.getReply = func(call convertCall) (byte, xproto.Atom, uint32, []byte, error) {
		f.mu.Lock()
		n := f.getPropN
		f.mu.Unlock()
		idx := n - 2 // 第 1 次是 INCR 声明，之后依次是各块
		switch {
		case n == 1:
			f.push(propNotify(call.prop)) // 宣告第一块即将写入
			return 8, f.atom(t, "INCR"), 0, []byte{0, 0, 0, 0}, nil
		case idx < len(chunks):
			f.push(propNotify(call.prop)) // 宣告下一块（含最后的零长度结束标记）
			return 8, f.atom(t, "UTF8_STRING"), 0, []byte(chunks[idx]), nil
		default:
			return 8, f.atom(t, "UTF8_STRING"), 0, nil, nil
		}
	}
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	got, err := c.Read("text/plain")
	if err != nil {
		t.Fatalf("Read 失败: %v", err)
	}
	if want := strings.Join(chunks, ""); got != want {
		t.Fatalf("分块读取结果 %q，期望 %q", got, want)
	}
}

// TestWriteINCRChunks 覆盖分块发送：数据超过单请求上限时先声明 INCR，再按对方删除通知逐块补发。
func TestWriteINCRChunks(t *testing.T) {
	f := newFakeX()
	f.maxReq = 8
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	text := "0123456789abcdefghij" // 20 字节 → 8+8+4
	if err := c.Write(text); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	prop := f.atom(t, "123GO_CLIP_SEL")
	f.push(xproto.SelectionRequestEvent{
		Requestor: 0x88, Selection: f.atom(t, "CLIPBOARD"),
		Target: f.atom(t, "UTF8_STRING"), Property: prop,
	})
	waitFor(t, "INCR 声明", func() bool { return len(f.changeList()) >= 1 })
	first := f.changeList()[0]
	if first.typ != f.atom(t, "INCR") || first.format != 32 {
		t.Fatalf("应先以 INCR 类型声明总长，实际 type=%d format=%d", first.typ, first.format)
	}
	if got := decodeAtoms(first.data); len(got) != 1 || got[0] != xproto.Atom(len(text)) {
		t.Fatalf("INCR 声明的总长应为 %d，实际 %v", len(text), got)
	}
	if len(f.watched) == 0 || f.watched[0] != 0x88 {
		t.Fatalf("应订阅请求方窗口的属性变化，实际 %+v", f.watched)
	}

	// 请求方每删一次属性，我们就补发一块；4 次后（3 块 + 零长度结束标记）应结束。
	for i := 0; i < 4; i++ {
		f.push(xproto.PropertyNotifyEvent{Window: 0x88, Atom: prop, State: xproto.PropertyDelete})
	}
	waitFor(t, "分块补发完成", func() bool { return len(f.changeList()) >= 5 })

	chunks := f.changeList()[1:]
	var joined []byte
	for i, ch := range chunks[:len(chunks)-1] {
		if len(ch.data) > f.maxReq {
			t.Fatalf("第 %d 块 %d 字节，超过单请求上限 %d", i, len(ch.data), f.maxReq)
		}
		joined = append(joined, ch.data...)
	}
	if tail := chunks[len(chunks)-1]; len(tail.data) != 0 {
		t.Fatalf("最后一块应为零长度结束标记，实际 %q", tail.data)
	}
	if string(joined) != text {
		t.Fatalf("分块内容拼回后 %q，期望 %q", joined, text)
	}
}

// TestReadURIList 覆盖「从文件管理器复制的文件列表」这种非文本 target。
func TestReadURIList(t *testing.T) {
	f := newFakeX()
	const uri = "file:///home/u/a%20b.txt\r\n"
	f.onConvert = func(f *fakeX, c convertCall) {
		if c.target == f.atom(t, "text/uri-list") {
			f.push(notifyEvent(c.sel, c.target, c.prop, c.requestor))
			return
		}
		f.push(notifyEvent(c.sel, c.target, xproto.AtomNone, c.requestor))
	}
	f.getReply = func(convertCall) (byte, xproto.Atom, uint32, []byte, error) {
		return 8, f.atom(t, "text/uri-list"), 0, []byte(uri), nil
	}
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	got, err := c.Read("text/uri-list")
	if err != nil {
		t.Fatalf("Read 失败: %v", err)
	}
	if got != uri {
		t.Fatalf("读到 %q，期望 %q", got, uri)
	}
	if cs := f.convertList(); cs[0].target != f.atom(t, "text/uri-list") {
		t.Fatalf("首个 target 应为 text/uri-list，实际 %+v", cs[0])
	}
}

// TestWriteOwnershipStolen 所有权被抢走时必须报错（而不是宣称复制成功）。
func TestWriteOwnershipStolen(t *testing.T) {
	f := newFakeX()
	stolen := xproto.Window(0x999)
	f.ownerOverride = &stolen
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	if err := c.Write("x"); err == nil {
		t.Fatal("所有权被抢占时应报错")
	}
}

// TestReadTimeout 是防御性用例：owner 既不回通知也不断开时，读取必须有超时上界。
func TestReadTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("短模式跳过 3 秒超时用例")
	}
	f := newFakeX()
	f.onConvert = func(*fakeX, convertCall) {} // 故意不回应
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	start := time.Now()
	if _, err := c.Read("text/plain"); err == nil {
		t.Fatal("等待超时应当返回错误")
	}
	if el := time.Since(start); el < readTimeout/2 {
		t.Fatalf("过早返回（%v），超时机制可能未生效", el)
	}
}

// TestDeadConnection 连接断开后读取应立刻报错，而不是一直挂到超时。
func TestDeadConnection(t *testing.T) {
	f := newFakeX()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	close(f.events) // 模拟 X server 断开
	waitFor(t, "分发器退出", func() bool {
		select {
		case <-c.deadCh:
			return true
		default:
			return false
		}
	})
	start := time.Now()
	if _, err := c.Read("text/plain"); err == nil {
		t.Fatal("连接断开后读取应报错")
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("连接断开应立即返回，实际耗时 %v", el)
	}
}

// TestUnsupportedMime 未支持的 MIME 应直接报错，而不是去问 X server。
func TestUnsupportedMime(t *testing.T) {
	f := newFakeX()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	if _, err := c.Read("image/png"); err == nil {
		t.Fatal("不支持的 MIME 应报错")
	}
	if len(f.convertList()) != 0 {
		t.Fatalf("不支持的 MIME 不应发起转换，实际 %+v", f.convertList())
	}
}

// TestFirstChangeHelper 保护测试辅助函数本身（避免断言写错方向）。
func TestFirstChangeHelper(t *testing.T) {
	chs := []changeCall{{typ: 7}, {typ: 9}}
	if _, ok := firstChange(chs, 9); !ok {
		t.Fatal("应能找到类型为 9 的记录")
	}
	if _, ok := firstChange(chs, 5); ok {
		t.Fatal("不应找到不存在的类型")
	}
}
