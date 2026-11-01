// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package x11clip

import (
	"errors"
	"fmt"
	"os"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// xgbBackend 是 Backend 的生产实现：通过 github.com/jezek/xgb（纯 Go、零 CGO）
// 直连 X server。本文件只是薄薄一层协议封装，所有判断逻辑都在 client.go 里，
// 因此协议行为可以被假后端完整测试。
type xgbBackend struct {
	conn       *xgb.Conn
	root       xproto.Window
	rootDepth  byte
	rootVisual xproto.Visualid
	maxReq     int // 单次请求可携带的最大字节数
}

// dialXGB 连接 DISPLAY 指向的 X server。
// xgb 会自行处理 MIT-MAGIC-COOKIE-1 认证（读 $XAUTHORITY 或 ~/.Xauthority），
// 因此不需要额外的认证代码。
func dialXGB() (*xgbBackend, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, err
	}
	setup := xproto.Setup(conn)
	if setup == nil {
		conn.Close()
		return nil, errors.New("X server 未返回 setup 信息")
	}
	screen := setup.DefaultScreen(conn)
	if screen == nil {
		conn.Close()
		return nil, errors.New("X server 未返回屏幕信息")
	}
	// MaximumRequestLength 以 4 字节为单位；减去请求头（24 字节）并留些余量。
	maxReq := int(setup.MaximumRequestLength)*4 - 64
	if maxReq < 4096 {
		// 极端偏小的上限也要能传短文本，否则连复制一行命令都会失败。
		maxReq = 4096
	}
	return &xgbBackend{
		conn:       conn,
		root:       screen.Root,
		rootDepth:  screen.RootDepth,
		rootVisual: screen.RootVisual,
		maxReq:     maxReq,
	}, nil
}

func (b *xgbBackend) describe() string {
	return fmt.Sprintf("DISPLAY=%s 单请求上限=%d 字节", os.Getenv("DISPLAY"), b.maxReq)
}

func (b *xgbBackend) InternAtom(name string) (xproto.Atom, error) {
	r, err := xproto.InternAtom(b.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	if r == nil {
		return 0, fmt.Errorf("InternAtom(%s) 无回复", name)
	}
	return r.Atom, nil
}

func (b *xgbBackend) CreateClipboardWindow() (xproto.Window, error) {
	wid, err := xproto.NewWindowId(b.conn)
	if err != nil {
		return 0, err
	}
	// 1×1 且从不 map 的窗口：仅作为选区所有者身份与属性中转，不显示任何东西。
	// 订阅 PropertyChange 是为了 INCR 分块传输时能收到「属性已被对方删除」的通知。
	err = xproto.CreateWindowChecked(b.conn, b.rootDepth, wid, b.root,
		0, 0, 1, 1, 0, xproto.WindowClassInputOutput, b.rootVisual,
		xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange}).Check()
	if err != nil {
		return 0, err
	}
	return wid, nil
}

func (b *xgbBackend) MaxRequestBytes() int { return b.maxReq }

func (b *xgbBackend) SetSelectionOwner(sel xproto.Atom, owner xproto.Window) error {
	return xproto.SetSelectionOwnerChecked(b.conn, owner, sel, xproto.TimeCurrentTime).Check()
}

func (b *xgbBackend) GetSelectionOwner(sel xproto.Atom) (xproto.Window, error) {
	r, err := xproto.GetSelectionOwner(b.conn, sel).Reply()
	if err != nil {
		return 0, err
	}
	if r == nil {
		return 0, errors.New("GetSelectionOwner 无回复")
	}
	return r.Owner, nil
}

func (b *xgbBackend) ConvertSelection(sel, target, prop xproto.Atom, requestor xproto.Window) error {
	return xproto.ConvertSelectionChecked(b.conn, requestor, sel, target, prop, xproto.TimeCurrentTime).Check()
}

func (b *xgbBackend) GetProperty(del bool, win xproto.Window, prop xproto.Atom, offset, length uint32) (byte, xproto.Atom, uint32, []byte, error) {
	r, err := xproto.GetProperty(b.conn, del, win, prop, xproto.AtomAny, offset, length).Reply()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if r == nil {
		return 0, 0, 0, nil, errors.New("GetProperty 无回复")
	}
	return r.Format, r.Type, r.BytesAfter, r.Value, nil
}

func (b *xgbBackend) ChangeProperty(mode byte, win xproto.Window, prop, typ xproto.Atom, format byte, data []byte) error {
	// DataLen 的单位是 format 元素个数：8bit 时为字节数，32bit 时为 4 字节个数。
	n := uint32(len(data))
	if format == 32 {
		n = uint32(len(data) / 4)
	}
	return xproto.ChangePropertyChecked(b.conn, mode, win, prop, typ, format, n, data).Check()
}

func (b *xgbBackend) SendEvent(dest xproto.Window, ev []byte) error {
	return xproto.SendEventChecked(b.conn, false, dest, 0, string(ev)).Check()
}

func (b *xgbBackend) WatchProperty(win xproto.Window) error {
	return xproto.ChangeWindowAttributesChecked(b.conn, win,
		xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange}).Check()
}

func (b *xgbBackend) WaitForEvent() (any, error) {
	ev, err := b.conn.WaitForEvent()
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, errors.New("X11 连接已关闭")
	}
	return ev, nil
}
