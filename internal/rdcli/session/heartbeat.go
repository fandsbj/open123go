// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"sync/atomic"
	"time"

	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/proto"
)

// 链路心跳与死活判定的时间参数。
//
// 为什么必须有：TCP 中继断开时读会返回错误，天然能感知链路死亡；
// P2P 是 UDP/KCP——对端消失（关窗、断电、NAT 映射老化）后，本端的
// 读永远等不到数据、写永远"成功"（UDP 发出去就完事），**没有任何
// 错误信号**。没有心跳的话，受助机会永远卡在死掉的 P2P 链路上：
// 徽标还显示 P2P、帧往黑洞里发，新操作员只能走中继且等不到配对。
// 心跳参数用变量而非常量：回归测试需要缩短周期加速死链检测。
var (
	// heartbeatEvery 心跳发送周期。
	heartbeatEvery = 3 * time.Second
	// heartbeatTimeout 读侧超时：连续数个周期没收到任何数据即判死。
	// 必须是 heartbeatEvery 的数倍，容忍丢包与调度抖动。
	heartbeatTimeout = 12 * time.Second
)

// heartbeatLoop 周期向当前链路发加密心跳信封。
//
// 写失败刻意忽略：死链上的写不会失败（这正是要心跳的原因），
// 真正的死亡判定在读侧（recvLoop 的读超时统一走 relink）。
// 写侧在旧链路被 relink 关闭后自然解阻塞/报错，丢弃即可。
func heartbeatLoop(ctx context.Context, sess *atomic.Pointer[crypto.Session], from, to string, write func([]byte) error) {
	ticker := time.NewTicker(heartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s := sess.Load()
		if s == nil {
			continue
		}
		pkt, err := sealEnvelope(s, proto.MsgPing, from, to, nil)
		if err != nil {
			continue
		}
		_ = write(pkt)
	}
}

// setReadDeadline 给链路挂读超时（若底层支持）。中继 TCP 与 KCP 会话
// 都实现了 SetReadDeadline；个别包装不支持时静默跳过（退回原行为）。
func setReadDeadline(c interface{}, d time.Duration) {
	if cd, ok := c.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = cd.SetReadDeadline(time.Now().Add(d))
	}
}
