// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package transport 传输层抽象（RustDesk 协议栈的“网络”层）。
//
// Link 是到对端（经 hbbr 中继或直接 P2P）的字节管道。本期提供 TCP 实现
// （默认可用，且中继模型天然基于 TCP）；QUIC / KCP 作为下期可插拔实现，
// 满足同一 Link 接口即可无缝替换。
package transport

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"time"
)

// Link 一条到对端的双向字节通道。
type Link interface {
	net.Conn
}

// Listener 可插拔监听接口：TCP/QUIC/KCP 都实现它，relay 据此接受任意传输的入连。
type Listener interface {
	Accept(ctx context.Context) (Link, error)
	Addr() net.Addr
	Close() error
}

// tcpListener 把标准 net.Listener 适配成 transport.Listener。
type tcpListener struct{ ln net.Listener }

func (t *tcpListener) Accept(_ context.Context) (Link, error) {
	c, err := t.ln.Accept()
	if err != nil {
		return nil, err
	}
	return &tcpLink{conn: c}, nil
}
func (t *tcpListener) Addr() net.Addr { return t.ln.Addr() }
func (t *tcpListener) Close() error   { return t.ln.Close() }

// NewTCPListener 用标准 net.Listener 构造 transport.Listener（供 relay 复用）。
func NewTCPListener(ln net.Listener) Listener { return &tcpListener{ln: ln} }

type tcpLink struct{ conn net.Conn }

func (l *tcpLink) Read(b []byte) (int, error)         { return l.conn.Read(b) }
func (l *tcpLink) Write(b []byte) (int, error)        { return l.conn.Write(b) }
func (l *tcpLink) Close() error                       { return l.conn.Close() }
func (l *tcpLink) LocalAddr() net.Addr                { return l.conn.LocalAddr() }
func (l *tcpLink) RemoteAddr() net.Addr               { return l.conn.RemoteAddr() }
func (l *tcpLink) SetDeadline(t time.Time) error      { return l.conn.SetDeadline(t) }
func (l *tcpLink) SetReadDeadline(t time.Time) error  { return l.conn.SetReadDeadline(t) }
func (l *tcpLink) SetWriteDeadline(t time.Time) error { return l.conn.SetWriteDeadline(t) }

// DialTCP 建立一条到 addr 的 TCP Link（作为中继/对端链路）。
func DialTCP(ctx context.Context, addr string) (Link, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &tcpLink{conn: c}, nil
}

// WriteFrame 写入“4 字节大端长度 + 负载”的一帧（解决 TCP 无消息边界问题）。
func WriteFrame(c net.Conn, data []byte) error {
	hdr := make([]byte, 4)
	binary.BigEndian.PutUint32(hdr, uint32(len(data)))
	if _, err := c.Write(hdr); err != nil {
		return err
	}
	_, err := c.Write(data)
	return err
}

// ReadFrame 读取一帧完整负载（先读 4 字节长度，再精确读取对应字节数）。
func ReadFrame(c net.Conn) ([]byte, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr)
	if n > 64<<20 { // 防御超大帧
		return nil, io.ErrShortBuffer
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
