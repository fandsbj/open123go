// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package p2p

import (
	"encoding/binary"
	"net"
	"testing"
)

func buildFakeResponse(tid [12]byte, ip net.IP, port int) []byte {
	// XOR-MAPPED-ADDRESS 属性（IPv4）
	portXor := uint16(port) ^ uint16(stunMagic>>16)
	attr := make([]byte, 4+8)
	binary.BigEndian.PutUint16(attr[0:], attrXorMapped)
	binary.BigEndian.PutUint16(attr[2:], 8)
	attr[4] = 0x00
	attr[5] = 0x01
	binary.BigEndian.PutUint16(attr[6:], portXor)
	ip4 := ip.To4()
	for i := 0; i < 4; i++ {
		attr[8+i] = ip4[i] ^ byte(stunMagic>>(24-8*i))
	}
	msg := make([]byte, 20+len(attr))
	binary.BigEndian.PutUint16(msg[0:], typeBindingResp)
	binary.BigEndian.PutUint16(msg[2:], uint16(len(attr)))
	binary.BigEndian.PutUint32(msg[4:], stunMagic)
	copy(msg[8:], tid[:])
	copy(msg[20:], attr)
	return msg
}

func TestParseResponse(t *testing.T) {
	var tid [12]byte
	for i := range tid {
		tid[i] = byte(i + 1)
	}
	resp := buildFakeResponse(tid, net.IPv4(192, 0, 2, 1), 3478)
	got, err := ParseResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	if got.IP.String() != "192.0.2.1" {
		t.Fatalf("IP 解析错误: %s", got.IP)
	}
	if got.Port != 3478 {
		t.Fatalf("Port 解析错误: %d", got.Port)
	}
}

func TestParseResponseRejectsBadMagic(t *testing.T) {
	resp := buildFakeResponse([12]byte{}, net.IPv4(1, 2, 3, 4), 5)
	binary.BigEndian.PutUint32(resp[4:], 0xDEADBEEF) // 破坏 magic
	if _, err := ParseResponse(resp); err == nil {
		t.Fatal("应拒绝非法 magic cookie")
	}
}
