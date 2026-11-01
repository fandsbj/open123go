// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"open123go/internal/rdcli/channel"
	"open123go/internal/rdcli/crypto"
	"open123go/internal/rdcli/p2p"
	"open123go/internal/rdcli/proto"
	"open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"
)

// endReasonMaxLen 限制记录的结束原因长度，避免异常错误串撑爆内存/前端。
const endReasonMaxLen = 300

// ViewerSession 操作员会话：连到受助机，解密收到的屏幕帧并交给上层（如浏览器 canvas），
// 同时把本地键鼠输入、文本对话经端到端加密回传，并周期性回传接收统计
// 支撑受助机的自适应码率与流畅度评分。
type ViewerSession struct {
	cfg  *Config
	kp   *crypto.KeyPair
	sig  Signal
	lk   *linkHolder
	sess atomic.Pointer[crypto.Session]
	ups  upgradeState

	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	wmu      sync.Mutex // 串行化对 link 的写入（输入 / 对话 / 统计）
	redialMu sync.Mutex // 串行化链路重拨，避免 recvLoop/statsLoop 同时各拨一次

	machineCode string // 目标 host 机器码（稳定身份）
	sessionID   string // 本次会话 ID（同时是中继配对令牌）

	lastSeq   atomic.Uint64 // 已确认收到的最大帧序号
	recvBytes atomic.Uint64 // 累计接收字节（统计码率用）
	drops     atomic.Uint32 // 累计丢弃帧
	// p2pAt 当前 P2P 链路生效时刻（UnixNano；0=未在 P2P）。relink 防飘熔断依据。
	p2pAt atomic.Int64
	// p2pFastDrops P2P 连续速断计数（relink 串行路径访问，无需加锁）。
	p2pFastDrops int
	// connected 链路是否已建立（用于托盘/状态展示「已联通」）。
	connected atomic.Bool

	// 实测渲染帧率：每统计窗口内收到的帧数除以窗口时长。
	// 受助机自己算不出这个数——它只知道"我发了多少"，不知道"对方收到几帧"。
	winFrames atomic.Uint32
	curFps    atomic.Uint32
	curKbps   atomic.Uint32

	// statsKick 有新帧时由 recvLoop 非阻塞通知 statsLoop 立即回传统计。
	// 见 statsLoop 的注释：确认回传的节拍直接决定受助机测得的"端到端延迟"。
	statsKick chan struct{}

	// FrameHandler 收到一帧屏幕画面时回调（host → viewer）。渲染层据此刷新 canvas。
	FrameHandler func(*proto.Frame)
	// ChatHandler 收到受助机的文本对话时回调。
	ChatHandler func(*proto.Chat)
	// CodecHandler 收到视频编码的解码器描述（avcC/hvcC）时回调。
	// 必须在首个视频帧之前到达，渲染层据此配置 VideoDecoder。
	CodecHandler func(format uint32, desc []byte, name string)
	// Errs 异步错误通道（如链路断开、解密失败累计等）。
	Errs chan error
	// Done 在 recvLoop 退出（会话彻底结束）时关闭：app 层据此通知前端并关闭 WS，
	// 解决"受控端停止后控制端独立界面无状态"——否则要等 keyexchange 60s 超时。
	done chan struct{}

	// endMu/endReason 会话结束原因（先到先得）。app 层在 Done 之后读取，
	// 把真实原因（受助机主动停止 / 重连失败 / 对端失联）下发给前端，
	// 而不是一句笼统的"连接已断开"。
	endMu     sync.Mutex
	endReason string
}

// NewViewer 创建操作员会话。cfg.MachineCode（目标 host 机器码）与 cfg.SessionID
// （本次会话 ID，同时是中继 token）均必填——操作员从受助机处获知。
func NewViewer(cfg *Config, sig Signal) (*ViewerSession, error) {
	if cfg.MachineCode == "" {
		return nil, fmt.Errorf("viewer 会话需指定 MachineCode（目标 host 机器码）")
	}
	if cfg.SessionID == "" {
		return nil, fmt.Errorf("viewer 会话需指定 SessionID（本次会话 ID）")
	}
	kp, err := crypto.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	return &ViewerSession{
		cfg: cfg, kp: kp, sig: sig,
		Errs: make(chan error, 16),
		done: make(chan struct{}),
	}, nil
}

// Done 返回会话结束信号（recvLoop 退出即关闭）。
func (v *ViewerSession) Done() <-chan struct{} { return v.done }

// EndReason 返回会话结束原因（未记录时为空串）。先到先得：第一条致命原因胜出。
func (v *ViewerSession) EndReason() string {
	v.endMu.Lock()
	defer v.endMu.Unlock()
	return v.endReason
}

// setEndReason 记录会话结束原因（先到先得，后续覆盖被忽略）。
func (v *ViewerSession) setEndReason(reason string) {
	if reason == "" {
		return
	}
	if len(reason) > endReasonMaxLen {
		reason = reason[:endReasonMaxLen]
	}
	v.endMu.Lock()
	defer v.endMu.Unlock()
	if v.endReason == "" {
		v.endReason = reason
	}
}

// Code 返回已连接的会话 ID（兼容旧调用方）。
func (v *ViewerSession) Code() string { return v.sessionID }

// MachineCode 返回目标 host 机器码。
func (v *ViewerSession) MachineCode() string { return v.machineCode }

// SessionID 返回本次会话 ID（同时是中继 token）。
func (v *ViewerSession) SessionID() string { return v.sessionID }

// Connected 返回链路是否已建立（受助机已连上、画面可接收）。
func (v *ViewerSession) Connected() bool { return v.connected.Load() }

// Channel 当前通道类型与原因。
func (v *ViewerSession) Channel() (channel.Kind, string) {
	if v.lk == nil {
		return channel.KindRelay, "尚未建立链路"
	}
	return v.lk.info()
}

// Telemetry 返回本侧的通道与实测接收指标（供 UI 展示）。
func (v *ViewerSession) Telemetry() Telemetry {
	t := Telemetry{}
	if v.lk != nil {
		k, reason := v.lk.info()
		t.Channel = string(k)
		t.ChannelLabel = k.Label()
		t.ChannelReason = reason
	}
	t.Kbps = v.curKbps.Load()
	fps := v.curFps.Load()
	t.Codec = "接收中"
	s := Smoothness{}
	switch {
	case fps == 0:
		s = Smoothness{Score: 0, Level: SmoothBad, Reason: "尚未收到画面"}
	case fps >= 20:
		s = Smoothness{Score: 90, Level: SmoothGood, Reason: "实测 " + fpsStr(fps) + " fps"}
	case fps >= 12:
		s = Smoothness{Score: 70, Level: SmoothFair, Reason: "实测 " + fpsStr(fps) + " fps"}
	case fps >= 6:
		s = Smoothness{Score: 50, Level: SmoothPoor, Reason: "实测 " + fpsStr(fps) + " fps"}
	default:
		s = Smoothness{Score: 25, Level: SmoothBad, Reason: "实测仅 " + fpsStr(fps) + " fps"}
	}
	t.Smooth = s
	return t
}

func fpsStr(n uint32) string {
	if n >= 100 {
		return "99+"
	}
	return itoa(int(n))
}

// Start 向 hbbs 配对 → 交换 NaCl 公钥构造端到端会话 → 建立链路 → 启动接收循环。
func (v *ViewerSession) Start() error {
	if v.sig == nil {
		return fmt.Errorf("未设置信令(Signal)")
	}
	machineCode := v.cfg.MachineCode
	sessionID := v.cfg.SessionID
	v.machineCode, v.sessionID = machineCode, sessionID

	// 1) 配对：凭机器码 + 会话 ID 拿到中继 token、中继地址与 host 公钥（host 已先建会话）。
	v.notifyProgress("pair", "正在与信令服务器配对（等待受助机会话）…")
	pair, err := v.sig.Pair(machineCode, sessionID)
	if err != nil {
		// 「机器码和会话不匹配」是用户填错码，必须给出可操作的核对提示，
		// 而不是笼统的「配对失败」。以 ErrMismatch 为根，便于上层 errors.Is 识别。
		if errors.Is(err, signal.ErrMismatch) {
			return fmt.Errorf("%w：请核对受助机「远程协助」页显示的机器码与会话 ID 是否一致", signal.ErrMismatch)
		}
		return fmt.Errorf("配对失败: %w", err)
	}
	v.cfg.RelayAddr = pair.RelayAddr
	if len(pair.Stun) > 0 {
		v.cfg.Stun = pair.Stun
	} else {
		// relay 未下发 STUN（默认 Stun:nil、内置 STUN 服务关闭）时，
		// 回退到内置公共 STUN，与受助机侧 stunServers() 保持一致。
		// 否则操作员侧永远拿不到公网反射地址，跨公网 P2P 结构性打不通、
		// 只因两端不对称而被迫回落中继（fix18-A）。
		v.cfg.Stun = p2p.DefaultStun
	}

	// 2) 与 host 交换 NaCl 公钥，构造端到端加密会话（token=会话 ID）。
	//
	// fix50：公钥配对是一次性的（keyHub 配对完成即删条目），而受助端此刻可能正处在
	// 「检测死链 → relink 重新登记」的窗口里——我们第一轮登记等满一轮没等到，
	// 不代表受助端离线，它可能几秒后才重新登记。与 host.relink 的容忍轮对称
	// （relinkWaitRounds），这里也多容忍几轮：每轮超时后重新登记再等，进度实时
	// 上报（前端状态栏看得到在等第几轮，不再表现成"卡死在公钥交换"）。
	// fix51：单轮等待从 60s 收紧到 25s（避网关 504），容忍轮 2→5（约 2 分钟）。
	// 全轮耗尽才判失败，并明确提示"重新共享"，与用户实测症状（"很多次到这里
	// 连不上，需要重新共享"）对应。
	v.notifyProgress("key", "配对成功，正在交换端到端加密公钥…")
	var peerPub []byte
	for round := 0; ; round++ {
		peerPub, err = v.sig.ExchangeKey(sessionID, v.kp.PublicBytes())
		if err == nil {
			break
		}
		if errors.Is(err, signal.ErrGatewayTimeout) && round < relinkWaitRounds {
			// fix51：长轮询被网关掐断（504）等价于「本轮没等到」，重试而非判死。
			v.notifyProgress("key", fmt.Sprintf("信令网关瞬断（已重试），第 %d/%d 次继续等待受助端…", round+2, relinkWaitRounds+1))
			continue
		}
		if errors.Is(err, signal.ErrWaitTimeout) && round < relinkWaitRounds {
			v.notifyProgress("key", fmt.Sprintf("受助端尚未完成公钥登记（可能正在自动重连），第 %d/%d 次继续等待…", round+2, relinkWaitRounds+1))
			continue
		}
		if errors.Is(err, signal.ErrWaitTimeout) {
			return fmt.Errorf("公钥交换失败: %w（多轮等待均未等到受助端登记：受助端可能已停止共享或旧会话已失效，请让受助机停止后重新开始共享再连）", err)
		}
		return fmt.Errorf("公钥交换失败: %w", err)
	}
	sess, err := crypto.NewSession(v.kp, peerPub)
	if err != nil {
		return err
	}
	v.sess.Store(sess)

	// 3) 建立链路：先经中继兜底，受助机会在两端都上线后发起打洞、成功后热切换
	//    （见 upgrade.go）。开局直接打洞与提议-确认机制存在候选跨机制配对竞态，
	//    已废弃（详见 host.Start 注释）。
	v.ctx, v.cancel = context.WithCancel(context.Background())
	var link net.Conn
	if v.cfg.P2PLink != nil {
		link = v.cfg.P2PLink
		v.lk = newLinkHolder(link, channel.KindP2P, "使用外部提供的 P2P 直连")
		v.markP2PActive()
	} else {
		v.notifyProgress("relay", "正在连接服务器中继…")
		link, err = dialRelayWithRetry(v.ctx, v.cfg, pair.Token)
		if err != nil {
			return fmt.Errorf("连接中继失败: %w", err)
		}
		v.lk = newLinkHolder(link, channel.KindRelay, "先经服务器中继；受助机会自动尝试 P2P 直连")
	}
	if v.cfg.OnChannel != nil {
		k, r := v.lk.info()
		v.cfg.OnChannel(k, r)
	}

	// 4) 主动索要关键帧：受助机的差分器可能早已在跑，只发增量的话
	//    本地画布永远拼不出完整画面。
	if err := v.RequestKeyframe(); err != nil {
		return fmt.Errorf("请求关键帧失败: %w", err)
	}

	v.statsKick = make(chan struct{}, 1)
	go v.statsLoop()
	go v.heartbeat()
	go v.recvLoop()
	v.connected.Store(true) // fix24：链路已建立，供托盘「已联通」展示
	return nil
}

// heartbeat 周期向受助机发心跳：P2P/UDP 链路对端消失后读写都不会报错，
// 没有心跳 + 读超时的话操作员会永远卡在死链上（见 heartbeat.go 顶部说明）。
func (v *ViewerSession) heartbeat() {
	heartbeatLoop(v.ctx, &v.sess, "viewer", "host", v.writeLink)
}

// recvLoop 接收并解密屏幕帧，交给 FrameHandler 渲染。
func (v *ViewerSession) recvLoop() {
	defer close(v.done) // 会话真正结束：通知 app 层关闭前端 WS
	for {
		select {
		case <-v.ctx.Done():
			return
		default:
		}
		link := v.lk.get()
		if link == nil {
			return
		}
		// 所有链路统一挂读超时（死活判定靠数据静止而不是读错误）。
		//
		// 与受助机侧"只挂 P2P"不同：受助机的心跳每 3s 必达（heartbeatLoop
		// 只要会话活着就持续发送），正常链路绝不会静默超过 heartbeatTimeout——
		// 静止画面零帧也有心跳兜底。而受控端断电/拔网线/休眠造成的 TCP
		// 半开链路上，读错误永远不会来（中继与本地协议栈都察觉不到对端消失），
		// 不挂超时的话操作员会永远看着一帧死画面（"受控端失联后主控端无感知"的根因）。
		setReadDeadline(link, heartbeatTimeout)
		buf, err := transport.ReadFrame(link)
		if err != nil {
			if !v.lk.isCurrent(link) {
				continue // 链路已热切换，换新的继续读
			}
			// 升级进行中受助机切到 P2P 会主动关闭旧中继连接：此刻收到 EOF 是
			// 预期的"假死"，而非网络故障。若在切换握手的窄窗口里照常 relink，
			// 会让两端状态失配（受助机已在 P2P、操作员退回中继）——这正是
			// "重连几次后 P2P 再也打不通 / 重连后状态无变化"的偶发根因。
			// 因此这里不重连，等升级结果：成功则 lk 已切到 P2P，失败则 pending
			// 清空、下一轮再走真正的 relink。
			if v.upgradeInProgress() {
				v.waitUpgradeSettle(link)
				continue
			}
			v.report(fmt.Errorf("接收失败: %w", err))
			// 先告诉前端"失联了、正在重连"：relink 最长要等 keyexchange
			// 容忍轮数个窗口（约 2 分钟），期间绝不能让操作员对着死画面发呆。
			v.notifyReconnecting()
			// 链路死亡（网络抖动 / 受助机短暂重连）不退出：对称地重协商密钥
			// 并重拨中继，与受助机的 relink 在 keyexchange 处重新配成对。
			// 用户主动停止时 ctx 已取消，relink 返回 false，这里退出即可。
			if !v.relink(link) {
				return
			}
			continue
		}
		plain, err := v.sess.Load().Open(buf)
		if err != nil {
			continue // 丢弃无法解密的数据
		}
		env := &proto.Envelope{}
		if err := env.Unmarshal(plain); err != nil {
			continue
		}
		switch env.Type {
		case proto.MsgFrame:
			fr := &proto.Frame{}
			if err := fr.Unmarshal(env.Body); err != nil {
				v.drops.Add(1)
				continue
			}
			v.recvBytes.Add(uint64(len(plain)))
			v.lastSeq.Store(fr.Seq)
			v.winFrames.Add(1)
			if v.statsKick != nil {
				select {
				case v.statsKick <- struct{}{}:
				default: // 已有待处理通知即可，不必堆积
				}
			}
			if v.FrameHandler != nil {
				v.FrameHandler(fr)
			}
		case proto.MsgChat:
			msg := &proto.Chat{}
			if msg.Unmarshal(env.Body) == nil && v.ChatHandler != nil {
				v.ChatHandler(msg)
			}
		case proto.MsgControl:
			ctl := &proto.Control{}
			if ctl.Unmarshal(env.Body) != nil {
				continue
			}
			switch ctl.Kind {
			case proto.CtrlP2POffer:
				v.handleP2POffer()
			case proto.CtrlP2PConfirm:
				v.onP2PConfirm()
			case proto.CtrlCodecDesc:
				if v.CodecHandler != nil {
					v.CodecHandler(ctl.Format, ctl.Payload, ctl.Note)
				}
			case proto.CtrlSessionEnd:
				// 受助机主动结束共享：立即干净收尾，不要再走重连等待
				// （否则会卡在 keyexchange 等"对端"60s，独立窗口一直无状态）。
				v.setEndReason("受助机已停止共享")
				v.report(fmt.Errorf("受助机已停止共享"))
				return
			}
		}
	}
}

// statsLoop 周期性回传接收统计：确认序号用于估算端到端延迟与链路积压，
// 实测码率用于自适应码率二次校准，实测帧率用于流畅度评分。
//
// 节拍为什么重要：受助机用「确认到达时刻 - 帧发送时刻」估端到端延迟。
// 若确认固定 500ms 一拍，一帧发出后平均要再等 250ms 才被确认——测得的延迟
// 平白虚增 0~500ms，恒超受助机的降档阈值（260ms），画质档会被永久压在
// 最低档且永不恢复（用户看到的就是"画质还是很差"）。所以收到新帧要立即
// 回传（限流 100ms），500ms 兜底节拍只管码率窗口与纯静止画面。
func (v *ViewerSession) statsLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	winStart := time.Now()
	winBytes := uint64(0)
	lastSend := time.Time{}
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-ticker.C:
		case <-v.statsKick:
		}
		// 统计窗口取 2 秒而不是 500ms：低帧率下 500ms 里可能一帧都没有，
		// 算出来的 fps 会在 0 和 8 之间来回跳，用户根本读不出趋势。
		now := time.Now()
		if elapsed := now.Sub(winStart).Seconds(); elapsed >= 2 {
			frames := v.winFrames.Swap(0)
			total := v.recvBytes.Load()
			v.curFps.Store(uint32(float64(frames) / elapsed))
			v.curKbps.Store(uint32(float64(total-winBytes) * 8 / 1000 / elapsed))
			winStart, winBytes = now, total
		}

		seq := v.lastSeq.Load()
		if seq == 0 {
			continue // 还没收到任何帧，没有可确认的信息
		}
		// 立即回传也要限流：画面高速变化时最多 25ms 一条。ack 只有几十字节，
		// 这个节拍纯粹是为了削延迟测量的系统性误差——节流越长，受助机测得
		// 的“端到端延迟”虚高越多（100ms 节流时健康链路实测也会被抬到
		// 150ms+，逼近降档阈值，导致画质降得上去、回不来）。
		if now.Sub(lastSend) < 25*time.Millisecond {
			continue
		}
		lastSend = now
		pkt, err := sealEnvelope(v.sess.Load(), proto.MsgStats, "viewer", v.machineCode, (&proto.Stats{
			AckSeq: seq, Kbps: v.curKbps.Load(), Drop: v.drops.Load(), Fps: v.curFps.Load(),
		}).Marshal())
		if err != nil {
			continue
		}
		if err := v.writeLink(pkt); err != nil {
			// 写失败多半是链路已死：不在这里退出，recvLoop 会从读方向发现
			// 死亡并统一走 relink（两条循环并发重拨由 redialMu 串行化）。
			continue
		}
	}
}

// SendInput 把一个输入事件加密回传给 host（操作员 → 受助机）。
func (v *ViewerSession) SendInput(in *proto.Input) error {
	if v.sess.Load() == nil {
		return fmt.Errorf("会话尚未建立")
	}
	pkt, err := sealEnvelope(v.sess.Load(), proto.MsgInput, "viewer", v.machineCode, in.Marshal())
	if err != nil {
		return err
	}
	return v.writeLink(pkt)
}

// SendChat 向受助机发送一条文本对话。
// toClipboard 为 true 时请求受助机把文本写入其本机剪贴板（“把命令推过去”）。
func (v *ViewerSession) SendChat(text string, toClipboard bool) error {
	return v.sendChat("viewer", text, toClipboard)
}

func (v *ViewerSession) sendChat(from, text string, toClipboard bool) error {
	if v.sess.Load() == nil {
		return fmt.Errorf("会话尚未建立")
	}
	msg := &proto.Chat{From: from, Text: text, TS: time.Now().UnixMilli(), ToClipboard: toClipboard}
	pkt, err := sealEnvelope(v.sess.Load(), proto.MsgChat, from, v.machineCode, msg.Marshal())
	if err != nil {
		return err
	}
	return v.writeLink(pkt)
}

// RequestKeyframe 请求受助机补发整屏关键帧。
func (v *ViewerSession) RequestKeyframe() error {
	return v.sendControl(&proto.Control{Kind: proto.CtrlRequestKeyframe})
}

// SendResize 把操作员画布物理尺寸（CSS 像素 × devicePixelRatio）上报给受助机，
// 供其作为“软上限”自适应缩放输出（受控端以自身原生分辨率为基准）。
// 仅在受助机处于“自适应”模式时生效；受助机手动固定分辨率时会忽略。
func (v *ViewerSession) SendResize(w, hh int) error {
	if w <= 0 || hh <= 0 {
		return nil
	}
	return v.sendControl(&proto.Control{Kind: proto.CtrlResize, W: uint32(w), H: uint32(hh)})
}

// sendControl 发送一条控制指令。
func (v *ViewerSession) sendControl(c *proto.Control) error {
	if v.sess.Load() == nil {
		return fmt.Errorf("会话尚未建立")
	}
	pkt, err := sealEnvelope(v.sess.Load(), proto.MsgControl, "viewer", v.machineCode, c.Marshal())
	if err != nil {
		return err
	}
	return v.writeLink(pkt)
}

func (v *ViewerSession) writeLink(pkt []byte) error {
	v.wmu.Lock()
	defer v.wmu.Unlock()
	link := v.lk.get()
	if link == nil {
		return fmt.Errorf("链路未建立")
	}
	// fix23：带写超时——死链上的 Write 可能永久阻塞并持有写锁，拖死 Stop。
	return writeFrameWithDeadline(link, pkt)
}

func (v *ViewerSession) report(err error) {
	select {
	case v.Errs <- err:
	default:
	}
}

// notifyReconnecting 链路死亡、即将开始重连时通知上层（→ 前端状态栏）。
// 回调刻意同步调用：recvLoop 是唯一调用方，回调内部只应做一次 WS 写，
// 阻塞风险可忽略；而异步反而会让"重连中"与"已恢复"的通知乱序。
func (v *ViewerSession) notifyReconnecting() {
	if v.cfg.OnReconnecting == nil {
		return
	}
	v.cfg.OnReconnecting("与受控端的连接中断，正在自动重连…")
}

// notifyProgress 连接过程的阶段进度通知（→ 前端状态栏实时展示当前步骤）。
// Start 的各关键节点调用，让操作员在"连接中"期间看得到卡在哪一步，
// 而不是对着一句静态的「正在配对」干等 60 秒。
func (v *ViewerSession) notifyProgress(stage, msg string) {
	if v.cfg.OnProgress == nil {
		return
	}
	v.cfg.OnProgress(stage, msg)
}

// relink 链路死亡后的重连：重新配对 → 重新交换密钥（rekey）→ 重拨中继。
//
// 与受助机侧的 relink 对称：两端同时发现链路死亡、同时重走 keyexchange，
// 在信令的 keyHub 处重新配成对（谁先到谁等，后到者取走先到者的公钥），
// 然后各自拨中继，被 relay 按同一 token（= 会话码）配成一对新连接。
// 不 rekey 只换链路是不够的：重连后对端信封用旧密钥解不开。
//
// 返回 false 表示会话应当结束（用户主动停止 / 重连失败）。
func (v *ViewerSession) relink(dead net.Conn) bool {
	v.redialMu.Lock()
	defer v.redialMu.Unlock()
	select {
	case <-v.ctx.Done():
		return false // 用户主动停止：不重拨
	default:
	}
	if cur := v.lk.get(); cur != nil && cur != dead {
		return true // 另一条循环已换上新链路，直接继续
	}
	// fix24：重连整段（配对 + keyexchange + 建会话 + 拨中继）做有限次重试——
	// 瞬态错误（网络抖动 / 信令瞬时 reset）下多试几次尽量保住联通，避免一次失败就把
	// 会话变僵尸；受控端确未连上（WaitTimeout 全部轮次耗尽）或鉴权被拒（硬失败）立即放弃。
	// fix29：配对登记是一次性的，两端独立重试极易互相错过。两条自愈规则：
	//   a) 拨中继失败先只重拨（relinkDialOnlyRounds 轮）——两端 kp 固定、会话密钥
	//      确定性相同，无需换钥；数轮不通再重走整轮配对，重新登记救卡在对端的等待。
	//   b) keyexchange 等对端超时不再立即放弃，容忍 relinkWaitRounds 轮——对端可能
	//      已取走我们的公钥、正卡在拨中继上，它的下一轮整轮配对会与我们重新会合。
	v.connected.Store(false) // 链路已死，先标记断开
	var link net.Conn
	var pair *signal.PairResult
	exchanged := false // 本轮是否已完成密钥交换（成功后先只重拨中继）
	dialOnly := 0      // 已连续「只重拨」的轮数
	waitRounds := 0    // keyexchange 等对端超时已消耗的容忍轮数
	for attempt := 0; attempt < relinkRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-v.ctx.Done():
				return false
			case <-time.After(relinkBackoff * time.Duration(attempt)):
			}
		}
		if !exchanged {
			p, err := v.sig.Pair(v.machineCode, v.sessionID)
			if err != nil {
				// 「机器码和会话不匹配」是用户填错码：连接中的会话一旦被判定不匹配，
				// 必须明确告知，绝不套上「受控端可能已离线」这类误导文案（fix：远程协助报错）。
				if errors.Is(err, signal.ErrMismatch) {
					v.setEndReason("机器码和会话不匹配：连接已断开，请核对受助机显示的机器码与会话 ID 后重新连接")
					v.report(fmt.Errorf("%w：配对机器码与会话不一致", signal.ErrMismatch))
					v.lk.dropDead(dead)
					return false
				}
				if !isTransientRelinkErr(err) {
					v.setEndReason("重连失败，受控端可能已离线: " + err.Error())
					v.report(fmt.Errorf("重连失败: %w", err))
					v.lk.dropDead(dead)
					return false
				}
				v.report(fmt.Errorf("重连尝试 %d/%d 失败（%v），%s 后重试", attempt+1, relinkRetries, err, relinkBackoff))
				continue
			}
			pair = p
			if len(pair.Stun) > 0 {
				v.cfg.Stun = pair.Stun
			} else {
				// relay 未下发 STUN（默认 Stun:nil、内置 STUN 服务关闭）时，
				// 回退到内置公共 STUN，与受助机侧 stunServers() 保持一致。
				// 否则操作员侧永远拿不到公网反射地址，跨公网 P2P 结构性打不通、
				// 只因两端不对称而被迫回落中继（fix18-A）。
				v.cfg.Stun = p2p.DefaultStun
			}
			peerPub, err := v.sig.ExchangeKey(v.sessionID, v.kp.PublicBytes())
			if err != nil {
				if errors.Is(err, signal.ErrWaitTimeout) {
					// fix29：等满一个窗口仍没等到受控端登记，未必是它离线——它可能
					// 在上一轮已取走我们的公钥、此刻正卡在拨中继上（不会再登记第二次）。
					// 多容忍几轮：它的整轮配对重试会重新登记，与我们再次会合。
					if waitRounds < relinkWaitRounds {
						waitRounds++
						attempt-- // 容忍轮不消耗重试预算（有 waitRounds 上限，不会死循环）
						v.report(fmt.Errorf("重连等待受控端公钥超时（容忍 %d/%d 轮），继续等其重新登记", waitRounds, relinkWaitRounds))
						continue
					}
					v.setEndReason("受控端已失联：重连等待超时，请确认受控机在线后重新发起协助")
					v.report(fmt.Errorf("重连失败: %w", err))
					v.lk.dropDead(dead)
					return false
				}
				if !isTransientRelinkErr(err) {
					v.setEndReason("重连失败，受控端可能已离线: " + err.Error())
					v.report(fmt.Errorf("重连失败: %w", err))
					v.lk.dropDead(dead)
					return false
				}
				v.report(fmt.Errorf("重连尝试 %d/%d 失败（%v），%s 后重试", attempt+1, relinkRetries, err, relinkBackoff))
				continue
			}
			sess, err := crypto.NewSession(v.kp, peerPub)
			if err != nil {
				if !isTransientRelinkErr(err) {
					v.setEndReason("重连失败，受控端可能已离线: " + err.Error())
					v.report(fmt.Errorf("重连建会话失败: %w", err))
					v.lk.dropDead(dead)
					return false
				}
				v.report(fmt.Errorf("重连尝试 %d/%d 失败（%v），%s 后重试", attempt+1, relinkRetries, err, relinkBackoff))
				continue
			}
			v.sess.Store(sess)
			exchanged = true
			dialOnly = 0
		}
		l, err := dialRelayWithRetry(v.ctx, v.cfg, pair.Token)
		if err == nil {
			link = l
			break
		}
		if !isTransientRelinkErr(err) {
			v.setEndReason("重连失败，受控端可能已离线: " + err.Error())
			v.report(fmt.Errorf("重连中继失败: %w", err))
			v.lk.dropDead(dead)
			return false
		}
		// fix29：密钥已换好，中继只是暂时不通——先只重拨（对端可能还在中继槽位
		// 等我们）；数轮不通再重走整轮配对（重新登记，让卡在 keyexchange 等待的
		// 对端能完成配对）。绝不每轮都重走配对：那会让已配上的对端等不到我们的
		// 第二次登记，60s 后以 ErrWaitTimeout 放弃——两端永久错过（本缺陷根因）。
		dialOnly++
		if dialOnly < relinkDialOnlyRounds {
			v.report(fmt.Errorf("重连尝试 %d/%d：中继暂不可达（%v），保留新密钥直接重拨", attempt+1, relinkRetries, err))
			continue
		}
		exchanged = false
		v.report(fmt.Errorf("重连尝试 %d/%d：中继多轮不可达（%v），重走配对重新登记", attempt+1, relinkRetries, err))
	}
	if pair == nil || link == nil {
		v.setEndReason("重连失败，受控端可能已离线")
		v.report(fmt.Errorf("重连失败：连续 %d 次重连均未成功（瞬态网络/信令抖动），会话结束", relinkRetries))
		v.lk.dropDead(dead)
		return false
	}
	v.cfg.RelayAddr = pair.RelayAddr
	old := v.lk.swap(link, channel.KindRelay, "链路断开后已自动重连（经服务器中继）")
	if old != nil {
		_ = old.Close()
	}
	v.connected.Store(true) // fix24：重连成功，恢复「已联通」
	_ = v.RequestKeyframe() // 新链路没有历史画面，立即索要整屏关键帧
	// 重置 P2P 升级状态机 + 防飘熔断（与受助机侧对称，阈值 p2pFastDropMax）：
	// 死链是 P2P 且在稳定观察窗内断掉、连续满阈值 → 本会话钉死中继，不再响应
	// 升级提议；否则原样重置、继续允许受助机提议打洞。
	p2pAt := v.p2pAt.Load()
	v.p2pAt.Store(0) // 已回到中继
	if p2pAt != 0 {
		age := time.Since(time.Unix(0, p2pAt))
		if age < p2pStableWindow {
			v.p2pFastDrops++
			upgradeLog("viewer", fmt.Sprintf("P2P 速断 #%d（存活 %s，观察窗 %s）：累计 %d/%d",
				v.p2pFastDrops, age.Round(time.Second), p2pStableWindow, v.p2pFastDrops, p2pFastDropMax))
		} else {
			v.p2pFastDrops = 0
			upgradeLog("viewer", fmt.Sprintf("P2P 上次存活 %s 已超观察窗，速断计数清零", age.Round(time.Second)))
		}
	} else {
		upgradeLog("viewer", "P2P 未成功建立（本次未切到 P2P），无速断计数")
	}
	tripBreaker := v.p2pFastDrops >= p2pFastDropMax
	v.ups.mu.Lock()
	if tripBreaker {
		v.ups.stopped = true
		upgradeLog("viewer", "P2P 连续速断达阈值：疑似拓扑不支持数据面直连，本会话固定走中继，不再响应打洞提议")
	} else {
		v.ups.stopped = false
	}
	v.ups.busy = false
	v.ups.pending = nil
	v.ups.confirm = nil
	v.ups.mu.Unlock()
	if v.cfg.OnChannel != nil {
		v.cfg.OnChannel(channel.KindRelay, "链路断开后已自动重连")
	}
	return true
}

// markP2PActive 记录 P2P 链路生效时刻（开局直连 / 热切换共用）。
func (v *ViewerSession) markP2PActive() { v.p2pAt.Store(time.Now().UnixNano()) }

// Reconnect 手动触发重连：把当前链路标记为死亡并走 relink 重拨。
//
// 与 recvLoop 读错误触发的自动重连是同一个 relink 路径，区别只是触发源——
// 自动重连在「读超时/链路死亡」时发生，手动重连供前端「手动重连」按钮在画面
// 卡死但连接尚未被自动判死时主动强制重连，不必苦等自动超时（最长约 1 分钟）。
//
// 注意：close 当前链路是为了立即打断 recvLoop 的阻塞读（否则要等读超时才会
// 走 relink）；holder 仍指向旧链路，直到 relink 拨出新中继后 swap 换上新的。
// 关闭旧链路不会让 recvLoop 退出——它在检测到链路非当前后会继续读新链路。
func (v *ViewerSession) Reconnect() {
	// 先复位 P2P 升级状态机：手动重连后允许重新尝试打洞（除非已触发防飘熔断）。
	v.ups.mu.Lock()
	v.ups.busy = false
	v.ups.pending = nil
	v.ups.confirm = nil
	v.ups.mu.Unlock()
	// 立即告知前端"正在手动重连"，避免操作员对着卡死画面误以为一切正常。
	if v.cfg.OnReconnecting != nil {
		v.cfg.OnReconnecting("正在手动重连…")
	}
	dead := v.lk.get()
	if dead == nil {
		return
	}
	_ = dead.Close() // 立即中断 recvLoop 的阻塞读，让它走 relink；holder 仍指向 dead 直到 relink 换上新的
	go func() { v.relink(dead) }()
}

// upgradeInProgress 返回操作员是否正处于一次 P2P 升级尝试中（已打通、等待对端确认切换）。
// 此刻如果中继链路被对端关闭（收到 EOF），那是受助机切到 P2P 主动关旧中继引起的预期事件，
// 不应当作网络故障去重连。
func (v *ViewerSession) upgradeInProgress() bool {
	v.ups.mu.Lock()
	defer v.ups.mu.Unlock()
	return v.ups.pending != nil && !v.ups.stopped
}

// waitUpgradeSettle 在升级进行中、当前中继链路被对端关闭（收到 EOF）时阻塞，
// 直到升级完成（链路已切换到 P2P）或升级中止（pending 清空）。避免在切换握手的窄窗口
// 里把预期内的链路关闭误判为网络故障去重连。最长等 confirmWait 量级（约 12s），期间
// 会话本就处于切换停顿，阻塞 recvLoop 没有实际损失。
func (v *ViewerSession) waitUpgradeSettle(link net.Conn) {
	const tick = 50 * time.Millisecond
	for {
		select {
		case <-v.ctx.Done():
			return
		default:
		}
		if !v.lk.isCurrent(link) {
			return // 已切换到 P2P（或别的链路），继续读新链路
		}
		if !v.upgradeInProgress() {
			return // 升级中止：下一轮 recvLoop 会读到同一死的链路并走真正的 relink
		}
		time.Sleep(tick)
	}
}

// Stop 停止会话并释放资源。
func (v *ViewerSession) Stop() {
	v.once.Do(func() {
		v.connected.Store(false) // fix24：会话结束，标记断开
		// 通知受助机本端已断开：受助机据此立即停止推送并清理，不必等超时。
		// fix23：限时 best-effort——死链写入不拖住停止操作，超时后下面的
		// Close 会立刻解除阻塞的写 goroutine。
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_ = v.sendControl(&proto.Control{Kind: proto.CtrlSessionEnd})
		}()
		select {
		case <-sent:
		case <-time.After(2 * time.Second):
		}
		if v.cancel != nil {
			v.cancel()
		}
		if v.lk != nil {
			if c := v.lk.get(); c != nil {
				_ = c.Close()
			}
		}
		v.ups.mu.Lock()
		v.ups.stopped = true
		v.ups.mu.Unlock()
	})
}
