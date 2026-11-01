// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"open123go/internal/rdcli/codec"
)

// ---- 浏览器编码桥（WebCodecs）----
//
// H.264 / H.265 / VP9 的编码器在纯 Go 零 CGO 下没有可用实现，
// 但 123go 的界面本身就是浏览器，浏览器自带 WebCodecs 且在多数机器上走硬件编码器。
// 于是让**受助机自己的页面**帮忙编码：Go 把采集到的 RGBA 经本机回环 WebSocket 送过去，
// 页面用 VideoEncoder 压完再把 chunk 送回来，Go 原样转发给操作员。
//
// 这不是权宜之计，而是这条路线上唯一能同时满足"零 CGO + 硬件加速 + 跨平台"的做法。
// 代价是受助机必须开着界面（页面在才有编码器），页面关掉时会自动回退到
// JPEG/deflate——见 session.HostSession.giveUpVideo。

// encBridge 当前登记在册的编码桥（同一时刻只用一个：本机只有一个受助机会话）。
type encBridge struct {
	mu        sync.Mutex
	bridge    *codec.Bridge
	supported map[codec.Format]bool
}

// set 登记一个编码桥。
func (e *encBridge) set(b *codec.Bridge, sup map[codec.Format]bool) {
	e.mu.Lock()
	e.bridge, e.supported = b, sup
	e.mu.Unlock()
}

// clear 只在 b 仍是当前桥时清除（避免旧连接关闭时把新桥误删）。
func (e *encBridge) clear(b *codec.Bridge) {
	e.mu.Lock()
	if e.bridge == b {
		e.bridge, e.supported = nil, nil
	}
	e.mu.Unlock()
}

// get 取当前桥与其支持的编码集合。
func (e *encBridge) get() (*codec.Bridge, map[codec.Format]bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bridge, e.supported
}

// supports 该格式当前是否可用（没有桥一律 false，UI 据此置灰选项）。
func (e *encBridge) supports(f codec.Format) bool {
	_, sup := e.get()
	return sup != nil && sup[f]
}

// availableVideo 当前可用的视频编码集合（能力接口用）。
func (e *encBridge) availableVideo() map[codec.Format]bool {
	_, sup := e.get()
	out := map[codec.Format]bool{}
	for _, f := range []codec.Format{codec.FormatH264, codec.FormatH265, codec.FormatVP9} {
		out[f] = sup != nil && sup[f]
	}
	return out
}

// handleRemoteEncWS GET /api/remote/enc —— 受助机页面连上来登记为编码桥。
//
// 连接建立后页面会主动发一条 hello 报告它支持的编码；这里等一小会儿拿到这份清单，
// 之后就一直挂着连接，直到页面关闭。Go 侧的读写全部由 codec.Bridge 接管，
// 本 handler 只负责生命周期与登记/注销，不再自己去 ReadMessage——
// 两个协程同时读一条 WebSocket 会让消息被随机分走，是这类桥最难查的故障之一。
func (a *App) handleRemoteEncWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	b := codec.NewBridge(conn)
	sup := b.Supported(3 * time.Second)
	a.enc.set(b, sup)
	defer func() {
		a.enc.clear(b)
		_ = b.Close()
	}()

	names := make([]string, 0, len(sup))
	for f, ok := range sup {
		if ok {
			names = append(names, f.String())
		}
	}
	if len(names) == 0 {
		names = append(names, "无")
	}
	log.Printf("[rdcli][enc] 浏览器编码桥已就绪，支持: %v", names)

	// 登记完成后主动告诉页面"能力已可查询"。不推这条的话 UI 只在启动时查一次
	// capabilities，那会儿桥多半还没登记完（探测要几百 ms～3s），而原兜底刷新
	// 又以 encReady（仅会话打开后才为 true）为条件——结果桥明明注册成功，
	// 编码器下拉却一直显示「本机不可用」。
	_ = b.NotifyReady(names)

	<-b.Done()
	log.Printf("[rdcli][enc] 浏览器编码桥已断开（页面关闭或切走）")
}

// frameEncoderFactory 构造指定格式的视频编码器工厂（供 session 调用）。
//
// 返回的错误会被 session 捕获并**自动回退**到 JPEG/deflate，
// 所以这里可以放心地把"为什么不可用"说得很具体。
func (a *App) frameEncoderFactory(f codec.Format) func() (codec.FrameEncoder, error) {
	return func() (codec.FrameEncoder, error) {
		b, sup := a.enc.get()
		if b == nil {
			return nil, errors.New("没有浏览器编码桥（远程协助页面未打开）")
		}
		if sup == nil {
			return nil, errors.New("浏览器尚未上报编码能力")
		}
		if !sup[f] {
			return nil, fmt.Errorf("浏览器不支持 %s 编码（缺对应的 WebCodecs 实现或硬解）", f)
		}
		return b.Encoder(f)
	}
}
