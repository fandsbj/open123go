// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package x11clip 用纯 Go（零 CGO）直接实现 X11 剪贴板的文本读写。
//
// 为什么需要它：Linux 没有统一的内核剪贴板 API，剪贴板由 X11 的「选区所有权」模型
// 实现 —— 谁声明拥有 CLIPBOARD 选区，谁就负责在别人来取数据时把数据交出去。
// xclip / wl-copy 这类工具之所以写入后还要 fork 一个常驻进程，正是因为这个模型：
// owner 一退出，选区立即失效。本程序本身就是常驻的，直接自己持有选区即可，
// 于是彻底摆脱「机器上必须装了剪贴板工具」的依赖。
//
// 协议要点（ICCCM）：
//   - 写：SetSelectionOwner 声明所有权。之后其他程序来取数据时，X server 会把
//     SelectionRequest 事件发给我们；我们必须把数据 ChangeProperty 到**请求方窗口**
//     的指定属性上，再 SendEvent 回一个 SelectionNotify 告知完成。
//   - 读：向当前 owner 发 ConvertSelection；owner 写完后回 SelectionNotify，
//     我们再到自己的窗口上把该属性读出来（连同删除）。
//   - 数据超过单次请求上限时必须走 INCR 分块：owner 先用 INCR 类型声明总长，
//     之后每收到请求方「属性已删除」的通知就补发一块，最后发一个零长度块表示结束。
//
// 为了能在没有 X server 的环境（Windows 开发机、CI）做协议级回归测试，所有与
// X server 的交互都收敛在 Backend 接口之后；本文件只负责协议逻辑，因而可被完整测试。
package x11clip

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

const (
	// propName 是我们读取剪贴板时使用的属性名。属性名由请求方自选，取一个带前缀的
	// 名字可避免与其他程序同时转换时互相覆盖（我们内部也会串行化读取）。
	propName = "123GO_CLIP_SEL"

	// readTimeout 单次选区转换（ConvertSelection → SelectionNotify）的等待上限。
	// 该调用位于 HTTP 请求路径上，必须有上界，否则 owner 无响应会挂住整个接口。
	readTimeout = 3 * time.Second
	// incrChunkTimeout INCR 分块传输中相邻两块的最大间隔。
	incrChunkTimeout = 3 * time.Second
	// maxClipBytes 剪贴板内容的读取上限，防止异常的 owner 无限灌数据把我们撑爆。
	maxClipBytes = 8 << 20
)

// Backend 抽象与 X server 的交互。生产实现是直连的 xgb；测试用假实现即可覆盖
// 全部协议逻辑（编码、回退顺序、INCR 分块等），无需真的启动 X server。
type Backend interface {
	// InternAtom 取得原子名对应的原子 ID。
	InternAtom(name string) (xproto.Atom, error)
	// CreateClipboardWindow 建一个不映射的 1×1 窗口并订阅 PropertyChange 事件。
	// 选区所有权挂在窗口上，这个窗口同时充当读取时的属性中转窗口。
	CreateClipboardWindow() (xproto.Window, error)
	// MaxRequestBytes 单次请求可携带的最大字节数，决定何时必须改用 INCR。
	MaxRequestBytes() int
	SetSelectionOwner(sel xproto.Atom, owner xproto.Window) error
	GetSelectionOwner(sel xproto.Atom) (xproto.Window, error)
	ConvertSelection(sel, target, prop xproto.Atom, requestor xproto.Window) error
	// GetProperty 读取属性（typ 过滤用 Any），del 为真时读后即删。
	GetProperty(del bool, win xproto.Window, prop xproto.Atom, offset, length uint32) (format byte, typ xproto.Atom, bytesAfter uint32, value []byte, err error)
	ChangeProperty(mode byte, win xproto.Window, prop, typ xproto.Atom, format byte, data []byte) error
	SendEvent(dest xproto.Window, ev []byte) error
	// WatchProperty 订阅指定窗口的属性变化（INCR 传输时需要监听请求方窗口）。
	WatchProperty(win xproto.Window) error
	// WaitForEvent 阻塞取一个事件；连接断开时返回错误。
	// 返回值为 xproto 的事件结构体（如 xproto.SelectionNotifyEvent），便于测试注入。
	WaitForEvent() (any, error)
}

// logf 可选的调试日志出口；由调用方注入（默认丢弃）。
var (
	logMu   sync.Mutex
	logFunc func(format string, args ...any)
)

// SetLogger 注入日志出口，便于在真机上排查连接/选区问题。
func SetLogger(f func(format string, args ...any)) {
	logMu.Lock()
	logFunc = f
	logMu.Unlock()
}

func logDebug(format string, args ...any) {
	logMu.Lock()
	f := logFunc
	logMu.Unlock()
	if f != nil {
		f(format, args...)
	}
}

// Client 是常驻的 X11 剪贴板客户端。一个进程一个实例即可：它持有选区所有权，
// 必须与进程同生命周期。
type Client struct {
	b   Backend
	win xproto.Window

	aClipboard  xproto.Atom // CLIPBOARD 选区
	aPrimary    xproto.Atom // PRIMARY 选区（Linux「鼠标选中即复制」）
	aUTF8       xproto.Atom // UTF8_STRING
	aText       xproto.Atom // TEXT
	aString     xproto.Atom // STRING（X 预定义原子）
	aTargets    xproto.Atom // TARGETS
	aTimestamp  xproto.Atom // TIMESTAMP
	aIncr       xproto.Atom // INCR
	aProp       xproto.Atom // 我们读取时使用的属性名
	aURIList    xproto.Atom // text/uri-list
	aGNOMEFiles xproto.Atom // x-special/gnome-copied-files

	notifyCh chan xproto.SelectionNotifyEvent // 转换完成通知
	propCh   chan xproto.PropertyNotifyEvent  // 属性变化（INCR 读取用）
	deadCh   chan struct{}                    // 连接断开

	readMu sync.Mutex // 读取必须串行：属性名唯一，不能有两个转换同时进行

	serveMu sync.Mutex             // 保护 offered / serving
	offered map[xproto.Atom][]byte // 当前对外提供的 target → 数据
	serving *incrServe             // 正在进行中的 INCR 发送
}

// incrServe INCR 发送状态：数据太大时按请求方的删除通知逐块补发。
type incrServe struct {
	req  xproto.Window // 请求方窗口（数据写在它的属性上）
	prop xproto.Atom   // 请求方指定的属性名
	typ  xproto.Atom   // 数据类型
	data []byte
	off  int
}

// Dial 连接 DISPLAY 指向的 X server 并启动剪贴板客户端。
// 无 DISPLAY、连不上或认证失败时返回错误，调用方应视为「本环境不支持 X11 剪贴板」。
func Dial() (*Client, error) {
	b, err := dialXGB()
	if err != nil {
		return nil, err
	}
	c, err := New(b)
	if err != nil {
		return nil, err
	}
	logDebug("x11clip: 已连接 X server（%s）", b.describe())
	return c, nil
}

// New 基于给定后端构造客户端（测试注入假后端时使用）。
func New(b Backend) (*Client, error) {
	c := &Client{
		b:        b,
		notifyCh: make(chan xproto.SelectionNotifyEvent, 16),
		propCh:   make(chan xproto.PropertyNotifyEvent, 64),
		deadCh:   make(chan struct{}),
	}
	win, err := b.CreateClipboardWindow()
	if err != nil {
		return nil, fmt.Errorf("创建剪贴板窗口失败: %w", err)
	}
	c.win = win

	// 逐个取原子。CLIPBOARD / UTF8_STRING / TARGETS / TIMESTAMP / INCR 等都不是
	// X 预定义原子，必须由客户端主动 intern。
	names := []struct {
		name string
		dst  *xproto.Atom
	}{
		{"CLIPBOARD", &c.aClipboard},
		{"UTF8_STRING", &c.aUTF8},
		{"TEXT", &c.aText},
		{"TARGETS", &c.aTargets},
		{"TIMESTAMP", &c.aTimestamp},
		{"INCR", &c.aIncr},
		{propName, &c.aProp},
		{"text/uri-list", &c.aURIList},
		{"x-special/gnome-copied-files", &c.aGNOMEFiles},
	}
	for _, n := range names {
		a, err := b.InternAtom(n.name)
		if err != nil {
			return nil, fmt.Errorf("取原子 %s 失败: %w", n.name, err)
		}
		*n.dst = a
	}
	// PRIMARY 与 STRING 是 X 预定义原子，无需 intern。
	c.aPrimary = xproto.AtomPrimary
	c.aString = xproto.AtomString

	go c.dispatch()
	return c, nil
}

// Dead 报告底层连接是否已断开。连接断开后选区所有权即失效，调用方应重新 Dial。
func (c *Client) Dead() bool {
	select {
	case <-c.deadCh:
		return true
	default:
		return false
	}
}

// Read 读取剪贴板文本。mime 为 "text/plain" 或 "text/uri-list"。
//
// 依次尝试 CLIPBOARD 与 PRIMARY 两个选区（Linux 惯例：鼠标选中即进 PRIMARY，
// 从终端里拖选出来的文本往往只在那儿）；某个选区返回空即继续尝试下一个。
// 全部为空返回 ("", nil) —— 表示「剪贴板里确实没有内容」，不是错误。
func (c *Client) Read(mime string) (string, error) {
	targets, err := c.targetsFor(mime)
	if err != nil {
		return "", err
	}
	sels := []xproto.Atom{c.aClipboard, c.aPrimary}
	for _, sel := range sels {
		for _, tgt := range targets {
			s, err := c.convert(sel, tgt)
			if err != nil {
				return "", err
			}
			if s != "" {
				return s, nil
			}
		}
	}
	return "", nil
}

// Write 把 text 写入 CLIPBOARD 选区，并开始对外提供数据（直到被别的程序抢走所有权）。
//
// 同时提供 UTF8_STRING / TEXT / STRING 三个 target：现代工具包要 UTF8_STRING，
// 少数老程序只认 STRING/TEXT。三者给的都是同一份 UTF-8 字节（纯 ASCII 时完全等价），
// 这也是 xclip 的做法。
func (c *Client) Write(text string) error {
	data := []byte(text)
	return c.offer(map[xproto.Atom][]byte{
		c.aUTF8:   data,
		c.aText:   data,
		c.aString: data,
	})
}

// targetsFor 把 MIME 映射为需要依次尝试的 X11 target 原子。
func (c *Client) targetsFor(mime string) ([]xproto.Atom, error) {
	switch mime {
	case "text/plain", "":
		return []xproto.Atom{c.aUTF8, c.aText, c.aString}, nil
	case "text/uri-list":
		// 不同文件管理器写法不一：GNOME「文件」用带 copy/cut 首行的私有类型，
		// 其余（KDE、Thunar 等）用标准 uri-list。
		return []xproto.Atom{c.aURIList, c.aGNOMEFiles}, nil
	default:
		return nil, fmt.Errorf("不支持从 X11 剪贴板读取 %q", mime)
	}
}

// offer 声明选区所有权并登记可提供的数据。
func (c *Client) offer(offered map[xproto.Atom][]byte) error {
	// 去掉占位项：TARGETS 只应列出真正有数据的 target，否则请求方可能取到空值。
	clean := make(map[xproto.Atom][]byte, len(offered))
	for k, v := range offered {
		if v != nil {
			clean[k] = v
		}
	}
	c.serveMu.Lock()
	c.offered = clean
	c.serving = nil
	c.serveMu.Unlock()

	if err := c.b.SetSelectionOwner(c.aClipboard, c.win); err != nil {
		return err
	}
	// 复核所有权：若被其他程序（剪贴板管理器）立刻抢走，应当明确报错而不是假装成功。
	owner, err := c.b.GetSelectionOwner(c.aClipboard)
	if err != nil {
		return err
	}
	if owner != c.win {
		return errors.New("X11 剪贴板所有权被其他程序抢占")
	}
	return nil
}

// convert 向当前 owner 请求一次转换并返回结果。
func (c *Client) convert(sel, target xproto.Atom) (string, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	c.drain()

	if err := c.b.ConvertSelection(sel, target, c.aProp, c.win); err != nil {
		return "", err
	}
	timer := time.NewTimer(readTimeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-c.notifyCh:
			if ev.Selection != sel || ev.Target != target {
				continue // 不是本次请求的通知（例如上一次的迟到事件）
			}
			if ev.Property == xproto.AtomNone {
				return "", nil // owner 拒绝该 target 或没有选区
			}
			return c.readProperty()
		case <-timer.C:
			return "", errors.New("读取 X11 剪贴板超时")
		case <-c.deadCh:
			return "", errors.New("X11 连接已断开")
		}
	}
}

// readProperty 把我们窗口上的属性读出来（读后即删）。
func (c *Client) readProperty() (string, error) {
	// 单次 ChangeProperty 能写入的数据不超过 MaxRequestBytes，因此这里一次就能读完；
	// 仍保留循环是为了防御 owner 分多次追加属性的写法。
	units := uint32(c.b.MaxRequestBytes() / 4)
	var buf []byte
	var off uint32
	for i := 0; i < 16; i++ {
		format, typ, after, val, err := c.b.GetProperty(true, c.win, c.aProp, off, units)
		if err != nil {
			return "", err
		}
		if typ == xproto.AtomNone {
			return "", nil // 属性在读之前就被删掉了
		}
		if typ == c.aIncr {
			return c.readINCR()
		}
		if format != 8 {
			return "", fmt.Errorf("X11 剪贴板返回了非 8bit 数据（format=%d），暂不支持", format)
		}
		buf = append(buf, val...)
		if after == 0 || len(buf) >= maxClipBytes {
			break
		}
		// 续读：X 的偏移以 4 字节为单位；属性内容由单个请求写入，长度不保证 4 字节
		// 对齐时下面这个取整偏移可能重复读到尾部几个字节，故仅在 after>0（实际不会
		// 发生）时才走这条路，且用 4 字节对齐的近似偏移继续。
		next := (uint32(len(buf)) / 4) * 4
		if next <= off {
			break // 无法推进，避免死循环
		}
		off = next
	}
	return string(buf), nil
}

// readINCR 处理 INCR 传输：owner 每收到一次「属性已删除」就写下一块，读到零长度结束。
func (c *Client) readINCR() (string, error) {
	units := uint32(c.b.MaxRequestBytes() / 4)
	var buf []byte
	for len(buf) < maxClipBytes {
		timer := time.NewTimer(incrChunkTimeout)
		select {
		case ev := <-c.propCh:
			timer.Stop()
			if ev.Atom != c.aProp {
				continue
			}
		case <-timer.C:
			return "", errors.New("读取 X11 剪贴板分块数据超时")
		case <-c.deadCh:
			timer.Stop()
			return "", errors.New("X11 连接已断开")
		}
		format, typ, _, val, err := c.b.GetProperty(true, c.win, c.aProp, 0, units)
		if err != nil {
			return "", err
		}
		if typ == xproto.AtomNone || len(val) == 0 {
			break // 零长度属性 = owner 宣告结束
		}
		if format != 8 {
			return "", fmt.Errorf("X11 剪贴板分块数据格式异常（format=%d）", format)
		}
		buf = append(buf, val...)
	}
	return string(buf), nil
}

// drain 清空上一次读取残留的通知事件，避免串味。
func (c *Client) drain() {
	for {
		select {
		case <-c.notifyCh:
			continue
		case <-c.propCh:
			continue
		default:
			return
		}
	}
}

// dispatch 独占消费事件流并分发：事件读取不可并发，因此固定由一个 goroutine 负责。
// 向等待方转发一律用非阻塞发送 —— 分发器一旦被卡住，选区服务（别人来取数据）也会停。
func (c *Client) dispatch() {
	defer close(c.deadCh)
	for {
		ev, err := c.b.WaitForEvent()
		if err != nil || ev == nil {
			logDebug("x11clip: 事件流结束: %v", err)
			return
		}
		switch e := ev.(type) {
		case xproto.SelectionNotifyEvent:
			c.trySendNotify(e)
		case xproto.PropertyNotifyEvent:
			c.onProperty(e)
		case xproto.SelectionRequestEvent:
			c.serve(e)
		case xproto.SelectionClearEvent:
			if e.Selection == c.aClipboard {
				// 所有权被其他程序拿走（例如用户复制了别的内容），清掉本地缓存。
				c.serveMu.Lock()
				c.offered, c.serving = nil, nil
				c.serveMu.Unlock()
				logDebug("x11clip: 选区所有权已转移")
			}
		}
	}
}

func (c *Client) trySendNotify(ev xproto.SelectionNotifyEvent) {
	select {
	case c.notifyCh <- ev:
	default:
	}
}

func (c *Client) trySendProp(ev xproto.PropertyNotifyEvent) {
	select {
	case c.propCh <- ev:
	default:
	}
}

// onProperty 处理属性变化：INCR 发送过程中，请求方每删一次属性我们补发下一块。
func (c *Client) onProperty(ev xproto.PropertyNotifyEvent) {
	c.serveMu.Lock()
	s := c.serving
	c.serveMu.Unlock()
	if s != nil && ev.Atom == s.prop && ev.State == xproto.PropertyDelete {
		c.nextChunk(s)
		return
	}
	c.trySendProp(ev)
}

// serve 应答别人的取数请求（SelectionRequest）：把数据写到请求方窗口的属性上，
// 再回一个 SelectionNotify。无论成功失败都必须回，否则请求方会一直等。
func (c *Client) serve(ev xproto.SelectionRequestEvent) {
	// ICCCM：请求方未指定属性名（Property=None）时应由我们用 target 名作为属性名。
	prop := ev.Property
	if prop == xproto.AtomNone {
		prop = ev.Target
	}

	c.serveMu.Lock()
	data, ok := c.offered[ev.Target]
	targets := make([]xproto.Atom, 0, len(c.offered)+2)
	for t := range c.offered {
		targets = append(targets, t)
	}
	c.serveMu.Unlock()

	switch {
	case ev.Target == c.aTargets:
		// TARGETS 必须包含 TARGETS 与 TIMESTAMP 自身，否则部分程序会直接放弃。
		all := append([]xproto.Atom{c.aTargets, c.aTimestamp}, targets...)
		if err := c.b.ChangeProperty(xproto.PropModeReplace, ev.Requestor, prop,
			xproto.AtomAtom, 32, atomsToBytes(all)); err != nil {
			c.reply(ev, xproto.AtomNone)
			return
		}
	case ok && len(data) > 0:
		if len(data) > c.b.MaxRequestBytes() {
			if !c.startINCR(ev, prop, data) {
				c.reply(ev, xproto.AtomNone)
				return
			}
			break // INCR：数据由后续的属性删除通知驱动分块补发
		}
		if err := c.b.ChangeProperty(xproto.PropModeReplace, ev.Requestor, prop,
			ev.Target, 8, data); err != nil {
			c.reply(ev, xproto.AtomNone)
			return
		}
	default:
		c.reply(ev, xproto.AtomNone) // 不支持的 target
		return
	}
	c.reply(ev, prop)
}

// reply 回 SelectionNotify。Property 为 AtomNone 表示本次请求失败。
func (c *Client) reply(ev xproto.SelectionRequestEvent, prop xproto.Atom) {
	ne := xproto.SelectionNotifyEvent{
		Time:      ev.Time,
		Requestor: ev.Requestor,
		Selection: ev.Selection,
		Target:    ev.Target,
		Property:  prop,
	}
	if err := c.b.SendEvent(ev.Requestor, ne.Bytes()); err != nil {
		logDebug("x11clip: 回 SelectionNotify 失败: %v", err)
	}
}

// startINCR 声明分块传输：先把属性设为 INCR 并写入总长度，随后由请求方删除属性的
// 动作驱动 nextChunk 逐块补发。
func (c *Client) startINCR(ev xproto.SelectionRequestEvent, prop xproto.Atom, data []byte) bool {
	if err := c.b.ChangeProperty(xproto.PropModeReplace, ev.Requestor, prop,
		c.aIncr, 32, u32Bytes(uint32(len(data)))); err != nil {
		logDebug("x11clip: INCR 声明失败: %v", err)
		return false
	}
	// 请求方会在**自己的窗口**上删除该属性；X 允许多个客户端对同一窗口各自订阅事件，
	// 因此这里订阅它的 PropertyChange 不会影响请求方自身。
	if err := c.b.WatchProperty(ev.Requestor); err != nil {
		logDebug("x11clip: 订阅请求方窗口属性变化失败: %v", err)
		return false
	}
	c.serveMu.Lock()
	c.serving = &incrServe{req: ev.Requestor, prop: prop, typ: ev.Target, data: data}
	c.serveMu.Unlock()
	return true
}

// nextChunk 发送下一块数据；发完写一个零长度属性表示结束。
func (c *Client) nextChunk(s *incrServe) {
	end := s.off + c.b.MaxRequestBytes()
	if end > len(s.data) {
		end = len(s.data)
	}
	chunk := s.data[s.off:end]
	s.off = end

	if len(chunk) == 0 {
		// 零长度 = 传输结束（ICCCM 约定）。
		if err := c.b.ChangeProperty(xproto.PropModeReplace, s.req, s.prop, s.typ, 8, nil); err != nil {
			logDebug("x11clip: INCR 结束标记写入失败: %v", err)
		}
		c.serveMu.Lock()
		c.serving = nil
		c.serveMu.Unlock()
		return
	}
	if err := c.b.ChangeProperty(xproto.PropModeReplace, s.req, s.prop, s.typ, 8, chunk); err != nil {
		logDebug("x11clip: INCR 分块写入失败: %v", err)
		c.serveMu.Lock()
		c.serving = nil
		c.serveMu.Unlock()
	}
}

// atomsToBytes 把原子列表编码为 32bit 属性数据（与 xgb 自身的线上编码一致，小端）。
func atomsToBytes(atoms []xproto.Atom) []byte {
	b := make([]byte, 4*len(atoms))
	for i, a := range atoms {
		xgb.Put32(b[i*4:], uint32(a))
	}
	return b
}

func u32Bytes(v uint32) []byte {
	b := make([]byte, 4)
	xgb.Put32(b, v)
	return b
}
