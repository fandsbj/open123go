// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"open123go/internal/rdcli/capture"
	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/codec"
	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/identity"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// HostSession 受助机会话。
//
// 数据通路（“流畅优先”的关键在这条链上）：
//
//	采集(GPU) → 帧差分(只留脏图块) → 编码(JPEG/无损/视频) → 端到端加密 → 链路
//
// 链路有两条，运行时自动选：P2P 直连（打洞成功时）与服务器中继（兜底）。
//
// 操作员的键鼠输入走**反方向**且与帧数据解耦（TCP 全双工，QUIC/KCP 同理），
// 因此画面再重也不会把鼠标拖慢；配合帧差分，静止画面几乎不占带宽，
// 命令回传的 RTT 感觉接近裸链路。
//
// 写链路（帧 / 对话 / 控制）由 wmu 串行化，读链路固定在 recvLoop 单协程，
// 避免两个方向互相抢锁。
type HostSession struct {
	cfg  *Config
	kp   *crypto.KeyPair
	sig  Signal
	lk   *linkHolder
	cap  capture.Capturer
	sess atomic.Pointer[crypto.Session]

	differ *codec.Differ
	enc    codec.Encoder
	fenc   codec.FrameEncoder // 视频编码器（H.264/H.265/VP9），nil 表示走逐块编码
	rate   *Controller
	flight *inflight
	ups    upgradeState

	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	endOne   sync.Once  // OnEnd 只触发一次（链路错误与 Stop 可能先后到达）
	wmu      sync.Mutex // 串行化对 link 的写入
	redialMu sync.Mutex // 串行化链路重拨，避免 sendLoop/recvLoop 同时各拨一次

	seq     uint64
	forceKF atomic.Bool
	// p2pAt 当前 P2P 链路生效的时刻（UnixNano；0=未在 P2P）。relink 据此判断
	// 死掉的 P2P 是否「刚打通就断」——是则本会话钉死中继（防飘熔断，见 upgrade.go）。
	p2pAt atomic.Int64
	// p2pFastDrops P2P 连续速断计数（relink 串行路径访问，无需加锁）。
	// P2P 存活满 p2pStableWindow 或死于中继链路时清零。
	p2pFastDrops int
	// lastScale 上一次编码用的降采样分母。档位变化后必须整屏重发一次，
	// 否则旧图块停留在旧档位的清晰度，画面会长期“半清半糊”混排。
	lastScale int

	// 自适应输出分辨率：受控端屏幕为权威基准（源分辨率），受助机默认按原生编码
	// 发送；操作员画布仅作“软上限”避免小窗/缩略图浪费带宽与 CPU（“屏幕自适应”
	// 的落地：贴合操作员显示能力，但不让窗口大小决定内容清晰度）。
	//   - autoFit=true（缺省）：以受控端原生为基准，仅当受控端分辨率高于操作员
	//     物理画布（ApplyViewerSize 更新、已含 devicePixelRatio）时才向下缩。
	//   - autoFit=false：用 manualW/manualH 固定输出；两者都 ≤0 表示原生（不缩放）。
	// 清晰优先（legibility）下分辨率恒定原生，autoFit 的收缩被跳过（见 targetSize）。
	// curOutW/curOutH 记录上一轮实际输出尺寸；相对上轮变化时必须重置差分 + 强制关键帧，
	// 否则操作员会收到“新分辨率下的旧清晰度碎片”，画面长期半清半糊。
	autoFit bool
	autoW   int
	autoH   int
	manualW int
	manualH int
	curOutW int
	curOutH int
	outMu   sync.Mutex
	// OnOutputSize 当前实际输出（发送）帧尺寸变化时的回调，由上层用于同步键鼠
	// 注入的坐标参考系。自适应分辨率会改变发送尺寸，若不随之更新 SetReference，
	// 操作员发来的画布坐标与桌面坐标比例就会错位 → 鼠标偏移/失灵。
	OnOutputSize func(w, h int)

	// videoFailed 视频编码连续失败次数。超过阈值就永久回退到 JPEG/deflate，
	// 保证"编码增强"永远不会把远程协助拖成不可用。
	videoFailed int
	// sentDesc 已下发给操作员的解码器描述（avcC/hvcC）。
	// 描述变了（重开编码器、分辨率变化）必须再发一次，否则操作员那边
	// 还拿着旧的 SPS/PPS 解码，画面会一直是花屏。
	sentDesc []byte

	machineCode string // 本机机器码（稳定身份）
	sessionID   string // 本次协助的临时会话 ID（同时是中继 token）

	// InputHandler 收到操作员输入事件时回调（由上层注入到本机，如模拟键鼠）。
	InputHandler func(*proto.Input)
	// ChatHandler 收到操作员的文本对话时回调。
	ChatHandler func(*proto.Chat)
	// OnEnd 会话结束回调，正常 Stop 与链路致命错误（对端掉线/发送失败）都会
	// 恰好触发一次。上层用它做会话级收尾——典型：补发释放仍按着的键，
	// 否则对端在按键中途掉线，受助机键盘会一直"卡"在那个键上。
	OnEnd func()
	// Errs 异步错误通道（如链路断开）。
	Errs chan error
	// endCh 会话结束（主动停止 / 链路致命 / 等待重连超时放弃）时关闭，恰好一次。
	// 上层据此把受助机从活动表移除、UI 复位「开始共享」按钮，避免一直卡在「共享中」。
	endCh chan struct{}

	// viewerConnected 当前操作员（viewer）是否已与本机会话建立有效链路。
	// 链路断开→等待重连期间为 false，重连成功恢复为 true；受助机 UI 据此显示
	// “操作员已连接 / 已断开（等待重连）”状态，避免重连后界面毫无变化看不出状态。
	viewerConnected atomic.Bool
	// OnViewerState 操作员连接状态变化时的回调（true=已连，false=已断）。
	OnViewerState func(connected bool)
}

// NewHost 创建受助机会话。cfg.Capturer 必填。
func NewHost(cfg *Config, sig Signal) (*HostSession, error) {
	if cfg.Capturer == nil {
		return nil, fmt.Errorf("host 会话需提供采集器(Capturer)")
	}
	kp, err := crypto.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	h := &HostSession{
		cfg:     cfg,
		kp:      kp,
		sig:     sig,
		cap:     cfg.Capturer,
		differ:  codec.NewDiffer(cfg.TileW, cfg.TileH),
		enc:     codec.NewEncoder(cfg.Encoder),
		rate:    NewController(),
		flight:  newInflight(),
		autoFit: true,
		Errs:    make(chan error, 16),
		endCh:   make(chan struct{}),
	}
	// 帧式编码（deflate/JPEG）默认清晰优先：分辨率绝不下采样、拥塞先压帧率
	// （帧率到底再有损画质退到可读地板）。JPEG 曾按“流畅优先”降档，
	// 弱链路（中继）上会停在低质量+高倍降采样，终端文字糊到无法辨认（实测复现）。
	// 视频编码（H.264/H.265/VP9，走码率自适应）保持流畅优先，除非显式要求清晰。
	// 见 rate.go 的 legibility 分支与 minFPSLegible/legibleMinQuality。
	h.rate.SetLossless(h.enc.Lossless())
	if !codec.IsVideo(cfg.Encoder) || cfg.Legibility {
		h.rate.SetLegibility(true)
	}
	return h, nil
}

// Code 返回本会话的会话 ID（host 启动后可用，兼容旧调用方）。
func (h *HostSession) Code() string { return h.sessionID }

// MachineCode 返回本机的机器码（稳定身份）。
func (h *HostSession) MachineCode() string { return h.machineCode }

// SessionID 返回本次协助的临时会话 ID（同时是中继 token）。
func (h *HostSession) SessionID() string { return h.sessionID }

// Telemetry 返回自适应码率当前的档位、链路观测值与通道信息（供 UI 展示）。
func (h *HostSession) Telemetry() Telemetry {
	t := h.rate.Observed()
	if h.lk != nil {
		k, reason := h.lk.info()
		t.Channel = string(k)
		t.ChannelLabel = k.Label()
		t.ChannelReason = reason
	}
	t.Codec = h.currentCodec().String()
	t.HWEnc = h.fenc != nil && h.fenc.Hardware()
	return t
}

// currentCodec 当前实际使用的编码格式。
func (h *HostSession) currentCodec() codec.Format {
	if h.fenc != nil {
		return h.fenc.Format()
	}
	if h.enc != nil {
		return h.enc.Format()
	}
	return codec.FormatDeflate
}

// Channel 当前通道类型与原因（UI 展示"为什么走中继"）。
func (h *HostSession) Channel() (channel.Kind, string) {
	if h.lk == nil {
		return channel.KindRelay, "尚未建立链路"
	}
	return h.lk.info()
}

// RequestKeyframe 请求下一轮发送整屏关键帧。
// 操作员中途加入、画布尺寸变化或花屏恢复时调用——没有关键帧，
// 操作员只会收到“变化的碎片”，画面永远拼不完整。
func (h *HostSession) RequestKeyframe() { h.forceKF.Store(true) }

// SetOutputSize 受助机 UI：手动固定输出分辨率（w,h；都 ≤0 表示原生/不缩放）。
// 调用后关闭自适应，强制按给定尺寸（或原生）缩放。缺省是自适应（跟随操作员窗口）。
func (h *HostSession) SetOutputSize(w, hh int) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	h.autoFit = false
	h.manualW, h.manualH = w, hh
	h.curOutW, h.curOutH = -1, -1 // 哨兵：下一轮 sendOnce 必重算并重置差分
}

// SetAutoFit 受助机 UI：重新开启自适应（跟随操作员画布），关闭手动固定。
func (h *HostSession) SetAutoFit(on bool) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	h.autoFit = on
	h.curOutW, h.curOutH = -1, -1
}

// ApplyViewerSize 操作员画布物理尺寸上报（CSS 像素 × devicePixelRatio）。
// 仅自适应模式下生效，作为“软上限”：受控端以自身原生分辨率为基准，仅当
// 原生高于此尺寸时才向下缩。操作员窗口只决定“显示多少”，不决定“采多少细节”。
// 手动固定模式下忽略。
func (h *HostSession) ApplyViewerSize(w, hh int) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	if !h.autoFit {
		return
	}
	h.autoW, h.autoH = w, hh
	h.curOutW, h.curOutH = -1, -1
}

// targetSize 计算当前目标输出尺寸（不持锁，调用方应已知不会与写竞争；
// 这里内部自取锁）。返回 (dw,dh)；等于采集尺寸表示无需缩放。
func (h *HostSession) targetSize(fw, fh int) (dw, dh int) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	if !h.autoFit {
		if h.manualW > 0 && h.manualH > 0 {
			return h.manualW, h.manualH // 手动固定：直接按指定尺寸（用户显式选择）
		}
		return fw, fh // 原生
	}
	if h.autoW > 0 && h.autoH > 0 {
		// 清晰优先：分辨率恒定受控端原生，绝不让“跟随操作员画布”把分辨率
		// 压到原生以下（兑现 rate.go 中“分辨率绝不降”的承诺）。带宽仍由
		// 速率控制器的 scale 在原生基础上降，而非在操作员窗口基础上降。
		if h.rate != nil && h.rate.Legibility() {
			return fw, fh
		}
		// 以受控端屏幕为基准，操作员画布（已含 devicePixelRatio，见 viewer.go
		// SendResize）仅作“软上限”：仅当受控端分辨率高于操作员物理画布时才
		// 向下缩，避免小窗/缩略图浪费带宽；否则发原生，操作员窗口只负责显示。
		return ContainSize(fw, fh, h.autoW, h.autoH)
	}
	return fw, fh // 还没收到操作员画布尺寸：先发原生，收到后下一轮自适应
}

// fitFrame 按当前目标输出尺寸对采集帧做（必要时）重采样。
// 目标尺寸相对上轮有变化则重置差分并强制关键帧，保证全屏从新分辨率重新拼。
func (h *HostSession) fitFrame(f *capture.Frame) *capture.Frame {
	dw, dh := h.targetSize(f.Width, f.Height)
	changed := false
	if dw == f.Width && dh == f.Height {
		// 无需缩放。但若之前缩放过、现在回到原生，也要重置差分避免混排。
		if h.curOutW != f.Width || h.curOutH != f.Height {
			h.outMu.Lock()
			h.curOutW, h.curOutH = f.Width, f.Height
			h.outMu.Unlock()
			h.differ.Reset()
			h.forceKF.Store(true)
			changed = true
		}
		return f
	}
	if h.curOutW != dw || h.curOutH != dh {
		h.outMu.Lock()
		h.curOutW, h.curOutH = dw, dh
		h.outMu.Unlock()
		h.differ.Reset()
		h.forceKF.Store(true)
		changed = true
	}
	if changed && h.OnOutputSize != nil {
		// 通知上层：发送尺寸变了，键鼠坐标参考系需同步（见 OnOutputSize 注释）。
		h.OnOutputSize(dw, dh)
	}
	rgba := ResampleRGBA(f.RGBA, f.Width, f.Height, f.Stride, dw, dh)
	if len(rgba) != dw*dh*4 || len(rgba) == 0 {
		// 极端尺寸下 ResampleRGBA 返回 nil；退回原生，不缩放。
		h.outMu.Lock()
		h.curOutW, h.curOutH = f.Width, f.Height
		h.outMu.Unlock()
		return f
	}
	return &capture.Frame{Width: dw, Height: dh, Stride: dw * 4, RGBA: rgba}
}

// OutputSize 返回当前实际发送帧尺寸（与操作员看到的画面一致）。
// 上层用它初始化键鼠坐标参考系。
func (h *HostSession) OutputSize() (int, int) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	return h.curOutW, h.curOutH
}

// Start 建立一次协助会话（机器码 + 临时会话 ID），注册到信令，建立链路，
// 并启动收发循环与通道热升级。
func (h *HostSession) Start() error {
	if h.sig == nil {
		return fmt.Errorf("未设置信令(Signal)")
	}
	// ctx 在这里（而非建链路之前）创建：首连的「创建会话 + 公钥交换」都发生在
	// 建链路之前，而它们同样必须能被 Stop() 中止——否则用户点了「停止共享」，
	// 在途的公钥交换请求仍会挂在信令服务器上（幽灵登记），把下一次共享/重连的
	// 配对偷走（见 exchangeKey 与 signal.Client.doCtx 注释）。
	h.ctx, h.cancel = context.WithCancel(context.Background())
	// 机器码：本机稳定身份（cfg 注入优先，便于测试；否则取本机 identity）。
	machineCode := h.cfg.MachineCode
	if machineCode == "" {
		mc, err := identity.MachineCode()
		if err != nil {
			return fmt.Errorf("获取机器码失败: %w", err)
		}
		machineCode = mc
	}
	// 会话 ID：每次协助临时随机生成，同时作为中继配对令牌。
	sessionID := h.cfg.SessionID
	if sessionID == "" {
		sessionID = NewCode()
	}
	h.machineCode, h.sessionID = machineCode, sessionID

	// 在信令侧建立本次会话（登记机器码 + 会话 ID + 本轮公钥）。
	// 固定会话 ID 下，上次共享若异常退出（进程被杀/断网）没走 RevokeSession，
	// 服务端残留的旧条目会让 CreateSession 报「已存在」。先幂等撤销清掉残留，
	// 再重试一次——对尚未升级「同机幂等重登记」的已部署服务端也能立即工作。
	if err := h.sig.CreateSession(machineCode, sessionID, h.kp.PublicBytes()); err != nil {
		_ = h.sig.RevokeSession(machineCode, sessionID)
		if err2 := h.sig.CreateSession(machineCode, sessionID, h.kp.PublicBytes()); err2 != nil {
			return fmt.Errorf("建立会话失败: %w", err2)
		}
	}
	// 与 viewer 交换 NaCl 公钥，构造端到端加密会话。
	// 这一步会阻塞等操作员连上来（操作员抄机器码+会话 ID → 在另一台机器输入 → 建立连接）。
	//
	// fix51：远程协助页宣称「临时会话 ID 10 分钟内有效，用后作废」，旧行为首连只等
	// 一轮（60s）就失败并撤销会话，实际有效期仅约 1 分钟——操作员慢一点就只能让
	// 受助机重新共享。改为按 PairWindow 多轮循环：每轮 WaitPeerTimeout（25s，远低于
	// 网关读超时，不再被 nginx 掐成 504），轮间向 UI 透出等待进度；等待超时（408）与
	// 网关掐断（504）都视为「本轮没等到」继续等，窗口耗尽才判失败。
	var peerPub []byte
	var pairErr error
	pairOK := false
	for round := 0; round < pairWaitRounds; round++ {
		if h.ctx != nil {
			select {
			case <-h.ctx.Done():
				return fmt.Errorf("共享已停止: %w", h.ctx.Err())
			default:
			}
		}
		var err error
		peerPub, err = exchangeKey(h.ctx, h.sig, sessionID, h.kp.PublicBytes())
		if err == nil {
			pairOK = true
			break
		}
		pairErr = err
		transient := errors.Is(err, signal.ErrWaitTimeout) || errors.Is(err, signal.ErrGatewayTimeout)
		if transient && round < pairWaitRounds-1 {
			remaining := time.Duration(pairWaitRounds-round-1) * signal.WaitPeerTimeout
			if h.cfg.OnProgress != nil {
				h.cfg.OnProgress("key", fmt.Sprintf("正在等待操作员连接（第 %d/%d 轮，会话 %s 约 %s 内有效）：请让操作员输入机器码与会话 ID 并连接", round+1, pairWaitRounds, sessionID, remaining.Round(time.Second)))
			}
			continue
		}
		break // 非瞬态失败或窗口耗尽：跳出统一处理（撤销会话 + 给出明确文案）
	}
	if !pairOK {
		_ = h.sig.RevokeSession(machineCode, sessionID)
		if errors.Is(pairErr, signal.ErrWaitTimeout) {
			return fmt.Errorf("等待操作员连接超时（已等待约 %s）：会话已作废，请重新点击「开始共享」"+
				"（会话 ID 重新随机生成，操作员重新输入即可）", signal.PairWindow)
		}
		return fmt.Errorf("公钥交换失败: %w", pairErr)
	}
	sess, err := crypto.NewSession(h.kp, peerPub)
	if err != nil {
		return err
	}
	h.sess.Store(sess)

	// 建立链路：先走中继兜底，两端都上线后由 upgradeLoop 立即（800ms）尝试
	// 打洞升级——等效「先打洞、失败保持中继」，且走已被回归测试验证的
	// 提议-确认协调。开局直接打洞曾试过：与 upgradeOnce 的候选交换存在
	// 跨机制配对竞态（viewer 拿初始链路、host 等 ack，两端失配），已废弃。
	var link net.Conn
	if h.cfg.P2PLink != nil {
		link = h.cfg.P2PLink
		h.lk = newLinkHolder(link, channel.KindP2P, "使用外部提供的 P2P 直连")
		h.markP2PActive()
	} else {
		link, err = dialRelayWithRetry(h.ctx, h.cfg, sessionID)
		if err != nil {
			return fmt.Errorf("连接中继失败: %w", err)
		}
		h.lk = newLinkHolder(link, channel.KindRelay, "先经服务器中继；两端都上线后自动尝试 P2P 直连")
	}
	h.flight.reset()
	h.forceKF.Store(true)      // 首帧必为关键帧
	h.setViewerConnected(true) // 公钥交换已完成 ⇒ 操作员已连上
	if h.cfg.OnChannel != nil {
		if k, r := h.lk.info(); true {
			h.cfg.OnChannel(k, r)
		}
	}

	go h.recvLoop()
	go h.sendLoop()
	go h.heartbeat()
	go h.upgradeLoop()
	if h.cfg.Persistent {
		// 长期有效会话：周期性把本次会话重新登记到信令侧，使信令服务器重启 /
		// 条目过期后操作员仍能配对（否则 Pair 报「会话不存在」）。CreateSession
		// 在信令侧幂等刷新，不会干扰正在进行的链路。
		go h.keepSessionRegistered()
	}
	return nil
}

// heartbeat 周期向操作员发心跳：P2P/UDP 链路对端消失后读写都不会报错，
// 没有心跳 + 读超时的话受助机会永远卡在死链上（见 heartbeat.go 顶部说明）。
func (h *HostSession) heartbeat() {
	heartbeatLoop(h.ctx, &h.sess, "host", "viewer", h.writeLink)
}

// markP2PActive 记录 P2P 链路生效时刻（开局直连 / 热切换共用）。
func (h *HostSession) markP2PActive() { h.p2pAt.Store(time.Now().UnixNano()) }

// sendLoop 按自适应帧率采集并发送屏幕帧。
func (h *HostSession) sendLoop() {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-timer.C:
		}
		dead := h.lk.get() // 记下本次发送所用链路；发送失败即它已死
		if err := h.sendOnce(); err != nil {
			h.report(err)
			// 发送失败通常是链路断了（操作员断开 / 网络抖动），不结束会话：
			// 重拨中继并重新协商密钥，让操作员能够重连或自愈。用户主动停止
			// 时 ctx 已取消，relink 会返回 false 使循环退出。
			if !h.relink(dead) {
				// 重连放弃（窗口耗尽）或用户主动停止：收尾必须在这里也做一次。
				// recvLoop 未必会走到收尾（它可能还阻塞在读上、或已先返回），
				// 漏掉的话上层收不到 Done → UI 永远停在「共享中…」。finish 幂等。
				h.finish()
				return
			}
			timer.Reset(h.rate.Interval())
			continue
		}
		timer.Reset(h.rate.Interval())
	}
}

// sendOnce 完成一轮“采集 → 差分 → 编码 → 发送”，并把统计交给码率控制器。
func (h *HostSession) sendOnce() error {
	start := time.Now()

	f, err := h.cap.Capture()
	if err != nil {
		h.report(fmt.Errorf("采集失败: %w", err))
		return nil // 单帧采集失败不终止会话，下一拍重试
	}
	if f.Stride == 0 {
		f.Stride = f.Width * 4
	}
	// 自适应输出分辨率：在差分/编码之前把采集帧缩放到目标尺寸。受控端原生为
	// 基准，仅当原生高于操作员物理画布（已含 devicePixelRatio）时才向下缩，
	// 或受助机手动固定值；既省带宽也避免小窗上无意义传原图，但不让窗口大小
	// 决定内容清晰度（见 targetSize）。
	f = h.fitFrame(f)
	st := h.rate.State()

	// 分辨率档位变了：丢弃差分历史，下一轮整屏重发，保证全屏清晰度一致。
	if st.Scale != h.lastScale {
		h.differ.Reset()
		h.lastScale = st.Scale
	}

	// 关键帧请求：丢弃差分历史，下一轮必发整屏
	if h.forceKF.Swap(false) {
		h.differ.Reset()
	}

	// 视频编码（H.264/H.265/VP9）：编码器有帧间依赖，只能整帧进整帧出，
	// 因此差分只用来决定"这一帧要不要发"，不再用来切块。
	if h.fenc != nil {
		return h.sendVideoOnce(f, st, start)
	}
	// 首次进入且配置了视频编码：等真正拿到画面尺寸再开编码器
	if h.wantVideo() && h.videoFailed == 0 {
		if h.openVideo(f.Width, f.Height) {
			return h.sendVideoOnce(f, st, start)
		}
	}

	rects := h.differ.Diff(f.RGBA, f.Width, f.Height, f.Stride)
	if rects == nil {
		// 画面静止：零带宽。仍上报统计，让控制器知道链路有余量可以提档。
		h.rate.Observe(Sample{
			EncodeMS: msSince(start),
			BacklogB: h.flight.pending(),
		})
		return nil
	}

	sentBytes := 0
	frames := 0
	hadKF := false
	for _, r := range rects {
		data, err := h.enc.Encode(f.RGBA, f.Stride, r.X, r.Y, r.W, r.H, st.Scale, st.Quality)
		if err != nil {
			h.report(fmt.Errorf("编码失败: %w", err))
			continue
		}
		h.seq++
		kind := uint32(1)
		if r.X == 0 && r.Y == 0 && r.W == f.Width && r.H == f.Height {
			kind = 0 // 整屏即关键帧
			hadKF = true
		}
		frame := &proto.Frame{
			Width:  uint32(f.Width),
			Height: uint32(f.Height),
			Format: uint32(h.enc.Format()),
			Data:   data,
			X:      uint32(r.X), Y: uint32(r.Y),
			W: uint32(r.W), H: uint32(r.H),
			Kind: kind,
			Seq:  h.seq,
		}
		pkt, err := sealEnvelope(h.sess.Load(), proto.MsgFrame, h.machineCode, "viewer", frame.Marshal())
		if err != nil {
			h.report(err)
			continue
		}
		if err := h.writeLink(pkt); err != nil {
			return fmt.Errorf("发送帧失败: %w", err)
		}
		h.flight.add(h.seq, len(pkt), time.Now())
		sentBytes += len(pkt)
		frames++
	}

	h.rate.Observe(Sample{
		EncodeMS: msSince(start),
		Bytes:    sentBytes,
		Frames:   frames,
		BacklogB: h.flight.pending(),
		KF:       hadKF,
	})
	return nil
}

// wantVideo 是否配置了视频编码且尚未放弃。
func (h *HostSession) wantVideo() bool {
	return codec.IsVideo(h.cfg.Encoder) && h.fenc == nil && h.cfg.FrameEncFactory != nil
}

// openVideo 打开视频编码器；失败返回 false（连续失败会永久回退）。
func (h *HostSession) openVideo(w, hh int) bool {
	fe, err := h.cfg.FrameEncFactory()
	if err != nil || fe == nil {
		h.giveUpVideo(err)
		return false
	}
	st := h.rate.State()
	desc, err := fe.Open(w, hh, st.FPS, bitrateFor(st))
	if err != nil {
		_ = fe.Close()
		h.giveUpVideo(err)
		return false
	}
	h.fenc = fe
	h.videoFailed = 0
	// 解码器描述（avcC/hvcC）必须在首个关键帧之前送到操作员，
	// 否则解码端不知道 SPS/PPS，解出来全是花屏。
	_ = h.sendControl(&proto.Control{
		Kind: proto.CtrlCodecDesc, Format: uint32(fe.Format()),
		Payload: desc, Note: fe.Name(),
	})
	return true
}

// giveUpVideo 视频编码不可用时回退到无损 deflate。
//
// 回退而不是报错：远程协助的首要目标是"能连上、能操作"，
// 编码格式只是画质/带宽的取舍。用户会看到一条明确的日志与提示，
// 但会话本身照常继续。
func (h *HostSession) giveUpVideo(err error) {
	h.videoFailed++
	if h.videoFailed >= 3 || err == nil {
		h.cfg.Encoder = codec.FormatDeflate
	}
	h.enc = codec.NewEncoder(h.cfg.Encoder)
	h.fenc = nil
	// 编码器切换：控制器的降档序（清晰优先）随之切换。
	h.rate.SetLossless(h.enc.Lossless())
	if h.cfg.Legibility {
		h.rate.SetLegibility(true)
	}
	msg := "视频编码不可用，已回退到 " + h.cfg.Encoder.String()
	if err != nil {
		msg += "（" + err.Error() + "）"
	}
	h.report(fmt.Errorf("%s", msg))
}

// sendVideoOnce 走视频编码的发送路径（整帧编码）。
func (h *HostSession) sendVideoOnce(f *capture.Frame, st RateState, start time.Time) error {
	// 画面完全静止时连编码都省了
	if rects := h.differ.Diff(f.RGBA, f.Width, f.Height, f.Stride); rects == nil {
		h.rate.Observe(Sample{EncodeMS: msSince(start), BacklogB: h.flight.pending()})
		return nil
	}
	key := h.forceKF.Swap(false)
	data, err := h.fenc.EncodeFrame(f.RGBA, f.Stride, key)
	if err != nil {
		h.videoFailed++
		if h.videoFailed >= 3 {
			h.giveUpVideo(err)
			return nil
		}
		h.report(fmt.Errorf("视频编码失败: %w", err))
		return nil
	}
	h.videoFailed = 0
	h.fenc.SetBitrate(bitrateFor(st))
	// 描述数据（avcC/hvcC）必须在**这个 chunk 之前**送到操作员：
	// 顺序写反了解码器就会拿着空描述去解第一个关键帧，直接花屏。
	if desc := h.fenc.Description(); len(desc) > 0 && !bytes.Equal(desc, h.sentDesc) {
		h.sentDesc = append([]byte(nil), desc...)
		_ = h.sendControl(&proto.Control{
			Kind: proto.CtrlCodecDesc, Format: uint32(h.fenc.Format()),
			Payload: desc, Note: h.fenc.Name(),
		})
	}

	h.seq++
	kind := uint32(1)
	if key {
		kind = 0
		h.differ.Reset()
	}
	frame := &proto.Frame{
		Width:  uint32(f.Width),
		Height: uint32(f.Height),
		Format: uint32(h.fenc.Format()),
		Data:   data,
		X:      0, Y: 0, W: uint32(f.Width), H: uint32(f.Height),
		Kind: kind,
		Seq:  h.seq,
	}
	pkt, err := sealEnvelope(h.sess.Load(), proto.MsgFrame, h.machineCode, "viewer", frame.Marshal())
	if err != nil {
		h.report(err)
		return nil
	}
	if err := h.writeLink(pkt); err != nil {
		return fmt.Errorf("发送帧失败: %w", err)
	}
	h.flight.add(h.seq, len(pkt), time.Now())
	h.rate.Observe(Sample{
		EncodeMS: msSince(start),
		Bytes:    len(pkt),
		Frames:   1,
		BacklogB: h.flight.pending(),
		KF:       key,
	})
	return nil
}

// bitrateFor 把画质档位映射成目标码率（kbps）。
//
// 视频编码不靠"降分辨率"来省带宽（改分辨率要重开编码器、补关键帧，
// 视觉上是一次明显的跳变），而是直接调码率——同一分辨率下码率下降
// 表现为"细节略糊"，比突然变模糊再变清晰更不容易被察觉。
func bitrateFor(st RateState) int {
	q := st.Quality
	if q < codec.MinQuality {
		q = codec.MinQuality
	}
	if q > codec.MaxQuality {
		q = codec.MaxQuality
	}
	// 区间 600kbps..8Mbps。桌面画面对码率极其敏感：低于 1Mbps 文字直接
	// 糊成一片（用户视角就是"画质差"），而 8Mbps 对 1080p 桌面足够锐利。
	// 真实带宽不够时由积压/延迟指标驱动降档，不在这里预打折扣。
	return 600 + (q-codec.MinQuality)*(8000-600)/(codec.MaxQuality-codec.MinQuality)
}

// recvLoop 接收操作员的输入、对话、码率反馈与控制指令。
func (h *HostSession) recvLoop() {
	// fix50：中继链路的读超时改「见过对端数据之后才挂」。
	// 中继是 TCP，对端正常断开时有读错误；但半开链路（操作员休眠/断网/关机）
	// 读永远阻塞、写长期"成功"，受助机会抱着死链好几分钟不 relink——期间每次
	// 重连的操作员都在 keyexchange 处干等 60s×N，表现成"很多次连不上、要重新
	// 共享"。也不能无条件挂超时：relink/开局后本端先拨中继、可能在对端到达前
	// 当 pending 槽等待（此时本来就没有入站流量），无条件超时会误判成死链反复
	// 重拨。折中：链路上收到过对端数据（证明桥已建立、心跳本应每 3s 一跳）之后
	// 再挂 heartbeatTimeout——静默超过 12s 即判死 relink；桥未建立的等待期维持原样。
	var cur net.Conn // 当前链路（换链路时重置 seen）
	var seen bool    // 当前链路是否已收到过对端数据
	for {
		select {
		case <-h.ctx.Done():
			return
		default:
		}
		link := h.lk.get()
		if link == nil {
			return
		}
		if link != cur {
			cur, seen = link, false
		}
		// 读超时：P2P 链路照旧无条件挂（UDP/KCP 对端消失无任何错误信号）；
		// 中继链路见上方 fix50 注释——只在桥建立（收到过数据）后挂。
		if k, _ := h.lk.info(); k == channel.KindP2P || seen {
			setReadDeadline(link, heartbeatTimeout)
		}
		buf, err := transport.ReadFrame(link)
		if err != nil {
			if !h.lk.isCurrent(link) {
				continue // 链路已热切换，换新的继续读
			}
			h.report(fmt.Errorf("接收失败: %w", err))
			// 对端掉线不等于会话结束：操作员可能只是换个窗口重连（如主窗口 → 独立窗口），
			// 或网络抖动。重协商密钥 + 重拨中继等它回来；用户主动停止时 ctx 已取消，
			// relink 返回 false，这里再收尾。
			if !h.relink(link) {
				h.finish() // 等不到操作员了：收尾（释放按住的键等）
				return
			}
			continue
		}
		seen = true
		plain, err := h.sess.Load().Open(buf)
		if err != nil {
			continue // 丢弃无法解密的数据
		}
		env := &proto.Envelope{}
		if err := env.Unmarshal(plain); err != nil {
			continue
		}
		switch env.Type {
		case proto.MsgInput:
			in := &proto.Input{}
			if in.Unmarshal(env.Body) == nil && h.InputHandler != nil {
				h.InputHandler(in)
			}
		case proto.MsgChat:
			msg := &proto.Chat{}
			if msg.Unmarshal(env.Body) == nil && h.ChatHandler != nil {
				h.ChatHandler(msg)
			}
		case proto.MsgStats:
			sb := &proto.Stats{}
			if sb.Unmarshal(env.Body) != nil {
				continue
			}
			if lat, _, ok := h.flight.ack(sb.AckSeq, time.Now()); ok {
				h.rate.NoteLink(lat, sb.Kbps, sb.Fps)
			}
		case proto.MsgControl:
			ctl := &proto.Control{}
			if ctl.Unmarshal(env.Body) != nil {
				continue
			}
			switch ctl.Kind {
			case proto.CtrlRequestKeyframe:
				h.RequestKeyframe()
			case proto.CtrlP2PAck:
				h.onP2PAck()
			case proto.CtrlResize:
				// 操作员画布尺寸上报：自适应模式下据此缩放输出分辨率。
				h.ApplyViewerSize(int(ctl.W), int(ctl.H))
			case proto.CtrlSessionEnd:
				// 操作员主动结束协助（关闭窗口 / 点断开）。此前这条控制被**静默忽略**：
				// 受助机只能等链路读错误，再按"链路断开"去盲等重连——长期会话更是
				// 无限期等下去，于是出现「受助端一直显示共享中，可操作员那边早就断了」。
				// 这里立刻把状态翻成"等待重连"并给出**准确原因**；真正的收尾仍由链路
				// 死亡路径统一处理（对端发完即关连接，下一次读必然失败），等待窗口由
				// relink —— 临时会话约 2 分钟、长期会话默认 5 分钟，超时结束共享。
				//
				// 刻意不在这里 Stop 或 return：Stop 会取消 ctx 并关链路，而 relink 成功后
				// 仍需要 recvLoop 继续读新链路（直接 return 会导致重连后收不到键鼠输入）。
				h.setViewerConnected(false)
				if h.cfg.Persistent {
					h.report(fmt.Errorf("操作员已断开连接，正在等待其重新连接（最长约 %s，超时将自动结束共享）",
						reconnectWaitWindow(h.cfg).Round(time.Second)))
				} else {
					h.report(fmt.Errorf("操作员已断开连接，正在等待其重新连接（约 %s 内可自动恢复）",
						(signal.WaitPeerTimeout * time.Duration(relinkWaitRounds+1)).Round(time.Second)))
				}
			}
		}
	}
}

// sendControl 发送一条控制指令。
func (h *HostSession) sendControl(c *proto.Control) error {
	if h.sess.Load() == nil {
		return fmt.Errorf("会话尚未建立")
	}
	pkt, err := sealEnvelope(h.sess.Load(), proto.MsgControl, h.machineCode, "viewer", c.Marshal())
	if err != nil {
		return err
	}
	return h.writeLink(pkt)
}

// SendChat 向操作员发送一条文本对话。
// toClipboard 为 true 时提示操作员把文本写入其本机剪贴板。
func (h *HostSession) SendChat(text string, toClipboard bool) error {
	return h.sendChat("host", text, toClipboard)
}

func (h *HostSession) sendChat(from, text string, toClipboard bool) error {
	if h.sess.Load() == nil || h.lk == nil {
		return fmt.Errorf("会话尚未建立")
	}
	msg := &proto.Chat{From: from, Text: text, TS: time.Now().UnixMilli(), ToClipboard: toClipboard}
	pkt, err := sealEnvelope(h.sess.Load(), proto.MsgChat, from, "viewer", msg.Marshal())
	if err != nil {
		return err
	}
	return h.writeLink(pkt)
}

// writeLink 串行写入链路（帧 / 对话共用，避免半包交错）。
// fix23：带写超时——死链上的 Write 可能永久阻塞并持有写锁，拖死 Stop。
func (h *HostSession) writeLink(pkt []byte) error {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	link := h.lk.get()
	if link == nil {
		return fmt.Errorf("链路未建立")
	}
	return writeFrameWithDeadline(link, pkt)
}

func (h *HostSession) report(err error) {
	select {
	case h.Errs <- err:
	default:
	}
}

// setViewerConnected 原子更新操作员连接状态，并在状态翻转时触发 OnViewerState 回调。
func (h *HostSession) setViewerConnected(on bool) {
	if h.viewerConnected.Swap(on) != on && h.OnViewerState != nil {
		h.OnViewerState(on)
	}
}

// ViewerConnected 返回当前操作员是否已连上（用于受助机 UI 展示连接状态）。
func (h *HostSession) ViewerConnected() bool { return h.viewerConnected.Load() }

// Done 在会话结束（主动停止 / 链路致命 / 等待重连超时放弃）时关闭，恰好一次。
// 上层（app 层）监听它把受助机从活动表移除、UI 复位「开始共享」按钮——
// 否则会话自然结束后活动表仍登记着，前端会一直卡在「共享中…」。
func (h *HostSession) Done() <-chan struct{} { return h.endCh }

// finish 会话结束收尾（恰好一次）：触发 OnEnd 回调。
func (h *HostSession) finish() {
	h.endOne.Do(func() {
		if h.OnEnd != nil {
			h.OnEnd()
		}
		// fix50：会话真正结束（主动停止 / 等待重连超时放弃）时撤销信令条目。
		// 信令侧会话记录是「长期有效」的——不撤销的话，受助机会话已死后，
		// 操作员 Pair 依旧成功（"配对成功"），随后在公钥交换处干等 60s×N 才
		// 失败，用户被迫"重新共享"才能恢复。撤销后旧会话码 Pair 立即 404，
		// 前端直接提示会话不存在；重新共享时 CreateSession 幂等重登记，互不影响。
		if h.sig != nil {
			_ = h.sig.RevokeSession(h.machineCode, h.sessionID)
		}
		// 关闭 endCh：通知上层会话已结束（活动表移除 / UI 复位按钮）。恰好一次
		// ——endOne.Do 已保证本闭包只执行一次，故关闭安全。
		close(h.endCh)
	})
}

// sessionKeepInterval 长期有效（固定）会话周期性重新登记到信令侧的间隔。
//
// fix53：由 60s 放宽到 5min。旧值每分钟一次 CreateSession 会使「机器码-建立类」
// 频控桶（mcLimit，120/小时）在长期会话挂着时被持续消耗——挂着几天就逼近上限、
// 操作员再配对即被 429 误封。重新登记只是为了「信令重启/条目过期后操作员仍能配对」，
// 5min 远小于任何过期/恢复窗口即可，没必要每分钟刷一次。
const sessionKeepInterval = 5 * time.Minute

// keepSessionRegistered 长期有效（固定）会话：周期性把本次会话重新登记到信令侧，
// 使信令服务器重启 / 条目过期后操作员仍能配对（否则 Pair 报「会话不存在」）。
// 仅 host 侧、且只在会话存活期间运行；ctx 取消即停止。CreateSession 在信令侧幂等刷新。
func (h *HostSession) keepSessionRegistered() {
	ticker := time.NewTicker(sessionKeepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			if h.sig != nil {
				_ = h.sig.CreateSession(h.machineCode, h.sessionID, h.kp.PublicBytes())
			}
		}
	}
}

// Stop 停止会话并释放资源。
func (h *HostSession) Stop() {
	h.once.Do(func() {
		h.finish()
		// 通知操作员本端已停止共享：操作员立即干净收尾并关闭独立窗口，
		// 不必卡在 keyexchange 等待对端 60s（"受控端停止后独立界面无状态"的根因）。
		// 走当前仍存活的链路下发（best-effort），随后才关闭链路。
		// fix23：限时等待——死链写入可能阻塞很久（写锁被卡住的 sendLoop 持有），
		// 停止操作本身绝不能被拖住；超时后下面的链路 Close 会立刻解除阻塞的写。
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_ = h.sendControl(&proto.Control{Kind: proto.CtrlSessionEnd})
		}()
		select {
		case <-sent:
		case <-time.After(2 * time.Second):
		}
		if h.cancel != nil {
			h.cancel()
		}
		if h.lk != nil {
			if c := h.lk.get(); c != nil {
				_ = c.Close()
			}
		}
		if h.fenc != nil {
			_ = h.fenc.Close()
		}
		if h.cap != nil {
			_ = h.cap.Close()
		}
		h.ups.mu.Lock()
		h.ups.stopped = true
		p := h.ups.pending
		h.ups.pending = nil
		h.ups.mu.Unlock()
		if p != nil {
			_ = p.Close()
		}
	})
}

// msSince 返回自 t 起经过的毫秒数（浮点，便于控制器做阈值比较）。
func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}

// relink 链路死亡后的重连：重新交换密钥（rekey）并重拨中继。
//
// 为什么必须 rekey：信令的公钥交换是「一次性配对」——keyHub 配对完成即删除条目。
// 操作员换窗口重连（如把画面从主窗口挪到独立窗口）时，新 viewer 会带着**新的
// 临时公钥**重新走一遍 keyexchange；host 若沿用旧会话密钥，新 viewer 发来的
// 首个信封就解不开。所以重连必须完整重走一次密钥交换，而不是只换链路。
//
// 时序保证旧 viewer 不会抢走新配对：操作员侧断开（关窗口）→ viewer.Stop() 关闭
// 中继连接 → host 才在这里检测到链路死亡。等 host 重新登记 keyexchange 时，
// 旧 viewer 早已停止，不会再参与配对；新 viewer 到达即与 host 配成对。
//
// 返回 false 表示会话应当结束（用户主动停止 / 等待操作员重连超时），
// 调用方（sendLoop/recvLoop）据此退出循环。redialMu 串行化并发重拨：
// sendLoop 与 recvLoop 常常同时发现链路死亡，第二个进来的人看到链路已被
// 换新（cur != dead）就直接返回 true 继续干活。
func (h *HostSession) relink(dead net.Conn) bool {
	h.redialMu.Lock()
	defer h.redialMu.Unlock()
	select {
	case <-h.ctx.Done():
		return false // 用户主动停止：不重拨
	default:
	}
	if cur := h.lk.get(); cur != nil && cur != dead {
		return true // 另一个循环已换上新链路（或热切换成功），直接继续
	}
	h.setViewerConnected(false) // 链路已死：先告知 UI 操作员已下线，而非静默无变化
	// 等待窗口：临时会话按轮次容忍（约 2 分钟上下）；长期（固定）会话按 ReconnectWindow
	//（默认 5 分钟）。**两者都有上限**——绝不允许出现「操作员早已离开、受助机却无限期
	// 停在共享中」的假活状态：用户实测就是受助端一直显示共享中，操作员却怎么都连不回来，
	// 想重新共享也失灵。窗口耗尽即结束共享（撤销信令会话），受助机 UI 复位为「未共享」。
	waitWindow := h.cfg.ReconnectWindow
	if waitWindow <= 0 {
		waitWindow = DefaultReconnectWindow
	}
	deadline := time.Now().Add(waitWindow)
	if h.cfg.Persistent {
		h.report(fmt.Errorf("操作员已断开，长期会话等待其重新连接（最长约 %s，超时将自动结束共享）",
			waitWindow.Round(time.Second)))
	} else {
		// fix51：重连容忍窗口 = (relinkWaitRounds+1) 轮 keyexchange（单轮 WaitPeerTimeout）。
		h.report(fmt.Errorf("链路断开，等待操作员重连（约 %s 内重连可自动恢复）",
			(signal.WaitPeerTimeout * time.Duration(relinkWaitRounds+1)).Round(time.Second)))
	}

	// fix24：重连整段（keyexchange + 建会话 + 拨中继）做有限次重试——
	// 瞬态错误（网络抖动 / 信令瞬时 reset）下多试几次尽量保住联通，避免一次失败就把
	// 会话变僵尸；操作员确未连上（WaitTimeout 全部轮次耗尽）或鉴权被拒（硬失败）立即放弃。
	// fix29：与 viewer.relink 对称的两条自愈规则——配对登记一次性、两端独立重试
	// 极易互相错过：a) keyexchange 等对端超时容忍 relinkWaitRounds 轮再放弃；
	// b) 换钥成功后拨中继失败先只重拨（relinkDialOnlyRounds 轮，两端 kp 固定、
	// 会话密钥确定性相同），数轮不通再重走登记，救卡在对端的等待。
	var link net.Conn
	exchanged := false // 本轮是否已完成密钥交换（成功后先只重拨中继）
	dialOnly := 0      // 已连续「只重拨」的轮数
	waitRounds := 0    // keyexchange 等对端超时已消耗的容忍轮数
	for attempt := 0; attempt < relinkRetries || h.cfg.Persistent; attempt++ {
		if attempt > 0 {
			// 退避封顶在 3 轮：长期会话的等待轮次可能成百上千，退避若随轮次线性增长，
			// 「登记公钥」的间隔会被拉到几十秒——操作员恰在间隔里连进来就会"怎么都配不上"
			//（服务端此刻没有我们的登记条目）。真正的等待本来就靠阻塞式 ExchangeKey。
			select {
			case <-h.ctx.Done():
				return false
			case <-time.After(relinkBackoff * time.Duration(min(attempt, 3))):
			}
		}
		if !exchanged {
			peerPub, err := exchangeKey(h.ctx, h.sig, h.sessionID, h.kp.PublicBytes())
			if err != nil {
				// fix52：客户端侧超时 / 网关掐断（ErrGatewayTimeout）对 relink 的
				// 公钥交换语义同「本轮没等到」，按 fix29 的旧逻辑容忍几轮再放弃。
			if errors.Is(err, signal.ErrWaitTimeout) || errors.Is(err, signal.ErrGatewayTimeout) {
				if h.cfg.Persistent {
					// 长期有效会话：操作员离线后继续等待其重连（每轮 WaitPeerTimeout≈25s），
					// 期间不自我撤销信令会话——否则离开几分钟再连会 404「会话不存在」。
					// 但等待有上限（ReconnectWindow，默认 5 分钟）：窗口耗尽即结束共享，
					// 让受助机回到「未共享」可重新发起，而不是无限期"看起来在共享"。
					waitRounds++
					if time.Now().After(deadline) {
						h.report(fmt.Errorf("长期会话等待操作员重连超时（已等待约 %s），共享已结束：如需继续协助请重新点击「开始共享」（会话 ID 不变，操作员已保存的配对信息仍可用）",
							waitWindow.Round(time.Second)))
						h.lk.dropDead(dead)
						return false
					}
					h.report(fmt.Errorf("操作员未连接，仍在等待其重新连接（剩余约 %s，可随时回来）",
						time.Until(deadline).Round(time.Second)))
					continue
				}
				// fix29：等满一个窗口没等到操作员登记，未必是它离线——它可能
				// 在上一轮已取走我们的公钥、正卡在拨中继上。多容忍几轮再放弃。
				if waitRounds < relinkWaitRounds {
					waitRounds++
					attempt-- // 容忍轮不消耗重试预算（有 waitRounds 上限，不会死循环）
					h.report(fmt.Errorf("重连等待操作员公钥超时（容忍 %d/%d 轮），继续等其重新登记", waitRounds, relinkWaitRounds))
					continue
				}
				h.report(fmt.Errorf("重连失败: %w", err))
				h.lk.dropDead(dead)
				return false
			}
				if !isTransientRelinkErr(err) {
					h.report(fmt.Errorf("重连失败: %w", err))
					h.lk.dropDead(dead)
					return false
				}
				h.report(fmt.Errorf("重连尝试 %d/%d 失败（%v），%s 后重试", attempt+1, relinkRetries, err, relinkBackoff))
				continue
			}
			// 会话可能刚好在这一刻被用户停掉（Stop 已取消 ctx）：此时绝不能用它继续
			//——否则一个已停止的实例会去刷新信令登记、拨中继，把新共享的配对偷走
			//（「重新共享有时失灵」的现场之一）。
			select {
			case <-h.ctx.Done():
				return false
			default:
			}
			sess, err := crypto.NewSession(h.kp, peerPub)
			if err != nil {
				if !isTransientRelinkErr(err) {
					h.report(fmt.Errorf("重连建会话失败: %w", err))
					h.lk.dropDead(dead)
					return false
				}
				h.report(fmt.Errorf("重连尝试 %d/%d 失败（%v），%s 后重试", attempt+1, relinkRetries, err, relinkBackoff))
				continue
			}
			h.sess.Store(sess)
			exchanged = true
			dialOnly = 0
			// 重连成功（重新配对）后重新登记信令会话：信令侧会话条目一旦被撤销
			// （受助机主动结束 / 信令服务器重启）就会消失，若不刷新，操作员回来
			// Pair 会报「会话不存在」。CreateSession 在信令侧幂等刷新（换上本轮
			// 公钥 + 续期），不影响正在进行的链路。长期会话尤其要保证这一点。
			if h.sig != nil {
				_ = h.sig.CreateSession(h.machineCode, h.sessionID, h.kp.PublicBytes())
			}
		}
		l, err := dialRelayWithRetry(h.ctx, h.cfg, h.sessionID)
		if err == nil {
			link = l
			break
		}
		if !isTransientRelinkErr(err) {
			h.report(fmt.Errorf("重连中继失败: %w", err))
			h.lk.dropDead(dead)
			return false
		}
		// fix29：先只重拨（对端可能还在中继槽位等我们）；数轮不通再重走登记。
		dialOnly++
		if dialOnly < relinkDialOnlyRounds {
			h.report(fmt.Errorf("重连尝试 %d/%d：中继暂不可达（%v），保留新密钥直接重拨", attempt+1, relinkRetries, err))
			continue
		}
		exchanged = false
		h.report(fmt.Errorf("重连尝试 %d/%d：中继多轮不可达（%v），重走登记", attempt+1, relinkRetries, err))
	}
	if link == nil {
		h.report(fmt.Errorf("重连失败：连续 %d 次重连均未成功（瞬态网络/信令抖动），会话结束", relinkRetries))
		h.lk.dropDead(dead)
		return false
	}
	old := h.lk.swap(link, channel.KindRelay, "链路断开后已自动重连（经服务器中继）")
	if old != nil {
		_ = old.Close()
	}
	h.forceKF.Store(true)      // 新链路 + 新密钥：下一帧必为整屏关键帧
	h.setViewerConnected(true) // 重连成功 ⇒ 操作员已重新连上
	h.flight.reset()           // 旧链路的在途统计全部作废
	h.rate.Reset()             // 旧链路压低的档位/延迟观测对新链路无意义
	if h.cfg.OnChannel != nil {
		h.cfg.OnChannel(channel.KindRelay, "链路断开后已自动重连")
	}
	// 重置 P2P 升级状态机并视情况重启打洞循环。
	// 防飘熔断：死链是 P2P 且在稳定观察窗（p2pStableWindow）内断掉，连续满
	// p2pFastDropMax 次——说明该拓扑下 P2P 数据面不可用（打洞握手能通≠数据面
	// 双向可达），本会话钉死中继、不再重试。否则 relink→重启打洞→速断→再
	// relink 无限循环，表现为「中继/P2P 飘来飘去、会话反复断连」（真机
	// 2026-09-30 复现）。阈值取 2 而非 1：单次速断可能只是对端正常消失重连
	//（回归 TestP2PDeadLinkRelinkAndReupgrade 的场景），连续两次速断才坐实拓扑问题。
	p2pAt := h.p2pAt.Load()
	h.p2pAt.Store(0) // 已回到中继
	if p2pAt != 0 {
		age := time.Since(time.Unix(0, p2pAt))
		if age < p2pStableWindow {
			h.p2pFastDrops++
			upgradeLog("host", fmt.Sprintf("P2P 速断 #%d（存活 %s，观察窗 %s）：累计 %d/%d",
				h.p2pFastDrops, age.Round(time.Second), p2pStableWindow, h.p2pFastDrops, p2pFastDropMax))
		} else {
			h.p2pFastDrops = 0
			upgradeLog("host", fmt.Sprintf("P2P 上次存活 %s 已超观察窗，速断计数清零", age.Round(time.Second)))
		}
	} else {
		upgradeLog("host", "P2P 未成功建立（本次未切到 P2P），无速断计数")
	}
	tripBreaker := h.p2pFastDrops >= p2pFastDropMax
	h.ups.mu.Lock()
	if tripBreaker {
		h.ups.stopped = true
		upgradeLog("host", "P2P 连续速断达阈值：疑似拓扑不支持数据面直连，本会话固定走中继，不再重试打洞")
	} else {
		h.ups.stopped = false
	}
	h.ups.busy = false
	h.ups.pending = nil
	h.ups.ack = nil
	shouldResume := !h.ups.stopped
	h.ups.mu.Unlock()
	if shouldResume {
		go h.upgradeLoop()
	}
	return true
}

// NewCode 生成一个临时会话 ID（形如 RD-1A2B3C），底层走 crypto/rand，
// 每次调用结果都不同且不可预测。
//
// 历史上这里写死了一个常量公式（恒为 RD-4c5748），导致「会话码总是不变」的
// 安全缺陷——任何拿到过一次会话码的人都能凭它长期重连。现改为委托
// identity.NewSessionID 生成随机令牌，根除该问题。
//
// 独立导出：上层（如 app）需要在启动受助机**之前**就拿到会话 ID，
// 这样 HTTP 响应可以立即返回，而不必轮询等待 Start 里的注册完成。
//
// 注意：真正的「机器身份」由 identity.MachineCode 提供（稳定、可注册），
// 本函数只负责「本次协助的临时配对令牌」。两者职责分离，详见 identity 包。
func NewCode() string {
	return identity.NewSessionID()
}
