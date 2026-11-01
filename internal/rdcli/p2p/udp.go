// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package p2p

import "net"

// CandidateExchange 候选地址交换（由信令 hbbs 实现）：双方各发布自己的候选地址
// 列表（反射地址 + 本地接口地址），并取回对端的候选列表。用于 P2P 打洞前的地址互通。
//
// 注意：本接口只是「交换通道」的契约，真正的打洞逻辑在 dial.go 的 Hole——它负责
// 枚举本机多候选、与对端互换、按"同子网优先"逐候选探测并建 KCP 直连。历史上一度
// 有过单候选的 Establish/Punch 实现，已整体被 Hole 取代并删除，避免有人把它误接回
// 去，退化成"只用一个公网反射地址打洞"而丢掉 NAT 模式虚拟机的局域网直连路径。
type CandidateExchange interface {
	// Publish 发布本端候选地址列表，返回对端候选列表与是否已在场。
	Publish(mine []net.UDPAddr) (peers []net.UDPAddr, ok bool, err error)
}
