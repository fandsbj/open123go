// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// BridgeConn 与浏览器页面之间的双向消息通道。
//
// 接口刻意只取 gorilla/websocket 已有的四个方法签名，*websocket.Conn 天然满足，
// 这样 codec 包不必依赖任何 WebSocket 库，单测里也能用内存实现顶替。
type BridgeConn interface {
	WriteJSON(v any) error
	WriteMessage(messageType int, data []byte) error
	ReadMessage() (messageType int, p []byte, err error)
	Close() error
}

// Bridge 浏览器 WebCodecs 编码桥的 Go 侧。
//
// 生命周期：连接建立后页面会主动发一条 hello 报告它支持哪些编码；
// 之后 Go 侧 Open 某一种、逐帧送 RGBA、逐帧回收 chunk。
// 任一步超时或出错，调用方都应回退到 JPEG/deflate——这是刻意的设计：
// 视频编码是"锦上添花"，绝不能因为它失败就让远程协助整体不可用。
type Bridge struct {
	conn BridgeConn
	wmu  sync.Mutex // 串行化对连接的写

	mu         sync.Mutex
	supported  map[Format]bool
	helloDone  bool
	helloCh    chan struct{}
	openCh     chan openRes
	desc       []byte
	hardware   bool
	opened     bool
	codec      Format
	lastErr    string
	closedFlag bool

	chunks chan frameChunk
	done   chan struct{}
	once   sync.Once

	seq atomic.Uint32
}

type openRes struct {
	desc []byte
	err  error
}

type frameChunk struct {
	data []byte
	key  bool
}

// NewBridge 接管一条已建立的桥连接，立即开始读取页面消息。
func NewBridge(conn BridgeConn) *Bridge {
	b := &Bridge{
		conn:      conn,
		supported: map[Format]bool{},
		helloCh:   make(chan struct{}),
		chunks:    make(chan frameChunk, 8),
		done:      make(chan struct{}),
	}
	go b.readLoop()
	return b
}

// Supported 返回页面报告"能编码"的格式集合。
// hello 未到达时阻塞等待，最多 wait 时长；超时返回 nil。
func (b *Bridge) Supported(wait time.Duration) map[Format]bool {
	b.mu.Lock()
	done := b.helloDone
	b.mu.Unlock()
	if !done {
		select {
		case <-b.helloCh:
		case <-b.done:
		case <-time.After(wait):
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[Format]bool, len(b.supported))
	for k, v := range b.supported {
		out[k] = v
	}
	return out
}

// Codec 最近一次 Open 的格式。
func (b *Bridge) Codec() Format {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.codec
}

// Done 桥是否已关闭。
func (b *Bridge) Done() <-chan struct{} { return b.done }

// LastError 页面报告的最后一条错误。
func (b *Bridge) LastError() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastErr
}

// Close 关闭桥与底层连接（幂等）。
func (b *Bridge) Close() error {
	b.once.Do(func() {
		b.mu.Lock()
		b.closedFlag = true
		b.mu.Unlock()
		close(b.done)
	})
	return b.conn.Close()
}

// Encoder 返回一个绑定在本桥上的帧编码器。
//
// 多个编码器共用同一条桥连接（因此也共用同一个读协程）：
// 一条连接上开两个 Bridge 会让两个协程抢读同一条 WebSocket，
// 消息被随机分走，表现为"偶发丢 chunk"，极难定位。
func (b *Bridge) Encoder(f Format) (FrameEncoder, error) {
	if !IsVideo(f) {
		return nil, fmt.Errorf("codec: %s 不是视频编码格式", f)
	}
	return &bridgeEncoder{b: b, codec: f}, nil
}

// readLoop 读取页面的控制消息与编码 chunk。
func (b *Bridge) readLoop() {
	for {
		mt, p, err := b.conn.ReadMessage()
		if err != nil {
			b.once.Do(func() {
				b.mu.Lock()
				b.closedFlag = true
				b.mu.Unlock()
				close(b.done)
			})
			return
		}
		if mt == BridgeBinary {
			b.pushChunk(p)
			continue
		}
		var in bridgeIn
		if json.Unmarshal(p, &in) != nil {
			continue
		}
		switch in.Type {
		case "hello":
			set := map[Format]bool{}
			for _, name := range in.Codecs {
				if f := ParseFormat(name); IsVideo(f) {
					set[f] = true
				}
			}
			b.mu.Lock()
			b.supported = set
			if !b.helloDone {
				b.helloDone = true
				close(b.helloCh)
			}
			b.mu.Unlock()
		case "opened":
			// 描述数据（avcC/hvcC）此刻通常还没有——它随第一个关键帧的
			// metadata 一起由浏览器给出，页面随后会用 "desc" 单独补送。
			// 因此这里只标记"编码器已打开"，desc 允许为空。
			desc, _ := base64.StdEncoding.DecodeString(in.Desc)
			b.mu.Lock()
			if len(desc) > 0 {
				b.desc = desc
			}
			b.hardware = in.Hardware
			b.opened = true
			ch := b.openCh
			b.mu.Unlock()
			noteHardware(in.Hardware)
			if ch != nil {
				select {
				case ch <- openRes{desc: desc}:
				default:
				}
			}
		case "desc":
			desc, _ := base64.StdEncoding.DecodeString(in.Desc)
			b.mu.Lock()
			b.desc = desc
			if in.Hardware {
				b.hardware = true
			}
			b.mu.Unlock()
			if in.Hardware {
				noteHardware(true)
			}
		case "error":
			b.mu.Lock()
			b.lastErr = in.Msg
			ch := b.openCh
			b.mu.Unlock()
			if ch != nil && in.Msg != "" {
				select {
				case ch <- openRes{err: errors.New(in.Msg)}:
				default:
				}
			}
		}
	}
}

// pushChunk 解析一个编码 chunk 并放入队列；队列满时丢弃最旧的
// （宁可丢一帧也不要把编码管线堵死——旧帧对实时画面没有意义）。
func (b *Bridge) pushChunk(p []byte) {
	if len(p) <= bridgeChunkHdrLen {
		return
	}
	c := frameChunk{data: append([]byte(nil), p[bridgeChunkHdrLen:]...), key: p[4] != 0}
	select {
	case b.chunks <- c:
	default:
		select {
		case <-b.chunks:
		default:
		}
		select {
		case b.chunks <- c:
		default:
		}
	}
}

// ---- FrameEncoder 实现 ----

// bridgeEncoder 把 Bridge 包装成 FrameEncoder。
type bridgeEncoder struct {
	b     *Bridge
	codec Format
	desc  []byte
	w, h  int
	fps   int
	kbps  int
}

func init() {
	for _, f := range []Format{FormatH264, FormatH265, FormatVP9} {
		fmt_ := f
		RegisterFrameEncoder(fmt_, func(conn BridgeConn) (FrameEncoder, error) {
			return &bridgeEncoder{b: NewBridge(conn), codec: fmt_}, nil
		})
	}
}

func (e *bridgeEncoder) Format() Format { return e.codec }
func (e *bridgeEncoder) Name() string   { return e.codec.String() }

func (e *bridgeEncoder) Hardware() bool {
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	return e.b.hardware
}

func (e *bridgeEncoder) Description() []byte {
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	return e.b.desc
}

// Open 请求页面打开对应编码器，等待其回 opened（含解码器描述数据）。
func (e *bridgeEncoder) Open(w, h, fps, kbps int) ([]byte, error) {
	if w <= 0 || h <= 0 {
		return nil, errors.New("codec: 非法画面尺寸")
	}
	if fps <= 0 {
		fps = 20
	}
	if kbps <= 0 {
		kbps = 2500
	}
	e.b.mu.Lock()
	if e.b.closedFlag {
		e.b.mu.Unlock()
		return nil, ErrBridgeClosed
	}
	e.b.openCh = make(chan openRes, 1)
	e.b.codec = e.codec
	ch := e.b.openCh
	e.b.mu.Unlock()

	e.w, e.h, e.kbps, e.fps = w, h, kbps, fps
	if err := e.b.writeJSON(bridgeOut{
		Type: "open", Codec: e.codec.String(),
		Width: w, Height: h, FPS: fps, Kbps: kbps,
	}); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		e.desc = res.desc
		return res.desc, nil
	case <-e.b.done:
		return nil, ErrBridgeClosed
	case <-time.After(5 * time.Second):
		return nil, ErrBridgeTimeout
	}
}

// EncodeFrame 送一帧 RGBA 给页面编码，等待对应的 chunk。
func (e *bridgeEncoder) EncodeFrame(rgba []byte, stride int, key bool) ([]byte, error) {
	if len(rgba) == 0 || stride <= 0 {
		return nil, errors.New("codec: 空帧")
	}
	// 尺寸以**送进来的缓冲**为准而不是打开时的参数：受助机可能换显示器、
	// 采集后端可能中途改分辨率。尺寸变了就重开编码器——
	// 拿旧尺寸继续压会直接花屏（H.264 的 SPS 里写着分辨率）。
	if w, h := stride/4, len(rgba)/stride; stride%4 == 0 && w > 0 && h > 0 && (w != e.w || h != e.h) {
		if _, err := e.Open(w, h, e.fps, e.kbps); err != nil {
			return nil, err
		}
	}
	seq := e.b.seq.Add(1)
	hdr := make([]byte, bridgeHdrLen)
	binary.BigEndian.PutUint32(hdr[0:], seq)
	binary.BigEndian.PutUint32(hdr[4:], uint32(e.w))
	binary.BigEndian.PutUint32(hdr[8:], uint32(e.h))
	binary.BigEndian.PutUint32(hdr[12:], uint32(stride))
	if key {
		hdr[16] = 1
	}
	binary.BigEndian.PutUint32(hdr[20:], uint32(len(rgba)))

	frame := make([]byte, 0, bridgeHdrLen+len(rgba))
	frame = append(frame, hdr...)
	frame = append(frame, rgba...)
	if err := e.b.writeBinary(frame); err != nil {
		return nil, err
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case c := <-e.b.chunks:
		return c.data, nil
	case <-e.b.done:
		return nil, ErrBridgeClosed
	case <-timer.C:
		return nil, ErrBridgeTimeout
	}
}

func (e *bridgeEncoder) SetBitrate(kbps int) {
	if kbps <= 0 || kbps == e.kbps {
		return
	}
	e.kbps = kbps
	_ = e.b.writeJSON(bridgeOut{Type: "bitrate", Kbps: kbps})
}

func (e *bridgeEncoder) Close() error { return e.b.Close() }

func (b *Bridge) writeJSON(v any) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return b.conn.WriteJSON(v)
}

// NotifyReady 告诉页面"编码桥已登记，能力现在可查"。
// UI 只在启动时查一次 capabilities，那时桥多半还没登记完；没有这条主动通知，
// 编码器下拉会一直显示「本机不可用」（旧兜底刷新以会话打开为条件，等不到）。
func (b *Bridge) NotifyReady(codecs []string) error {
	return b.writeJSON(map[string]any{"type": "ready", "codecs": codecs})
}

func (b *Bridge) writeBinary(p []byte) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return b.conn.WriteMessage(BridgeBinary, p)
}
