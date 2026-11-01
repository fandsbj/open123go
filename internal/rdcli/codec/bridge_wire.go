// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

// 编码桥（Go ↔ 浏览器 WebCodecs）的消息类型与二进制帧头。
//
// 之所以要这一层：H.264/H.265/VP9 的编码器在纯 Go 零 CGO 下没有可用实现
// （自己写一个合格甚至只是"能用"的 H.265 编码器都不现实），但
// **123go 的界面本身就是浏览器**（Windows WebView2 / macOS WKWebView / Linux WebKit），
// 浏览器自带 WebCodecs，且在多数机器上走平台硬件编码器。
// 于是把"编码"这件重活交给本机的浏览器页面做，Go 只负责搬运字节——
// 既不破坏零 CGO 约束，也真的拿到了硬件编码与成熟的实现。
//
// 通道形态：一条 WebSocket，上行送原始 RGBA，下行回收编码后的 chunk。
// 本机回环，延迟与拷贝成本都在可接受范围（见 docs 中的实测说明）。
const (
	// BridgeText / BridgeBinary WebSocket 消息类型（与 gorilla/websocket 取值一致，
	// 这里刻意不引入 gorilla 依赖，只复用数值）。
	BridgeText   = 1
	BridgeBinary = 2

	// bridgeHdrLen 上行（Go → 页面）原始帧头长度。
	// [0:4] seq u32 | [4:8] width u32 | [8:12] height u32 | [12:16] stride u32
	// [16]  key   u8 | [17:20] 保留 | [20:24] 像素字节数 u32
	bridgeHdrLen = 24
	// bridgeChunkHdrLen 下行（页面 → Go）chunk 头长度。
	// [0:4] seq u32 | [4] key u8 | [5:8] 保留
	bridgeChunkHdrLen = 8
)

// bridgeOut 上行控制消息（Go → 页面）。
type bridgeOut struct {
	Type   string `json:"type"` // open | bitrate | keyframe | close
	Codec  string `json:"codec,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	FPS    int    `json:"fps,omitempty"`
	Kbps   int    `json:"kbps,omitempty"`
}

// bridgeIn 下行消息（页面 → Go）。Desc 为 base64 的 avcC/hvcC。
type bridgeIn struct {
	Type     string   `json:"type"` // hello | opened | error | chunk-info
	Codecs   []string `json:"codecs,omitempty"`
	Desc     string   `json:"desc,omitempty"`
	Hardware bool     `json:"hardware,omitempty"`
	Msg      string   `json:"msg,omitempty"`
}
