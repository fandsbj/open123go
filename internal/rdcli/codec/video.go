// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

import (
	"errors"
	"fmt"
	"sync"
)

// FrameEncoder 面向**整帧**的编码器（H.264 / H.265 / VP9）。
//
// 与 Encoder（JPEG/deflate）的本质区别是"有没有记忆"：
//   - JPEG/deflate 每一块都能独立编解码，所以帧差分可以把脏矩形一块块抽出来单独编码；
//   - 视频编码的 P 帧依赖前面的参考帧，抽一块出来单独压，解出来就是花屏。
//
// 因此走视频编码时发送路径会切换成"整帧送编码器"，帧差分只用来决定
// "这一帧要不要发"（画面完全静止时直接跳过，仍然零带宽）。
type FrameEncoder interface {
	// Format 线上格式号。
	Format() Format
	// Name 编码器名（UI/日志）。
	Name() string
	// Hardware 是否由硬件编码单元完成（WebCodecs 走平台硬编时为 true）。
	Hardware() bool
	// Open 以给定尺寸/帧率/码率打开编码会话，返回解码端需要的描述数据。
	// H.264 返回 avcC、H.265 返回 hvcC；VP9 无描述数据返回 nil。
	Open(w, h, fps, kbps int) ([]byte, error)
	// EncodeFrame 编码一整帧 RGBA（stride 为行字节数）。key 为真时强制关键帧。
	EncodeFrame(rgba []byte, stride int, key bool) ([]byte, error)
	// SetBitrate 调整目标码率（自适应控制器调用）。
	SetBitrate(kbps int)
	// Description 返回最近一次 Open 得到的解码器描述数据。
	Description() []byte
	// Close 释放编码器。
	Close() error
}

// 帧编码器工厂注册表：格式号 → 构造函数。
var (
	feMu      sync.RWMutex
	feBuilder = map[Format]func(BridgeConn) (FrameEncoder, error){}
)

// RegisterFrameEncoder 注册一种视频格式的帧编码器构造方式。
// 注册只表示"本程序支持这种格式"，能否真的编码要在 Open 时才知道
// （取决于运行时浏览器是否提供对应 codec）。
func RegisterFrameEncoder(f Format, build func(BridgeConn) (FrameEncoder, error)) {
	feMu.Lock()
	feBuilder[f] = build
	feMu.Unlock()
}

// HasFrameEncoder 该格式是否有可用的编码器实现。
func HasFrameEncoder(f Format) bool {
	feMu.RLock()
	_, ok := feBuilder[f]
	feMu.RUnlock()
	return ok
}

// NewFrameEncoder 用给定的桥连接构造一个帧编码器。
func NewFrameEncoder(f Format, conn BridgeConn) (FrameEncoder, error) {
	feMu.RLock()
	build, ok := feBuilder[f]
	feMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("codec: 没有格式 %s 的帧编码器实现", f)
	}
	if conn == nil {
		return nil, fmt.Errorf("codec: 帧编码器需要桥连接（BridgeConn）")
	}
	return build(conn)
}

// ErrBridgeClosed 浏览器编码桥已断开（页面关闭/切走/崩溃）。
var ErrBridgeClosed = errors.New("codec: 编码桥已关闭")

// ErrBridgeTimeout 浏览器编码器在预期时间内没有回包。
//
// 典型原因：WebView 页面被隐藏后浏览器把 JS 降频/暂停。
// 上层收到它应当**回退到 JPEG/deflate**，而不是让画面停住。
var ErrBridgeTimeout = errors.New("codec: 编码桥超时未响应")
