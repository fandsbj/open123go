// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

// 内置 STUN 服务端（极简、纯 Go、零 CGO）。
//
// 为什么自己实现而不是用 coturn：
//   - coturn（C 实现）同时提供 STUN + TURN；TURN 是「打不通时真正中转流量」，
//     而我们的中转已由 hbbr 中继承担，TURN 纯属重复建设。
//   - 远程协助打洞只需要 STUN 的「Binding」能力——向客户端回显其 UDP 源地址
//     （NAT 公网映射），协议极简（RFC 5389），服务端比客户端还简单：不超时、
//     不重发、不存状态，每个请求独立处理。
//   - 本项目 p2p 包已手写 STUN 客户端（internal/rdcli/p2p/stun.go），报文格式门儿清，
//     复用同一套常量即可，无需引入任何第三方依赖。
//
// 安全边界：STUN 不搬运任何媒体/画面流量，反射地址只是「你在公网上的样子」，
// 不含任何机密；且本实现不实现 TURN，不会成为流量中转出口。

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"log"
	"net"
)

// STUN 报文常量（与 RFC 5389 及 p2p/stun.go 客户端保持一致）。
const (
	stunTypeBindingRequest = 0x0001
	stunTypeBindingSuccess = 0x0101
	stunMagicCookie        = 0x2112A442
	stunAttrXorMappedAddr  = 0x0020
	stunAttrMappedAddr     = 0x0001
	stunAttrFingerprint    = 0x8028
)

// stunServer 仅处理 Binding 的极简 STUN 服务端。
type stunServer struct {
	addr   string
	conn   *net.UDPConn
	logger *log.Logger
}

// newSTUNServer 构造服务端；logger 为 nil 时回落标准 log（服务模式下已被重定向到系统日志）。
func newSTUNServer(addr string, l *log.Logger) *stunServer {
	if l == nil {
		l = log.Default()
	}
	return &stunServer{addr: addr, logger: l}
}

// Start 解析并监听 UDP；失败返回错误（由调用方决定是否致命）。
func (s *stunServer) Start(ctx context.Context) error {
	a, err := net.ResolveUDPAddr("udp", s.addr)
	if err != nil {
		return err
	}
	c, err := net.ListenUDP("udp", a)
	if err != nil {
		return err
	}
	s.conn = c
	s.logger.Printf("[stun] 内置 STUN 服务已启动: %s（仅 Binding，不打流量；免 coturn）", c.LocalAddr())
	go s.serve(ctx)
	return nil
}

// serve 循环读取 Binding 请求并回显源地址；ctx 取消或连接关闭时退出。
func (s *stunServer) serve(ctx context.Context) {
	buf := make([]byte, 1500)
	for {
		n, raddr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 非关闭错误：先看 ctx 是否已取消（避免阻塞在 ReadFromUDP 上无法退出）。
			select {
			case <-ctx.Done():
				return
			default:
			}
			s.logger.Printf("[stun] 读取错误: %v", err)
			continue
		}
		resp := buildSTUNBindingResponse(buf[:n], raddr)
		if resp == nil {
			continue // 非 Binding 请求或非法报文，忽略
		}
		if _, err := s.conn.WriteToUDP(resp, raddr); err != nil {
			s.logger.Printf("[stun] 写回错误: %v", err)
		}
	}
}

// Stop 关闭监听（Stop 已先取消 ctx，这里 double-close 安全）。
func (s *stunServer) Stop() error {
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// stunAttr 把属性类型与体封装成「类型(2)+长度(2)+体」三段。
func stunAttr(typ uint16, body []byte) []byte {
	b := make([]byte, 4+len(body))
	binary.BigEndian.PutUint16(b[0:2], typ)
	binary.BigEndian.PutUint16(b[2:4], uint16(len(body)))
	copy(b[4:], body)
	return b
}

// xorAddr 计算 XOR-MAPPED-ADDRESS 的地址体：端口异或魔法 cookie 高 16 位；
// IPv4 地址异或魔法 cookie 前 4 字节，IPv6 异或「魔法 cookie(4)+事务ID(12)」共 16 字节。
func xorAddr(ip net.IP, transID []byte) []byte {
	key := make([]byte, 16)
	binary.BigEndian.PutUint32(key[0:4], stunMagicCookie)
	copy(key[4:16], transID)
	out := make([]byte, len(ip))
	for i := range ip {
		out[i] = ip[i] ^ key[i]
	}
	return out
}

// buildSTUNBindingResponse 解析 Binding 请求并构造成功响应。
// 反射地址取自 UDP 报文源地址（即 NAT 公网映射）。非 Binding 请求或非法报文返回 nil。
func buildSTUNBindingResponse(req []byte, raddr *net.UDPAddr) []byte {
	if len(req) < 20 {
		return nil
	}
	if binary.BigEndian.Uint16(req[0:2]) != stunTypeBindingRequest {
		return nil
	}
	if binary.BigEndian.Uint32(req[4:8]) != stunMagicCookie {
		return nil
	}
	transID := req[8:20]

	ip := raddr.IP
	var xorBody, mappedBody []byte
	if v4 := ip.To4(); v4 != nil {
		mappedBody = make([]byte, 8)
		mappedBody[1] = 1 // family IPv4
		binary.BigEndian.PutUint16(mappedBody[2:4], uint16(raddr.Port))
		copy(mappedBody[4:8], v4)

		xorBody = make([]byte, 8)
		xorBody[1] = 1
		binary.BigEndian.PutUint16(xorBody[2:4], uint16(raddr.Port)^uint16(stunMagicCookie>>16))
		copy(xorBody[4:8], xorAddr(v4, transID))
	} else {
		v6 := ip.To16()
		mappedBody = make([]byte, 20)
		mappedBody[1] = 2 // family IPv6
		binary.BigEndian.PutUint16(mappedBody[2:4], uint16(raddr.Port))
		copy(mappedBody[4:20], v6)

		xorBody = make([]byte, 20)
		xorBody[1] = 2
		binary.BigEndian.PutUint16(xorBody[2:4], uint16(raddr.Port)^uint16(stunMagicCookie>>16))
		copy(xorBody[4:20], xorAddr(v6, transID))
	}

	attrs := append(stunAttr(stunAttrXorMappedAddr, xorBody), stunAttr(stunAttrMappedAddr, mappedBody)...)

	// 先算不含指纹的载体，用于 Fingerprint 的 CRC32 输入。
	crcBase := make([]byte, 20+len(attrs))
	binary.BigEndian.PutUint16(crcBase[0:2], stunTypeBindingSuccess)
	binary.BigEndian.PutUint16(crcBase[2:4], uint16(len(attrs)))
	binary.BigEndian.PutUint32(crcBase[4:8], stunMagicCookie)
	copy(crcBase[8:20], transID)
	copy(crcBase[20:], attrs)
	crc := crc32.ChecksumIEEE(crcBase) ^ 0x5354554e
	fp := make([]byte, 4)
	binary.BigEndian.PutUint32(fp, crc)
	attrs = append(attrs, stunAttr(stunAttrFingerprint, fp)...)

	out := make([]byte, 20+len(attrs))
	binary.BigEndian.PutUint16(out[0:2], stunTypeBindingSuccess)
	binary.BigEndian.PutUint16(out[2:4], uint16(len(attrs)))
	binary.BigEndian.PutUint32(out[4:8], stunMagicCookie)
	copy(out[8:20], transID)
	copy(out[20:], attrs)
	return out
}
