// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package transport

import (
	"context"
	"net"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

// kcpLink 只是 *kcp.UDPSession（已是 net.Conn），此处用别名满足 Link 接口。
type kcpLink = *kcp.UDPSession

// kcpListener 在 Accept 时把每条会话切到流模式（字节流语义，配合 WriteFrame/ReadFrame）。
type kcpListener struct {
	l *kcp.Listener
}

// Accept 返回一条 KCP 会话（已设为流模式）。
func (k *kcpListener) Accept(_ context.Context) (Link, error) {
	c, err := k.l.Accept()
	if err != nil {
		return nil, err
	}
	if u, ok := c.(*kcp.UDPSession); ok {
		u.SetStreamMode(true) // 关闭消息边界，按字节流处理（分帧由上层负责）
		u.SetNoDelay(1, 20, 2, 1)
		u.SetWindowSize(1024, 1024)
	}
	return kcpLink(c.(kcpLink)), nil
}

// Addr 返回监听地址。
func (k *kcpListener) Addr() net.Addr { return k.l.Addr() }

// Close 关闭监听器。
func (k *kcpListener) Close() error { return k.l.Close() }

// ListenKCP 在 addr 上启动 KCP 监听。key 为对称加密口令（Salsa20）；传 nil 用空口令。
func ListenKCP(addr string, key []byte) (*kcpListener, error) {
	block, err := kcp.NewSalsa20BlockCrypt(key)
	if err != nil {
		return nil, err
	}
	l, err := kcp.ListenWithOptions(addr, block, 0, 0)
	if err != nil {
		return nil, err
	}
	return &kcpListener{l: l}, nil
}

// DialKCP 拨号到 KCP 服务端，返回已设为流模式的会话。
func DialKCP(ctx context.Context, addr string, key []byte) (Link, error) {
	block, err := kcp.NewSalsa20BlockCrypt(key)
	if err != nil {
		return nil, err
	}
	sess, err := kcp.DialWithOptions(addr, block, 0, 0)
	if err != nil {
		return nil, err
	}
	sess.SetStreamMode(true)
	sess.SetNoDelay(1, 20, 2, 1)
	sess.SetWindowSize(1024, 1024)
	return kcpLink(sess), nil
}

// WaitReady 给 KCP/QUIC 握手一点时间（测试用）。
func WaitReady(_ time.Duration) {}
