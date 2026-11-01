// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// 配对频控：按「来源 IP」与「机器码」双层限流，防信令端点被海量配对请求打爆
// （猜解会话码 / 暴力枚举机器码 / 单纯 DoS）。
//
// 设计要点：
//   - 滑动窗口计数：只统计「窗口内」的命中，边界不突刺（比固定窗口更严格符合
//     “一分钟不能超过 N 次”的语义）。
//   - 超限即封禁：一旦在窗口内触发上限，该 key 直接封禁 blockFor（IP=5min、
//     机器码=5min），封禁期间所有请求立即拒绝，不再做窗口计数。
//   - 频控独立于鉴权：在 handler 的 checkAuth 之前执行，未带凭据的狂刷同样受限。
//   - 仅作用于「配对类」端点（keyexchange/candidate/pair/session/create），
//     不干扰 /api/health、/api/verify 等存活探测，避免误伤负载均衡探活。
package signal

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// rateLimitEntry 单个 key 的滑动窗口状态。
type rateLimitEntry struct {
	// timestamps 按时间升序保存窗口内的命中时间戳（纳秒）。
	timestamps []int64
	// blockUntil 封禁到期时间戳（纳秒），0 表示未封禁。
	blockUntil int64
}

// rateLimiter 滑动窗口 + 封禁的限流器（单 key 维度）。
//
// 线程安全，可在 HTTP handler 中并发调用。
type rateLimiter struct {
	mu       sync.Mutex
	entries  map[string]*rateLimitEntry
	window   time.Duration // 统计窗口（如 1 分钟 / 1 小时）
	max      int           // 窗口内允许的最大命中数
	blockFor time.Duration // 超限后的封禁时长
}

// newRateLimiter 构造限流器。window=统计窗口、max=窗口内最大次数、blockFor=超限封禁时长。
func newRateLimiter(window time.Duration, max int, blockFor time.Duration) *rateLimiter {
	return &rateLimiter{
		entries:  make(map[string]*rateLimitEntry),
		window:   window,
		max:      max,
		blockFor: blockFor,
	}
}

// allow 判断 key 在 now 时刻是否被允许。
//
// 返回 (allowed, retryAfter)：不被允许时 retryAfter 为还需等待多久封禁才解除。
// 调用方应据此返回 429（或 403）并带 Retry-After。
func (l *rateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	nowNano := now.UnixNano()
	l.mu.Lock()
	defer l.mu.Unlock()

	e, ok := l.entries[key]
	if !ok {
		e = &rateLimitEntry{timestamps: make([]int64, 0, l.max)}
		l.entries[key] = e
	}

	// 封禁期内：直接拒绝，不再做窗口计数。
	if e.blockUntil > nowNano {
		return false, time.Duration(e.blockUntil - nowNano)
	}

	// 清理窗口外的旧时间戳（升序，从头裁剪）。
	cutoff := nowNano - l.window.Nanoseconds()
	i := 0
	for ; i < len(e.timestamps); i++ {
		if e.timestamps[i] >= cutoff {
			break
		}
	}
	if i > 0 {
		e.timestamps = e.timestamps[i:]
	}

	// 窗口内已达上限：封禁 blockFor，本次拒绝。
	//
	// 封禁时**清空窗口计数**，使封禁成为「干净的冷却期」——否则封禁到期后，
	// 若过去 1 小时内的累计命中仍 ≥max，会立即再次封禁，实际被封时间可逼近
	// 整个窗口（文案却说只 5 分钟），形成「越重试越被封」的死循环（fix53）。
	// 清空后，封禁期满即开启一个全新的计数窗口，封禁时长严格等于 blockFor。
	if len(e.timestamps) >= l.max {
		e.timestamps = e.timestamps[:0]
		e.blockUntil = nowNano + l.blockFor.Nanoseconds()
		return false, l.blockFor
	}

	// 计数并放行。
	e.timestamps = append(e.timestamps, nowNano)

	// GC：封禁已过期且无剩余时间戳时回收条目，避免长期无流量后 map 无限增长。
	if e.blockUntil <= nowNano && len(e.timestamps) == 0 {
		delete(l.entries, key)
	}
	return true, 0
}

// clientIP 从请求中提取客户端真实 IP。
//
// 部署在 nginx 等反向代理后时（123go 中继即如此），真实客户端 IP 在
// X-Forwarded-For 的最左（原始客户端）一段；否则回退到 RemoteAddr 的 host 部分。
// 注意：X-Forwarded-For 可被客户端伪造，故 IP 频控是 best-effort 的分层防护，
// 真正的安全边界仍是「机器码+会话 ID 二元组校验 + 中继鉴权凭据」。
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// 可能多层：client, proxy1, proxy2 —— 取首个（最原始）。
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	if xrip := r.Header.Get("X-Real-IP"); xrip != "" {
		return strings.TrimSpace(xrip)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// 已是纯 IP（无端口）。
		return r.RemoteAddr
	}
	return host
}
