// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// makeBindingRequest 构造一个合法的 STUN Binding 请求（无额外属性，事务 ID 用固定值便于断言）。
func makeBindingRequest() []byte {
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:2], stunTypeBindingRequest)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	for i := 8; i < 20; i++ {
		req[i] = byte(i)
	}
	return req
}

// decodeXorMapped 从成功响应中解析 XOR-MAPPED-ADDRESS 并解回原始 IP:Port。
func decodeXorMapped(b, transID []byte) (net.IP, int, bool) {
	if len(b) < 20 {
		return nil, 0, false
	}
	if binary.BigEndian.Uint16(b[0:2]) != stunTypeBindingSuccess {
		return nil, 0, false
	}
	pos := 20
	end := 20 + int(binary.BigEndian.Uint16(b[2:4]))
	if end > len(b) {
		end = len(b)
	}
	for pos+4 <= end {
		typ := binary.BigEndian.Uint16(b[pos : pos+2])
		alen := int(binary.BigEndian.Uint16(b[pos+2 : pos+4]))
		pos += 4
		if pos+alen > end {
			break
		}
		if typ == stunAttrXorMappedAddr {
			attr := b[pos : pos+alen]
			family := attr[1]
			portXor := binary.BigEndian.Uint16(attr[2:4])
			port := int(portXor ^ uint16(stunMagicCookie>>16))
			// 与生成端 xorAddr 一致：key = 魔法cookie(4) + 事务ID(12)
			key := make([]byte, 16)
			binary.BigEndian.PutUint32(key[0:4], stunMagicCookie)
			copy(key[4:16], transID)
			if family == 1 && alen >= 8 {
				ip := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					ip[i] = attr[4+i] ^ key[i]
				}
				return ip, port, true
			} else if family == 2 && alen >= 20 {
				ip := make(net.IP, 16)
				for i := 0; i < 16; i++ {
					ip[i] = attr[4+i] ^ key[i]
				}
				return ip, port, true
			}
		}
		pos += alen
	}
	return nil, 0, false
}

func TestBuildSTUNBindingResponse(t *testing.T) {
	req := makeBindingRequest()
	raddr := &net.UDPAddr{IP: net.ParseIP("203.0.113.7"), Port: 5000}
	resp := buildSTUNBindingResponse(req, raddr)
	if resp == nil {
		t.Fatal("期望非空响应")
	}
	if binary.BigEndian.Uint16(resp[0:2]) != stunTypeBindingSuccess {
		t.Fatalf("期望成功响应类型 0x0101，实际 0x%04x", binary.BigEndian.Uint16(resp[0:2]))
	}
	if binary.BigEndian.Uint32(resp[4:8]) != stunMagicCookie {
		t.Fatal("magic cookie 缺失")
	}
	ip, port, ok := decodeXorMapped(resp, req[8:20])
	if !ok {
		t.Fatal("未找到 XOR-MAPPED-ADDRESS")
	}
	if !ip.Equal(raddr.IP) {
		t.Fatalf("反射地址 IP 不匹配: 期望 %v 实际 %v", raddr.IP, ip)
	}
	if port != raddr.Port {
		t.Fatalf("反射地址端口不匹配: 期望 %d 实际 %d", raddr.Port, port)
	}
}

func TestBuildSTUNRejectsNonBinding(t *testing.T) {
	req := makeBindingRequest()
	binary.BigEndian.PutUint16(req[0:2], 0x0003) // 非 Binding
	if buildSTUNBindingResponse(req, &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 1}) != nil {
		t.Fatal("非 Binding 请求应返回 nil")
	}
}

func TestBuildSTUNRejectsShort(t *testing.T) {
	if buildSTUNBindingResponse([]byte{1, 2, 3}, &net.UDPAddr{}) != nil {
		t.Fatal("过短报文应返回 nil")
	}
}

func TestSTUNServerIntegration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newSTUNServer("127.0.0.1:0", nil)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	udpAddr := srv.conn.LocalAddr().(*net.UDPAddr)

	client, err := net.DialUDP("udp", nil, udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	req := makeBindingRequest()
	if _, err := client.Write(req); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 1500)
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := client.Read(buf)
	if err != nil {
		t.Fatal(err)
	}

	ip, port, ok := decodeXorMapped(buf[:n], req[8:20])
	if !ok {
		t.Fatal("集成测试未解析出反射地址")
	}
	// 反射地址应等于客户端的本地地址（loopback + 客户端临时端口）。
	local := client.LocalAddr().(*net.UDPAddr)
	if !ip.Equal(local.IP) || port != local.Port {
		t.Fatalf("反射地址 %v:%d 与客户端本地 %v:%d 不一致", ip, port, local.IP, local.Port)
	}
}
