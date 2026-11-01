// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package proto 定义 rdcli 的 Protobuf 消息与手工编解码。
//
// 不依赖 protoc 代码生成：直接用 google.golang.org/protobuf/encoding/protowire
// 原语按字段号读写，产生的字节与标准 protobuf 完全兼容（任意语言可解）。
// 所有跨端消息都包在 Envelope 里：外层携带类型/收发方，内层 body 是具体消息的
// protobuf。加密在 crypto 层对整个 Envelope 字节做 Seal，故中继不可见明文。
package proto

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"
)

// MsgType 顶层消息类型。
type MsgType int32

const (
	MsgRegister MsgType = 1
	MsgRelay    MsgType = 2
	MsgFrame    MsgType = 3
	MsgInput    MsgType = 4
	MsgFile     MsgType = 5
	MsgShell    MsgType = 6
	MsgControl  MsgType = 7
	MsgChat     MsgType = 8  // 文本对话（受助机 ↔ 操作员）
	MsgStats    MsgType = 9  // 操作员回传的接收统计（自适应码率反馈）
	MsgPing     MsgType = 10 // 链路心跳：两端周期互发，读侧超时即判链路死亡（P2P/UDP 无天然断开信号）
)

// Envelope 所有消息的外层包装。
type Envelope struct {
	Type MsgType
	From string
	To   string
	Body []byte
}

// Register 设备向 hbbs 注册（携带 NaCl 公钥）。
type Register struct {
	ID     string
	Name   string
	PubKey []byte
}

// Relay hbbs 下发的配对/中继信息。
type Relay struct {
	Token      string
	ServerAddr string
	Stun       []string
}

// Frame 一帧屏幕画面。
//
// 字段 1-4 为“整屏 + 数据”的旧语义（兼容 Format=0 的未压缩 RGBA 全帧）；
// 字段 5-10 为脏矩形增量语义（帧差分）：
//
//	Width/Height = 整屏尺寸（viewer 画布尺寸）
//	X/Y/W/H      = 本次数据对应的整屏矩形；W==0 时视为整屏（兼容旧端）
//	Format       = codec.Format：1=JPEG 2=raw-deflate
//	Kind         = 0 关键帧 1 增量
//	Seq          = 递增帧序号（操作员据此回传确认，供自适应码率估算延迟）
type Frame struct {
	Width  uint32
	Height uint32
	Format uint32
	Data   []byte
	X      uint32
	Y      uint32
	W      uint32
	H      uint32
	Kind   uint32
	Seq    uint64
}

// Rect 返回帧矩形；未设置（W/H 为 0）时回退为整屏，保证旧端兼容。
func (m *Frame) Rect() (x, y, w, h int) {
	if m.W == 0 || m.H == 0 {
		return 0, 0, int(m.Width), int(m.Height)
	}
	return int(m.X), int(m.Y), int(m.W), int(m.H)
}

// Full 是否为关键帧（整屏）。
func (m *Frame) Full() bool { return m.Kind == 0 }

// Input 输入事件（键鼠），由操作员发往受助机。
//
// 字段复用说明：
//   - Kind=InputKey 时 Key 承载 PS/2 set-1 扫描码（前端 KeyboardEvent.code → 扫描码），
//     用扫描码而非虚拟键码可绕开受助机键盘布局差异。
//   - Kind=InputWheel 时 Key 承载**带符号**滚轮增量（正=向上/向前，负=向下/向后）。
//   - Kind=InputDown/InputUp 时 Buttons 为 1=左 2=右 3=中。
//   - X/Y 恒为受助机屏幕像素坐标（画布按整屏尺寸渲染，无需换算缩放）。
type Input struct {
	Kind    uint32 // 见 InputMove / InputDown / InputUp / InputWheel / InputKey
	X       uint32
	Y       uint32
	Buttons uint32
	Key     uint32
	Down    bool
}

// 输入事件 Kind 取值。
const (
	InputMove  uint32 = 0
	InputDown  uint32 = 1
	InputUp    uint32 = 2
	InputWheel uint32 = 3
	InputKey   uint32 = 4
	// InputReleaseAll 释放受助机上所有处于按下状态的键与鼠标键（卡键急救）。
	// 前端在窗口失焦 / 重新接入时发送：操作员在画面上按下的修饰键（Ctrl/Shift/Win），
	// 其 keyup 可能落在对话框输入框里被前端吞掉——修饰键一卡，受助机本机键盘
	// 敲什么都像快捷键，表现为“键盘坏了”。其余字段忽略。
	InputReleaseAll uint32 = 5
)

// Chat 一条文本对话消息（双向）。用于在协助过程中互传命令、日志片段等。
type Chat struct {
	From string // host | viewer
	Text string
	TS   int64 // Unix 毫秒
	// ToClipboard 为 true 时，接收方把该文本写入本机操作系统剪贴板。
	// 这样操作员发一条命令过来，受助机直接 Ctrl+V 就能粘贴，省去手敲。
	ToClipboard bool
}

// Stats 操作员回传的接收统计，是自适应码率与流畅度评分的唯一反馈来源。
type Stats struct {
	AckSeq uint64 // 已确认收到的最大帧序号（host 据此估算端到端帧延迟）
	Kbps   uint32 // 操作员实测接收码率（千比特/秒）
	Drop   uint32 // 操作员累计丢弃帧数
	// Fps 操作员实测解码/渲染帧率（0 表示未统计）。
	// 只靠发送侧的档位无法判断"实际顺不顺"：受助机按 20fps 发，
	// 操作员可能因为链路拥塞只渲染出 6fps——这个差距只有操作员知道。
	Fps uint32
}

// Control 会话控制指令（双向）。
type Control struct {
	Kind uint32 // 见 CtrlRequestKeyframe / CtrlP2POffer / …
	W    uint32 // 画布宽（画布变化时上报，供受助机校正缩放）
	H    uint32
	// Payload 随 Kind 变化的附加数据：
	//   - CtrlCodecDesc：H.264/HEVC 的解码器描述（avcC / hvcC），
	//     必须在首个关键帧之前下发，否则解码器不知道怎么解。
	Payload []byte
	// Format 附加数据对应的编码格式（codec.Format）。
	Format uint32
	// Note 附加说明（如编解码器协商结果、切换失败原因）。
	Note string
}

// 控制指令 Kind 取值。
//
// P2P 热升级的完整握手（修复过一次死锁，务必保持这个次序）：
//
//	受助机 --CtrlP2POffer--> 操作员   「开始同步打洞」（必须先于受助机自己打洞发出，
//	                                  否则操作员永远不会发布候选，候选交换必然超时）
//	双方同时 tryP2P（各自向信令发布候选并取对端候选、发裸 HELLO 探通、KCP 握手）
//	操作员 --CtrlP2PAck----> 受助机   「我这边通了」（先不切链，等对方确认）
//	受助机 --CtrlP2PConfirm-> 操作员  「我也通了，一起切」（走中继发，切链后就发不到了）
//	双方各自 swap 链路到 P2P。
const (
	CtrlRequestKeyframe uint32 = 1 // 请求整屏关键帧（操作员加入/画布变化/花屏恢复）
	CtrlP2POffer        uint32 = 2 // 受助机：开始同步打洞（操作员请立即同时打洞）
	CtrlP2PAck          uint32 = 3 // 操作员：我这边已打通（暂不切链，等受助机确认）
	CtrlCodecDesc       uint32 = 4 // 受助机 → 操作员：视频编码器的解码器描述（avcC/hvcC）
	CtrlCodecQuery      uint32 = 5 // 受助机 → 操作员：你能解哪些编码？（Note 用逗号分隔）
	CtrlCodecReply      uint32 = 6 // 操作员 → 受助机：我能解的编码列表（Note 用逗号分隔）
	CtrlP2PConfirm      uint32 = 7 // 受助机：我也已打通，双方现在切换（操作员收到才切链）
	CtrlSessionEnd      uint32 = 8 // 任一侧会话结束（用户停止共享 / 主动断开）：先经链路下发，
	// 对端收到后立即干净收尾，避免卡在"重连等待对端"的 60s 黑洞（独立窗口无状态的根因）
	CtrlResize          uint32 = 9 // 操作员 → 受助机：我的画布物理尺寸（CSS 像素 × devicePixelRatio）。
	// 受助机以自身原生分辨率为基准，仅当原生高于此尺寸时才把采集帧自适应缩放到
	// 贴近操作员显示能力的大小，避免在小窗/缩略图上浪费带宽与 CPU
	// （“屏幕自适应”的落地：受控端屏幕为锚点，操作员画布只是软上限；受助机也可在 UI 里固定分辨率）。
)

// ---- 编解码辅助 ----

func appendVarint(b []byte, f protowire.Number, v uint64) []byte {
	b = protowire.AppendTag(b, f, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}
func appendBytes(b []byte, f protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, f, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}
func appendString(b []byte, f protowire.Number, s string) []byte {
	b = protowire.AppendTag(b, f, protowire.BytesType)
	return protowire.AppendString(b, s)
}

// fieldVisitor 在解析时逐个字段回调。
type fieldVisitor func(num protowire.Number, typ protowire.Type, v uint64, raw []byte) error

// forEachField 顺序解析一个 protobuf 消息的所有字段。
func forEachField(b []byte, visit fieldVisitor) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errors.New("protobuf: 解析 tag 失败")
		}
		rem := b[n:]
		var v uint64
		var raw []byte
		switch typ {
		case protowire.VarintType:
			val, vn := protowire.ConsumeVarint(rem)
			if vn < 0 {
				return errors.New("protobuf: 解析 varint 失败")
			}
			v, n = val, n+vn
		case protowire.BytesType:
			bs, bn := protowire.ConsumeBytes(rem)
			if bn < 0 {
				return errors.New("protobuf: 解析 bytes 失败")
			}
			raw, n = bs, n+bn
		case protowire.Fixed32Type:
			val, vn := protowire.ConsumeFixed32(rem)
			if vn < 0 {
				return errors.New("protobuf: 解析 fixed32 失败")
			}
			v, n = uint64(val), n+vn
		case protowire.Fixed64Type:
			val, vn := protowire.ConsumeFixed64(rem)
			if vn < 0 {
				return errors.New("protobuf: 解析 fixed64 失败")
			}
			v, n = val, n+vn
		default:
			return errors.New("protobuf: 不支持的字段类型")
		}
		if err := visit(num, typ, v, raw); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// ---- Envelope ----

func (e *Envelope) Marshal() []byte {
	b := appendVarint(nil, 1, uint64(e.Type))
	b = appendString(b, 2, e.From)
	b = appendString(b, 3, e.To)
	b = appendBytes(b, 4, e.Body)
	return b
}

func (e *Envelope) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			e.Type = MsgType(v)
		case 2:
			e.From = string(raw)
		case 3:
			e.To = string(raw)
		case 4:
			e.Body = append([]byte(nil), raw...)
		}
		return nil
	})
}

// ---- Register ----

func (m *Register) Marshal() []byte {
	b := appendString(nil, 1, m.ID)
	b = appendString(b, 2, m.Name)
	b = appendBytes(b, 3, m.PubKey)
	return b
}

func (m *Register) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, _ uint64, raw []byte) error {
		switch num {
		case 1:
			m.ID = string(raw)
		case 2:
			m.Name = string(raw)
		case 3:
			m.PubKey = append([]byte(nil), raw...)
		}
		return nil
	})
}

// ---- Relay ----

func (m *Relay) Marshal() []byte {
	b := appendString(nil, 1, m.Token)
	b = appendString(b, 2, m.ServerAddr)
	for _, s := range m.Stun {
		b = appendString(b, 3, s)
	}
	return b
}

func (m *Relay) Unmarshal(b []byte) error {
	m.Stun = nil
	return forEachField(b, func(num protowire.Number, _ protowire.Type, _ uint64, raw []byte) error {
		switch num {
		case 1:
			m.Token = string(raw)
		case 2:
			m.ServerAddr = string(raw)
		case 3:
			m.Stun = append(m.Stun, string(raw))
		}
		return nil
	})
}

// ---- Frame ----

func (m *Frame) Marshal() []byte {
	b := appendVarint(nil, 1, uint64(m.Width))
	b = appendVarint(b, 2, uint64(m.Height))
	b = appendVarint(b, 3, uint64(m.Format))
	b = appendBytes(b, 4, m.Data)
	b = appendVarint(b, 5, uint64(m.X))
	b = appendVarint(b, 6, uint64(m.Y))
	b = appendVarint(b, 7, uint64(m.W))
	b = appendVarint(b, 8, uint64(m.H))
	b = appendVarint(b, 9, uint64(m.Kind))
	if m.Seq != 0 {
		b = appendVarint(b, 10, m.Seq)
	}
	return b
}

func (m *Frame) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			m.Width = uint32(v)
		case 2:
			m.Height = uint32(v)
		case 3:
			m.Format = uint32(v)
		case 4:
			m.Data = append([]byte(nil), raw...)
		case 5:
			m.X = uint32(v)
		case 6:
			m.Y = uint32(v)
		case 7:
			m.W = uint32(v)
		case 8:
			m.H = uint32(v)
		case 9:
			m.Kind = uint32(v)
		case 10:
			m.Seq = v
		}
		return nil
	})
}

// ---- Input ----

func (m *Input) Marshal() []byte {
	b := appendVarint(nil, 1, uint64(m.Kind))
	b = appendVarint(b, 2, uint64(m.X))
	b = appendVarint(b, 3, uint64(m.Y))
	b = appendVarint(b, 4, uint64(m.Buttons))
	b = appendVarint(b, 5, uint64(m.Key))
	b = appendVarint(b, 6, boolToU64(m.Down))
	return b
}

func (m *Input) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, _ []byte) error {
		switch num {
		case 1:
			m.Kind = uint32(v)
		case 2:
			m.X = uint32(v)
		case 3:
			m.Y = uint32(v)
		case 4:
			m.Buttons = uint32(v)
		case 5:
			m.Key = uint32(v)
		case 6:
			m.Down = v != 0
		}
		return nil
	})
}

func boolToU64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// ---- Chat ----

func (m *Chat) Marshal() []byte {
	b := appendString(nil, 1, m.From)
	b = appendString(b, 2, m.Text)
	b = appendVarint(b, 3, uint64(m.TS))
	if m.ToClipboard {
		b = appendVarint(b, 4, 1)
	}
	return b
}

func (m *Chat) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			m.From = string(raw)
		case 2:
			m.Text = string(raw)
		case 3:
			m.TS = int64(v)
		case 4:
			m.ToClipboard = v != 0
		}
		return nil
	})
}

// ---- Stats ----

func (m *Stats) Marshal() []byte {
	b := appendVarint(nil, 1, m.AckSeq)
	b = appendVarint(b, 2, uint64(m.Kbps))
	b = appendVarint(b, 3, uint64(m.Drop))
	if m.Fps != 0 {
		b = appendVarint(b, 4, uint64(m.Fps))
	}
	return b
}

func (m *Stats) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, _ []byte) error {
		switch num {
		case 1:
			m.AckSeq = v
		case 2:
			m.Kbps = uint32(v)
		case 3:
			m.Drop = uint32(v)
		case 4:
			m.Fps = uint32(v)
		}
		return nil
	})
}

// ---- Control ----

func (m *Control) Marshal() []byte {
	b := appendVarint(nil, 1, uint64(m.Kind))
	b = appendVarint(b, 2, uint64(m.W))
	b = appendVarint(b, 3, uint64(m.H))
	if m.Format != 0 {
		b = appendVarint(b, 4, uint64(m.Format))
	}
	if len(m.Payload) > 0 {
		b = appendBytes(b, 5, m.Payload)
	}
	if m.Note != "" {
		b = appendString(b, 6, m.Note)
	}
	return b
}

func (m *Control) Unmarshal(b []byte) error {
	return forEachField(b, func(num protowire.Number, _ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			m.Kind = uint32(v)
		case 2:
			m.W = uint32(v)
		case 3:
			m.H = uint32(v)
		case 4:
			m.Format = uint32(v)
		case 5:
			m.Payload = append([]byte(nil), raw...)
		case 6:
			m.Note = string(raw)
		}
		return nil
	})
}
