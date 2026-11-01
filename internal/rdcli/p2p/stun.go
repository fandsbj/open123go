// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package p2p 实现 RustDesk 线风格的 P2P 直连：STUN 反射地址发现 + UDP 打洞。
//
// 设计：受助机/操作员各自经 STUN 拿到“反射地址”（NAT 公网映射），再经信令(hbbs)
// 交换彼此的候选地址，互相发送预测性 UDP 包打开 NAT，随后建立直连 Link。
// 打洞失败（对称型 NAT 等）时自动回退中继(hbbr)。
package p2p

import (
	"encoding/binary"
	"fmt"
	"net"
	"time"
)

const (
	stunMagic       uint32 = 0x2112A442
	attrXorMapped   uint16 = 0x0020
	attrMapped      uint16 = 0x0001
	typeBindingReq  uint16 = 0x0001
	typeBindingResp uint16 = 0x0101
)

// BuildBindingRequest 构造一个 STUN Binding 请求（无属性），返回完整 UDP 报文。
func BuildBindingRequest(tid [12]byte) []byte {
	msg := make([]byte, 20)
	binary.BigEndian.PutUint16(msg[0:], typeBindingReq)
	binary.BigEndian.PutUint16(msg[2:], 0) // length
	binary.BigEndian.PutUint32(msg[4:], stunMagic)
	copy(msg[8:], tid[:])
	return msg
}

// ParseResponse 解析 STUN 响应，提取 XOR-MAPPED-ADDRESS（优先）/MAPPED-ADDRESS。
// 返回反射得到的 UDP 地址（即 NAT 公网映射地址）。
func ParseResponse(data []byte) (net.UDPAddr, error) {
	if len(data) < 20 {
		return net.UDPAddr{}, fmt.Errorf("STUN 响应过短")
	}
	msgType := binary.BigEndian.Uint16(data[0:])
	length := binary.BigEndian.Uint16(data[2:])
	magic := binary.BigEndian.Uint32(data[4:])
	if magic != stunMagic {
		return net.UDPAddr{}, fmt.Errorf("STUN magic cookie 不匹配")
	}
	if msgType != typeBindingResp {
		return net.UDPAddr{}, fmt.Errorf("非 Binding 成功响应: 0x%04x", msgType)
	}
	body := data[20:]
	if int(length) > len(body) {
		return net.UDPAddr{}, fmt.Errorf("STUN 长度字段越界")
	}
	body = body[:length]
	var xorIP net.IP
	var xorPort int
	for len(body) >= 4 {
		atype := binary.BigEndian.Uint16(body[0:])
		alen := int(binary.BigEndian.Uint16(body[2:]))
		aval := body[4:]
		if alen > len(aval) {
			break
		}
		if atype == attrXorMapped || atype == attrMapped {
			if alen < 8 {
				return net.UDPAddr{}, fmt.Errorf("地址属性长度不足")
			}
			family := aval[1]
			rawPort := binary.BigEndian.Uint16(aval[2:])
			if atype == attrXorMapped {
				rawPort ^= uint16(stunMagic >> 16)
			}
			xorPort = int(rawPort)
			switch family {
			case 0x01: // IPv4
				if atype == attrXorMapped {
					ip := make(net.IP, 4)
					for i := 0; i < 4; i++ {
						ip[i] = aval[4+i] ^ byte(stunMagic>>(24-8*i))
					}
					xorIP = ip
				} else {
					xorIP = net.IPv4(aval[4], aval[5], aval[6], aval[7])
				}
			case 0x02: // IPv6
				if atype == attrXorMapped {
					ip := make(net.IP, 16)
					mc := make([]byte, 4)
					binary.BigEndian.PutUint32(mc, stunMagic)
					for i := 0; i < 16; i++ {
						ip[i] = aval[4+i] ^ mc[i%4]
					}
					xorIP = ip
				}
			}
			if xorIP != nil {
				return net.UDPAddr{IP: xorIP, Port: xorPort}, nil
			}
		}
		body = body[4+alen:]
	}
	return net.UDPAddr{}, fmt.Errorf("STUN 响应中未找到地址属性")
}

// TrimScheme 去掉 STUN URI 的 scheme 前缀（"stun:" / "stuns:"）。
//
// 用户照着常见写法填 "stun:stun.example.com:3478" 是最自然的，
// 但 net.Dial 不认 scheme，会把它当成主机名而直接解析失败。
// 这里统一剥掉，让 "stun:host:port" 与 "host:port" 都能用。
func TrimScheme(s string) string {
	for _, p := range []string{"stun:", "stuns:", "STUN:"} {
		if len(s) > len(p) && s[:len(p)] == p {
			s = s[len(p):]
			break
		}
	}
	return s
}

// stunGetMapped 是 STUN 反射地址查询的可替换入口（默认 GetMappedAddr）。
//
// 仅作测试接缝用：测试可临时覆盖它注入确定性的反射地址，避免依赖外部 STUN
// 服务器（沙箱/CI 里 STUN 基本不可达，会拖垮打洞预算与测试时长）。生产路径永远
// 走默认实现，不依赖这个变量。
var stunGetMapped = GetMappedAddr

// GetMappedAddr 向 STUN 服务器请求反射地址（UDP）。
func GetMappedAddr(server string, timeout time.Duration) (net.UDPAddr, error) {
	pc, err := net.Dial("udp", TrimScheme(server))
	if err != nil {
		return net.UDPAddr{}, err
	}
	defer pc.Close()
	if timeout > 0 {
		_ = pc.SetDeadline(time.Now().Add(timeout))
	}
	var tid [12]byte
	for i := range tid {
		tid[i] = byte(i*37 + 11)
	}
	if _, err := pc.Write(BuildBindingRequest(tid)); err != nil {
		return net.UDPAddr{}, err
	}
	buf := make([]byte, 1024)
	n, err := pc.Read(buf)
	if err != nil {
		return net.UDPAddr{}, err
	}
	return ParseResponse(buf[:n])
}
