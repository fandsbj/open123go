// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package transport

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/quic-go/quic-go"
)

// quicLink 把一条 QUIC 双向流封装成 net.Conn（满足 Link 接口）。
// 读写走流，地址/存活走底层连接；Close 先关流再关连接。
type quicLink struct {
	stream *quic.Stream
	conn   *quic.Conn
}

func (l *quicLink) Read(b []byte) (int, error)  { return l.stream.Read(b) }
func (l *quicLink) Write(b []byte) (int, error) { return l.stream.Write(b) }
func (l *quicLink) Close() error {
	_ = l.stream.Close()
	return l.conn.CloseWithError(0, "")
}
func (l *quicLink) LocalAddr() net.Addr  { return l.conn.LocalAddr() }
func (l *quicLink) RemoteAddr() net.Addr { return l.conn.RemoteAddr() }
func (l *quicLink) SetDeadline(t time.Time) error {
	_ = l.stream.SetReadDeadline(t)
	return l.stream.SetWriteDeadline(t)
}
func (l *quicLink) SetReadDeadline(t time.Time) error  { return l.stream.SetReadDeadline(t) }
func (l *quicLink) SetWriteDeadline(t time.Time) error { return l.stream.SetWriteDeadline(t) }

// QUICListener 接受 QUIC 连接并取出其首个双向流作为 Link。
type QUICListener struct {
	l *quic.Listener
}

// Accept 阻塞直到一个对端连入，返回其首个双向流封装的 Link。
func (q *QUICListener) Accept(ctx context.Context) (Link, error) {
	conn, err := q.l.Accept(ctx)
	if err != nil {
		return nil, err
	}
	// 等待对端（dialer）打开的首个流；QUIC 会缓冲，故此处不会因轻微乱序丢失。
	str, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "no stream")
		return nil, err
	}
	return &quicLink{stream: str, conn: conn}, nil
}

// Addr 返回监听地址。
func (q *QUICListener) Addr() net.Addr { return q.l.Addr() }

// Close 关闭监听器。
func (q *QUICListener) Close() error { return q.l.Close() }

func baseQUICConfig() *quic.Config {
	return &quic.Config{
		KeepAlivePeriod:         25 * time.Second,
		MaxIdleTimeout:          90 * time.Second,
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
	}
}

// ListenQUIC 在 addr 上启动 QUIC 监听（需要 tlsConf 证书；conf 可空）。
func ListenQUIC(addr string, tlsConf *tls.Config, conf *quic.Config) (*QUICListener, error) {
	if tlsConf == nil {
		cert, err := GenerateSelfSigned("rdcli")
		if err != nil {
			return nil, err
		}
		tlsConf = ServerTLS(cert)
	}
	if conf == nil {
		conf = baseQUICConfig()
	}
	l, err := quic.ListenAddr(addr, tlsConf, conf)
	if err != nil {
		return nil, err
	}
	return &QUICListener{l: l}, nil
}

// DialQUIC 拨号到 QUIC 服务端，打开首个双向流作为 Link。
func DialQUIC(ctx context.Context, addr string, tlsConf *tls.Config, conf *quic.Config) (Link, error) {
	if tlsConf == nil {
		tlsConf = ClientTLSInsecure("rdcli")
	}
	if conf == nil {
		conf = baseQUICConfig()
	}
	conn, err := quic.DialAddr(ctx, addr, tlsConf, conf)
	if err != nil {
		return nil, err
	}
	str, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "open stream failed")
		return nil, err
	}
	return &quicLink{stream: str, conn: conn}, nil
}
