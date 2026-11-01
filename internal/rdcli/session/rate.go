// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

import (
	"fmt"
	"sync"
	"time"

	"open123go/internal/rdcli/codec"
)

// 自适应码率的取值范围与阈值。
//
// 两种取向，由 Controller.legibility 开关选择：
//
//   - 流畅优先（legibility=false，仅视频编码 H.264/H.265/VP9 默认）：降档次序
//     固定为画质 → 分辨率 → 帧率。日常运维“画面略糊可以忍、卡顿不能忍”。
//   - 清晰优先（legibility=true，帧式编码 deflate/JPEG 默认开启）：**分辨率
//     绝不降**，先只把帧率往地板压（minFPSLegible=3）；帧率到底还不够时，
//     有损编码器允许画质退到可读地板 legibleMinQuality，无损则到此为止。
//     文字可读优先于流畅度——远程运维/查看日志场景，慢一点能忍，
//     看不清不能忍（中继这类高延迟链路尤其如此）。
//
// 升档次序严格反过来（画质 → 帧率 → 分辨率），保证不会因为一次短暂抖动
// 又立刻恢复，造成“糊了又清、清了又糊”的反复横跳。
const (
	minFPS        = 6
	minFPSLegible = 3 // 清晰优先模式的帧率下限：宁可慢到 3fps，也绝不降分辨率
	maxFPS        = 30
	initFPS       = 20

	initQuality = 70

	minScale = codec.MinScale
	maxScale = codec.MaxScale

	// latencyHighMS 端到端帧延迟（受助机发出 → 操作员确认）超过此值视为链路吃力。
	latencyHighMS = 260.0
	// latencyLowMS 延迟评分里“略高”的分界（仅用于流畅度扣分）。
	latencyLowMS = 90.0
	// latencyRecoverMS 低于此值且积压/编码宽裕，才认为有余量升档。
	// 它必须高于健康链路的“固有测量底噪”：确认回传有节流（≤25ms）、
	// 帧间隔、解码耗时都计入端到端延迟，健康中继实测也有 100~160ms。
	// 阈值过低会导致“降得上去、永远回不来”——无损模式下表现为
	// 第一帧清晰、之后永远停在 1/2 分辨率（实测复现过的缺陷）。
	latencyRecoverMS = 180.0
	// backlogHighB 未确认字节超过 1MB 视为积压（约等于 1 秒的 8Mbps）。
	backlogHighB = 1 << 20
	// backlogLowB 未确认字节低于 128KB 视为通畅。
	backlogLowB = 1 << 17
	// panicLatencyMS / panicBacklogB 极端拥塞，一次降 3 档快速脱困。
	panicLatencyMS = 600.0
	panicBacklogB  = 8 << 20
	// overloadStreak 连续多少个评估窗口过载才真的降档。
	// 整屏关键帧的字节量/确认延迟是固有瞬时开销（几 MB 在途、发完才能确认），
	// 单窗口毛刺不算过载——否则每次关键帧都会把无损档位打下去一次，
	// 表现为“第一帧清晰、后续全糊”。
	overloadStreak = 2

	// adjustWindow 两次调档之间的最小间隔（滞回，避免抖动振荡）。
	adjustWindow = 700 * time.Millisecond
	// recoverStreak 连续多少次评估都“有余量”才升一档。
	recoverStreak = 3

	// kfCoolWindow 关键帧冷却时长。整屏关键帧的字节量/确认延迟是固有瞬时尖峰，
	// 其“在途积压”要等操作员逐帧确认才消化完，滞后的确认延迟也会把 latencyMS
	// 顶高。冷却窗口内据此把画质打下去纯属误判（典型表现：首帧清晰、后续一路
	// 糊到最低档），所以冷却期内不据网络指标（backlog/latency）降档，但仍允许：
	//   - 仅 CPU 过载时降帧率（不影响清晰度）；
	//   - 链路恢复时升档（画质能涨回来）。
	// 冷却窗口覆盖关键帧消化所需的调整窗口：带宽吃紧的链路上一个整屏关键帧
	// （几 MB）消化完常超过 2s，故取 4s 滤掉余波，避免降档。
	kfCoolWindow = 4 * time.Second

	// losslessScaleCap 仅当清晰度优先关闭（legibility=false）且为无损编码器时使用的
	// 降采样上限。清晰优先开启时分辨率被彻底锁定在 1（见 degrade 的 legibility 分支），
	// 此常量不再生效。保留以兼容“无损但不要求清晰优先”的边缘配置。
	losslessScaleCap = 2

	// legibleMinQuality 清晰优先模式下，有损编码器（JPEG）允许退到的画质地板。
	// 清晰优先先压帧率（低至 minFPSLegible），帧率到底还不够时，宁可让画质
	// 从 70 退到 60（仍是“人眼能看”的水准），也绝不降采样——降分辨率对
	// 文字的毁灭性远大于质量损失（实测复现：JPEG 弱链路停在低质量+高倍
	// 降采样，终端文字糊到无法辨认）。无损编码器忽略质量，不受此值影响。
	legibleMinQuality = 60
)

// RateState 当前编码参数（自适应码率的输出）。
type RateState struct {
	FPS     int // 目标帧率
	Quality int // 编码质量（JPEG 1..100；无损编码器忽略此值）
	Scale   int // 降采样分母：1=原始 2=1/2 3=1/3 4=1/4
}

// Sample 一轮发送的统计快照，是控制器唯一的输入。
type Sample struct {
	EncodeMS  float64 // 本轮采集+差分+编码+发送的总耗时
	Bytes     int     // 本轮实际发出字节数
	BacklogB  int     // 操作员尚未确认的字节（链路积压估算）
	LatencyMS float64 // 操作员确认延迟；0 表示尚无反馈
	Kbps      uint32  // 操作员实测接收码率；0 表示尚无反馈
	Frames    int     // 本轮实际发出的帧数（0=画面静止未发帧）
	KF        bool    // 本轮含整屏关键帧（其字节/延迟是固有瞬时开销，不据以降档）
}

// Telemetry 控制器最近一次观测到的链路指标（供 UI 展示）。
type Telemetry struct {
	Rate      RateState
	LatencyMS float64
	Kbps      uint32
	BacklogB  int
	EncodeMS  float64
	Level     string     // 最近一次调档动作：quality/scale/fps/quota/none
	Smooth    Smoothness // 流畅度评分（用户真正关心的那个数字）

	// 以下三项由会话层（HostSession/ViewerSession）补齐，控制器不感知链路形态。
	Channel       string // p2p | relay
	ChannelLabel  string // "P2P 直连" / "服务器中继"
	ChannelReason string // 为什么是这条通道（一句话，可直接给终端用户看）
	Codec         string // 当前实际使用的编码格式
	HWEnc         bool   // 是否硬件编码
}

// SmoothLevel 流畅度等级。
type SmoothLevel string

const (
	SmoothGood SmoothLevel = "流畅" // 感觉不到延迟，操作跟手
	SmoothFair SmoothLevel = "良好" // 轻微延迟，不影响操作
	SmoothPoor SmoothLevel = "一般" // 能看出来顿，还凑合能用
	SmoothBad  SmoothLevel = "卡顿" // 明显拖影，建议降画质/换通道
)

// Smoothness 流畅度评分：把"延迟/积压/帧率达成率/编码耗时"压成一个用户能懂的分数。
//
// 为什么需要一个分数：单独的 fps / kbps / 延迟都是工程指标，用户看不出
// "现在到底顺不顺"。而且这几个指标会互相掩盖——延迟 40ms 但操作员只渲染出 5fps，
// 体验依然很差。评分把四个维度合起来，UI 只展示一个结论 + 一句原因。
type Smoothness struct {
	Score  int         // 0..100
	Level  SmoothLevel // 由分数映射的等级
	Reason string      // 主要扣分项（一句人话）
}

// Controller 自适应码率控制器。
//
// 算法：滑动窗口式“观测—评估—调档”。每个调整窗口（adjustWindow）评估一次：
// 过载则按“画质→分辨率→帧率”降一档，有余量则连续 recoverStreak 次后反向升一档。
// 调档依据同时看端到端延迟、链路积压与编码耗时，避免只看单一指标导致误判。
type Controller struct {
	mu sync.Mutex

	fps     int
	quality int
	scale   int

	// lossless 当前编码器是否无损（deflate）。
	// 无损时 quality 对画质没有任何影响（编码器直接忽略），
	// 降档跳过 quality 档——否则白降五六档、UI 还显示"降低画质"，
	// 真正管带宽的 scale 却迟迟不动，延迟压不下来。
	lossless bool

	// legibility 清晰优先：分辨率与画质绝不降，只压帧率。
	// 无损（deflate）默认开启——文字必须锐利，宁可慢。
	// 可由 Config.Legibility 强制开启（即便走有损编码也要保字清晰）。
	legibility bool

	// overStreak 连续过载的评估窗口数（过载毛刺不降档，见 overloadStreak）。
	overStreak int

	lastAdjust time.Time
	goodStreak int
	lastLevel  string

	latencyMS float64
	kbps      uint32
	backlogB  int
	encodeMS  float64

	// viewerFps 操作员实测渲染帧率。
	// 只靠发送侧档位判断不出"实际顺不顺"：受助机按 20fps 发、
	// 操作员因链路拥塞只渲染出 6fps，这个差距只有操作员知道。
	viewerFps uint32

	// kfCoolUntil 关键帧冷却到期时刻。非零时处于冷却期，期间不据网络指标
	// 降画质（见 kfCoolWindow 注释）。零值表示未冷却。
	kfCoolUntil time.Time
	// kfBacklog 最近一次关键帧那一轮的基线积压；用于余波消化完后提前结束冷却。
	kfBacklog int

	now func() time.Time
}

// NewController 创建默认档位的控制器。
func NewController() *Controller {
	return &Controller{
		fps:       initFPS,
		quality:   initQuality,
		scale:     minScale,
		lastLevel: "none",
		now:       time.Now,
	}
}

// Reset 链路切换（中继⇄P2P / 断线重连）后回到初始档位。
//
// 旧链路上观测到的延迟/积压/降档对新链路毫无意义：P2P 直连的带宽
// 与中继完全不同，带着中继时期压到 4x/6fps 的档位切过去，用户看到
// 的还是低画质，得等恢复节流慢慢爬好几个窗口才回到 1x。直接归位。
func (c *Controller) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fps = initFPS
	c.quality = initQuality
	c.scale = minScale
	c.overStreak = 0
	c.goodStreak = 0
	c.lastAdjust = time.Time{}
	c.lastLevel = "none"
	c.latencyMS = 0
	c.kbps = 0
	c.backlogB = 0
	c.encodeMS = 0
	c.viewerFps = 0
	c.kfCoolUntil = time.Time{}
}

// State 返回当前档位。
func (c *Controller) State() RateState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

// SetLossless 声明当前编码器是否无损（deflate）。编码器切换（如视频回退）时须重设。
// 无损编码器下文字必须锐利，因此同时默认开启清晰优先（legibility）。
func (c *Controller) SetLossless(v bool) {
	c.mu.Lock()
	c.lossless = v
	c.legibility = v
	c.mu.Unlock()
}

// SetLegibility 强制开启/关闭清晰优先（分辨率锁定、只降帧率）。
// 即使走有损编码也想保字清晰时可显式开启；无损模式下由 SetLossless 自动开启，
// 调用本方法只应传入 true（false 会被后续 SetLossless(true) 再次拉起）。
func (c *Controller) SetLegibility(v bool) {
	c.mu.Lock()
	c.legibility = v
	c.mu.Unlock()
}

// Legibility 返回当前是否清晰优先（分辨率锁定、只降帧率）。
// 会话层据此决定是否允许“自适应跟随操作员画布”把分辨率压到受控端原生以下：
// 清晰优先下分辨率恒定受控端原生，绝不因操作员窗口小而收缩（兑现“分辨率绝不降”）。
func (c *Controller) Legibility() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.legibility
}

func (c *Controller) stateLocked() RateState {
	return RateState{FPS: c.fps, Quality: c.quality, Scale: c.scale}
}

// Interval 返回当前档位对应的采集间隔。
func (c *Controller) Interval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Second / time.Duration(c.fps)
}

// Observed 返回最近一次观测到的链路指标。
func (c *Controller) Observed() Telemetry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Telemetry{
		Rate:      c.stateLocked(),
		LatencyMS: c.latencyMS,
		Kbps:      c.kbps,
		BacklogB:  c.backlogB,
		EncodeMS:  c.encodeMS,
		Level:     c.lastLevel,
		Smooth:    c.smoothLocked(),
	}
}

// Smoothness 计算当前流畅度评分。
func (c *Controller) Smoothness() Smoothness {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.smoothLocked()
}

// smoothLocked 在持有锁时计算流畅度。
//
// 扣分而不是加分：默认 100 分（"没证据说不好就别说不好"），
// 每有一个指标越界就扣，并记下扣得最狠的那一项当原因——
// 用户看到的永远是"因为什么卡"，而不是一个孤零零的分数。
func (c *Controller) smoothLocked() Smoothness {
	score := 100
	type deduct struct {
		n      int
		reason string
	}
	var hits []deduct

	switch {
	case c.latencyMS > panicLatencyMS:
		hits = append(hits, deduct{45, fmt.Sprintf("端到端延迟 %.0fms 过高", c.latencyMS)})
	case c.latencyMS > latencyHighMS:
		hits = append(hits, deduct{15 + int((c.latencyMS-latencyHighMS)/340*30), fmt.Sprintf("端到端延迟 %.0fms 偏高", c.latencyMS)})
	case c.latencyMS > latencyLowMS:
		hits = append(hits, deduct{int((c.latencyMS - latencyLowMS) / 170 * 15), fmt.Sprintf("端到端延迟 %.0fms 略高", c.latencyMS)})
	}

	if c.viewerFps > 0 && c.fps > 0 {
		ratio := float64(c.viewerFps) / float64(c.fps)
		switch {
		case ratio < 0.5:
			hits = append(hits, deduct{30, fmt.Sprintf("操作员实测仅 %dfps（目标 %d）", c.viewerFps, c.fps)})
		case ratio < 0.8:
			hits = append(hits, deduct{15, fmt.Sprintf("操作员实测 %dfps 低于目标 %d", c.viewerFps, c.fps)})
		}
	}

	switch {
	case c.backlogB > panicBacklogB:
		hits = append(hits, deduct{25, "链路积压严重（大量数据未送达）"})
	case c.backlogB > backlogHighB:
		hits = append(hits, deduct{12, "链路有积压"})
	}

	budget := 1000.0 / float64(c.fps)
	if c.encodeMS > budget {
		hits = append(hits, deduct{10, fmt.Sprintf("本机编码耗时 %.1fms 超过一帧预算", c.encodeMS)})
	}

	for _, h := range hits {
		score -= h.n
	}
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	s := Smoothness{Score: score}
	switch {
	case score >= 80:
		s.Level = SmoothGood
	case score >= 60:
		s.Level = SmoothFair
	case score >= 40:
		s.Level = SmoothPoor
	default:
		s.Level = SmoothBad
	}
	worst := deduct{}
	for _, h := range hits {
		if h.n >= worst.n {
			worst = h
		}
	}
	if worst.reason == "" {
		s.Reason = "各项指标正常"
	} else {
		s.Reason = worst.reason
	}
	return s
}

// Observe 提交一轮发送统计；内部按滞回窗口决定是否真的调档。
//
// s.LatencyMS / s.Kbps 为 0 时沿用 NoteLink 记录的最新链路反馈，
// 因此调用方无反馈时不必伪造数据。
func (c *Controller) Observe(s Sample) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if s.LatencyMS > 0 {
		c.latencyMS = s.LatencyMS
	}
	if s.Kbps > 0 {
		c.kbps = s.Kbps
	}
	c.backlogB = s.BacklogB
	c.encodeMS = s.EncodeMS

	now := c.now()
	if s.KF {
		// 关键帧那一轮的字节量与确认延迟是整屏重传的固有瞬时开销，
		// 不代表链路劣化：跳过本窗口的调档评估，并进入冷却窗口，避免
		// 关键帧“在途积压/滞后延迟”的余波把画质档一路打下去
		// （“第一帧清晰、后续全糊”的根源）。见 kfCoolWindow。
		c.lastAdjust = now
		c.kfCoolUntil = now.Add(kfCoolWindow)
		c.kfBacklog = s.BacklogB
		return
	}
	if now.Sub(c.lastAdjust) < adjustWindow {
		return
	}

	// 关键帧冷却：冷却期内不据网络指标（backlog/latency）降画质，避免关键帧
	// 余波误杀清晰度；但仍保留 CPU 过载（只降帧率）与允许恢复升档。余波消化
	// 完（积压回落到关键帧基线以下且链路通畅）则提前结束冷却，恢复正常评估。
	kfCooling := now.Before(c.kfCoolUntil)
	if kfCooling && s.BacklogB < c.kfBacklog && s.BacklogB < backlogLowB {
		kfCooling = false
		c.kfCoolUntil = now
	}

	budget := 1000.0 / float64(c.fps)
	// 把过载拆成两类，方向完全不同：
	//   网络过载（延迟/积压）→ 按画质→分辨率→帧率降，压缩字节数；
	//   CPU 过载（只有编码耗时超限）→ 只降帧率，绝不动分辨率。
	// 为什么：慢机器（如单核虚拟机跑 deflate）编码跟不上时，降分辨率虽然
	// 也能省 CPU，但代价是文字发糊——用户选无损就是为了看得清；
	// 降帧率同样等比省 CPU，牺牲的只是流畅度。这是"清晰度优先"的取舍。
	netOverload := (c.latencyMS > 0 && c.latencyMS > latencyHighMS) ||
		s.BacklogB > backlogHighB
	cpuOverload := s.EncodeMS > budget*1.5
	overload := netOverload || cpuOverload
	// 冷却期内把网络过载从降档判定中剔除：关键帧余波导致的 backlog/latency
	// 尖峰不应触发降画质；真 CPU 瓶颈仍可降帧率以保清晰度。
	if kfCooling {
		overload = cpuOverload
	}
	// 恢复条件刻意放宽到"只要没过载就算有余量"：编码耗时落在
	// [budget, 1.5budget) 时既不该降（还没到降档线）也必须允许升档，
	// 否则慢机器会卡在这个死区里——分辨率降到 1/2 后永远回不去
	//（实测复现：虚拟机受控时画面长期发糊）。
	// 升降档各有 streak 门槛（recoverStreak/overloadStreak），
	// 贴着阈值轻微抖动会被抹平，不会来回横跳。
	underload := s.BacklogB < backlogLowB &&
		s.EncodeMS <= budget*1.5 &&
		(c.latencyMS == 0 || c.latencyMS < latencyRecoverMS)
	// 冷却期延迟滞后，忽略 latency 对恢复的限制，让画质能涨回来。
	if kfCooling {
		underload = s.BacklogB < backlogLowB && s.EncodeMS <= budget*1.5
	}

	switch {
	case overload:
		c.goodStreak = 0
		c.overStreak++
		panicNow := c.latencyMS > panicLatencyMS || s.BacklogB > panicBacklogB
		if !panicNow && c.overStreak < overloadStreak {
			// 单窗口过载（毛刺）：先观察一拍。推后下一个评估窗口，
			// 保证"连续过载"是按评估窗口计而不是按帧计。
			c.lastAdjust = now
			return
		}
		steps := 1
		if panicNow {
			steps = 3 // 严重拥塞：一次多降几档，先把延迟压下来
		}
		cpuOnly := cpuOverload && !netOverload
		applied := false
		for i := 0; i < steps; i++ {
			if lvl, ok := c.degrade(cpuOnly); ok {
				c.lastLevel = lvl
				applied = true
			}
		}
		if applied {
			c.lastAdjust = now
		}
	case underload:
		c.overStreak = 0
		c.goodStreak++
		if c.goodStreak >= recoverStreak {
			if lvl, ok := c.recover(); ok {
				c.lastLevel = lvl
			}
			c.goodStreak = 0
			c.lastAdjust = now
		}
	default:
		c.overStreak = 0
		c.goodStreak = 0
	}
}

// NoteLink 记录操作员回传的链路反馈（端到端延迟 / 实测码率 / 实测帧率）。
// 单独暴露是因为确认是异步到达的，与发送统计不在同一节拍上。
func (c *Controller) NoteLink(latencyMS float64, kbps uint32, viewerFps uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if latencyMS > 0 {
		c.latencyMS = latencyMS
	} else {
		c.latencyMS = 0 // 长时间无确认视为链路异常，交由积压/编码耗时判定
	}
	if kbps > 0 {
		c.kbps = kbps
	}
	c.viewerFps = viewerFps
}

// degrade 降一档；已到下限返回 false。
//
// 清晰优先（legibility=true，无损默认开启）：**分辨率与画质绝不降，只把帧率
// 往地板压**（minFPSLegible=3）。文字锐利优先于流畅度——宁可画面变慢、
// 帧率到底，也绝不把分辨率拉低到字都看不清。中继这类高延迟链路尤其如此：
// 见 latencyHighMS 触发的过载，只会把帧率压下去，分辨率始终 1（原始）。
//
// 流畅优先（legibility=false）：按"画质 → 分辨率 → 帧率"降。无损编码器
// 见 lossless/losslessScaleCap：跳过画质档，分辨率先只降到 1/2，然后降帧率，
// 最后才允许更深的降采样（保命用，清晰优先模式下这条分支不可达）。
//
// cpuOnly 表示过载 purely 来自本机编码耗时（网络指标全部正常）：
// 无论哪种取向，此时都只降帧率（等比省 CPU），分辨率一降文字就糊。
func (c *Controller) degrade(cpuOnly bool) (string, bool) {
	if c.legibility {
		// 清晰优先：分辨率（scale）绝不降。先压帧率；帧率到底还不够时，
		// 有损编码器（JPEG）允许画质退到可读地板 legibleMinQuality（仍比
		// 降采样的可读性好得多）；无损编码器忽略质量，到 fps 地板即到底。
		floor := minFPSLegible
		if cpuOnly {
			floor = minFPS // CPU 过载时允许低到通用下限
		}
		if c.fps > floor {
			c.fps -= 2
			if c.fps < floor {
				c.fps = floor
			}
			return "fps", true
		}
		if !c.lossless && c.quality > legibleMinQuality {
			c.quality -= 10
			if c.quality < legibleMinQuality {
				c.quality = legibleMinQuality
			}
			return "quality", true
		}
		return "", false // 已到地板：再慢也得看得清字（绝不降采样）
	}
	if cpuOnly && c.fps > minFPS {
		c.fps -= 2
		if c.fps < minFPS {
			c.fps = minFPS
		}
		return "fps", true
	}
	scaleCap := maxScale
	if c.lossless {
		scaleCap = losslessScaleCap
	}
	switch {
	case !c.lossless && c.quality > codec.MinQuality:
		c.quality -= 10
		if c.quality < codec.MinQuality {
			c.quality = codec.MinQuality
		}
		return "quality", true
	case c.scale < scaleCap:
		c.scale++
		return "scale", true
	case c.fps > minFPS:
		c.fps -= 2
		if c.fps < minFPS {
			c.fps = minFPS
		}
		return "fps", true
	case c.lossless && c.scale < maxScale:
		// 帧率到底还压不住积压：宁可牺牲清晰度也别让延迟爆炸。
		c.scale++
		return "scale", true
	}
	return "", false
}

// recover 按 degrade 的逆序升一档。
//
// 清晰优先模式下 scale 恒为 1，分辨率分支因不满足前提而自然跳过。
// 有损编码器（JPEG）先退出的画质（fps 到底后退到 legibleMinQuality 的那部分）
// 按逆序先恢复回 initQuality，再继续升帧率；无损编码器只有帧率一维。
func (c *Controller) recover() (string, bool) {
	switch {
	case c.legibility && !c.lossless && c.quality < initQuality:
		c.quality += 10
		if c.quality > initQuality {
			c.quality = initQuality
		}
		return "quality", true
	case c.fps < maxFPS:
		c.fps += 2
		if c.fps > maxFPS {
			c.fps = maxFPS
		}
		return "fps", true
	case !c.legibility && c.lossless && c.scale > losslessScaleCap:
		c.scale-- // 先撤保命用的深降采样，把清晰度拉回 1/2
		return "scale", true
	case !c.legibility && c.scale > minScale:
		c.scale--
		return "scale", true
	case !c.lossless && c.quality < codec.MaxQuality:
		c.quality += 10
		if c.quality > codec.MaxQuality {
			c.quality = codec.MaxQuality
		}
		return "quality", true
	}
	return "", false
}

// ---- 在途帧窗口（积压与延迟的唯一数据来源） ----

// inflightRing 环形缓冲长度：够覆盖“满帧率下发且操作员确认滞后 1 秒”的最坏情况。
const inflightRing = 256

type inflightItem struct {
	seq  uint64
	cum  int64 // 该帧发完后的累计发送字节
	sent time.Time
}

// inflight 记录已发送但未被操作员确认的帧，用于估算端到端帧延迟与链路积压。
//
// 之所以不直接问操作系统要发送队列长度：TCP 的 SIOCOUTQ 跨平台/跨传输
// （QUIC、KCP）并不统一，而“已发未确认字节”在任何传输上都可算且语义一致。
type inflight struct {
	mu       sync.Mutex
	ring     []inflightItem
	total    int64 // 累计发送字节
	ackedCum int64 // 已被确认到的累计字节位置
}

func newInflight() *inflight { return &inflight{} }

// add 记录一帧的发送。
func (w *inflight) add(seq uint64, n int, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total += int64(n)
	it := inflightItem{seq: seq, cum: w.total, sent: now}
	if len(w.ring) < inflightRing {
		w.ring = append(w.ring, it)
		return
	}
	copy(w.ring, w.ring[1:])
	w.ring[len(w.ring)-1] = it
}

// pending 返回当前未确认字节数（链路积压估算）。
func (w *inflight) pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return int(w.total - w.ackedCum)
}

// ack 处理操作员回传的确认序号，返回该帧的端到端延迟与剩余积压字节。
func (w *inflight) ack(seq uint64, now time.Time) (latencyMS float64, backlogB int, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, it := range w.ring {
		if it.seq == seq {
			if it.cum > w.ackedCum {
				w.ackedCum = it.cum
			}
			return float64(now.Sub(it.sent).Milliseconds()), int(w.total - w.ackedCum), true
		}
	}
	// 该序号已被挤出环形（确认来得太慢）：以最老一条估算，积压按剩余全量计。
	if len(w.ring) > 0 && seq >= w.ring[0].seq {
		oldest := w.ring[0]
		if oldest.cum > w.ackedCum {
			w.ackedCum = oldest.cum
		}
		return float64(now.Sub(oldest.sent).Milliseconds()), int(w.total - w.ackedCum), true
	}
	return 0, int(w.total - w.ackedCum), false
}

// reset 在会话重启（重新建立链路）时清空统计。
func (w *inflight) reset() {
	w.mu.Lock()
	w.ring = nil
	w.total = 0
	w.ackedCum = 0
	w.mu.Unlock()
}
