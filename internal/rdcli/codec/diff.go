// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package codec 屏幕帧差分与编码层（rdcli 的“压缩”层）。
//
// 设计目标：在纯 Go 零 CGO 前提下把“流畅优先”真正做实——
//
//  1. 帧差分（Differ）：只编码发生变化的图块（tile）。静止画面零带宽、零编码开销，
//     鼠标/键盘回传的指令因此不会被满屏像素挤在带宽里，操作手感优先。
//  2. 可插拔编码器（Encoder）：JPEG（有损，浏览器 createImageBitmap 原生解码）与
//     raw-deflate（无损，浏览器 DecompressionStream("deflate-raw") 原生解码），
//     二者皆是“浏览器现成能解”的格式，前端无需引入任何 JS 解压库。
//  3. 缩放（scale）：按自适应码率要求整数降采样，浏览器 drawImage 自动放大，
//     所以协议只需传“目标矩形”，缩放对协议透明。
//  4. 硬件加速能力位（Encoder.Hardware）：纯 Go 零 CGO 下当前恒为 false，为将来
//     接入平台硬件编码器（Windows Media Foundation / VAAPI）预留，UI 可如实展示。
//
// 帧数据在所有平台统一为 RGBA（每像素 4 字节，Stride = Width*4），
// 与 capture 包一致，故差分/编码均无需格式转换。
package codec

import "bytes"

// Rect 相对整屏左上角的像素矩形。
type Rect struct {
	X, Y, W, H int
}

// Area 返回矩形像素数。
func (r Rect) Area() int { return r.W * r.H }

// 默认图块尺寸。64×64 在 1280×800 下得到 20×13=260 个图块：
// 行级 memcmp（800 次 × 5KB）约 0.5ms，图块级二次判定只对已变化行做，
// 整体差分开销远低于一次 JPEG 编码。
const (
	DefaultTileW = 64
	DefaultTileH = 64

	// fullFrameRatio 脏面积超过整屏该比例时直接整屏发送：
	// 碎矩形过多时，协议头 + 缩放绘制的开销高于整帧。
	fullFrameRatioNum = 3
	fullFrameRatioDen = 4
)

// tileRun 一行内连续脏图块的列区间 [C0, C1)。
type tileRun struct{ C0, C1 int }

// Differ 基于图块的帧差分器。
//
// 生命周期：调用方每次采集后把整帧 RGBA 交给 Diff 即可。
// Differ 内部**持有上一帧的私有副本**（不接管调用方的缓冲区），因此采集层
// 复用同一块内存（如 DXGI staging 缓冲）也不会导致“自己比自己”而永不判脏。
// 每帧一次整屏 memcpy（1280×800 约 4MB，<1ms）换来的正确性远比省这一次拷贝值。
type Differ struct {
	tileW, tileH int

	prev         []byte // 上一帧 RGBA 私有副本
	w, h, stride int
	tx, ty       int         // 图块列数 / 行数
	allRuns      [][]tileRun // 每行的脏图块区间（跨帧复用，避免频繁分配）
	rects        []Rect      // 输出矩形（跨帧复用）
	rowMark      []bool      // 行级快筛结果（跨帧复用）
}

// NewDiffer 创建差分器；tile 尺寸 <=0 时取默认值 64×64。
func NewDiffer(tileW, tileH int) *Differ {
	if tileW <= 0 {
		tileW = DefaultTileW
	}
	if tileH <= 0 {
		tileH = DefaultTileH
	}
	return &Differ{tileW: tileW, tileH: tileH}
}

// TileSize 返回当前图块尺寸。
func (d *Differ) TileSize() (int, int) { return d.tileW, d.tileH }

// Reset 丢弃历史帧，令下一次 Diff 返回整屏关键帧。
// 操作员中途加入、画布尺寸变化或要求刷新时必须调用。
func (d *Differ) Reset() { d.prev = nil }

// Diff 计算 cur 相对上一帧的脏矩形列表。
//
// 返回 nil 表示画面与上一帧完全一致（无需发送任何数据）。
// 首次调用或 Reset 之后返回整屏单矩形（关键帧）。
// 返回的切片由 Differ 内部复用，调用方须在下次 Diff 之前使用完毕。
func (d *Differ) Diff(cur []byte, w, h, stride int) []Rect {
	if w <= 0 || h <= 0 || stride < w*4 || len(cur) < stride*h {
		return nil
	}
	need := stride * h
	// 关键帧：首帧 / Reset 后 / 尺寸变化
	if d.prev == nil || d.w != w || d.h != h || d.stride != stride || len(d.prev) != need {
		d.w, d.h, d.stride = w, h, stride
		d.prev = make([]byte, need)
		copy(d.prev, cur[:need])
		d.ensureTiles(w, h)
		return []Rect{{X: 0, Y: 0, W: w, H: h}}
	}

	prev := d.prev
	tx, ty := d.tx, d.ty

	// 1) 行级快筛：整行 memcmp（h 次），大部分静止帧在此止步
	for y := 0; y < h; y++ {
		off := y*stride + 0
		d.rowMark[y] = !bytes.Equal(prev[off:off+w*4], cur[off:off+w*4])
	}

	// 2) 图块级判定：只对已变化行细分到图块列
	dirtyArea := 0
	for r := 0; r < ty; r++ {
		runs := d.allRuns[r][:0]
		y0 := r * d.tileH
		y1 := minInt(y0+d.tileH, h)
		rowHas := false
		for y := y0; y < y1; y++ {
			if d.rowMark[y] {
				rowHas = true
				break
			}
		}
		if !rowHas {
			d.allRuns[r] = runs
			continue
		}
		runStart := -1
		for c := 0; c < tx; c++ {
			x0 := c * d.tileW
			x1 := minInt(x0+d.tileW, w)
			blockDirty := false
			for y := y0; y < y1; y++ {
				if !d.rowMark[y] {
					continue // 该行整体相同，无需细分
				}
				off0 := y*stride + x0*4
				off1 := y*stride + x1*4
				if !bytes.Equal(prev[off0:off1], cur[off0:off1]) {
					blockDirty = true
					break
				}
			}
			if blockDirty {
				dirtyArea += (x1 - x0) * (y1 - y0)
				if runStart < 0 {
					runStart = c
				}
			} else if runStart >= 0 {
				runs = append(runs, tileRun{runStart, c})
				runStart = -1
			}
		}
		if runStart >= 0 {
			runs = append(runs, tileRun{runStart, tx})
		}
		d.allRuns[r] = runs
	}

	d.prev = append(d.prev[:0], cur[:need]...)

	// 3) 碎矩形过多 → 整屏关键帧（成本更低，且让操作员拿到一致状态）
	if dirtyArea*int(fullFrameRatioDen) >= w*h*int(fullFrameRatioNum) {
		return []Rect{{X: 0, Y: 0, W: w, H: h}}
	}

	// 4) 垂直合并：相邻行脏区间完全相同则合并成一个高矩形
	d.rects = d.rects[:0]
	for r := 0; r < ty; {
		runs := d.allRuns[r]
		if len(runs) == 0 {
			r++
			continue
		}
		y0 := r * d.tileH
		r2 := r + 1
		for r2 < ty && sameRuns(d.allRuns[r2], runs) {
			r2++
		}
		y1 := minInt(r2*d.tileH, h)
		for _, run := range runs {
			x0 := run.C0 * d.tileW
			x1 := minInt(run.C1*d.tileW, w)
			d.rects = append(d.rects, Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		}
		r = r2
	}
	if len(d.rects) == 0 {
		return nil // 空切片也要归一成 nil，调用方以 nil 判定“无需发送”
	}
	return d.rects
}

// ensureTiles 在整屏尺寸变化时重建图块网格与复用缓冲。
func (d *Differ) ensureTiles(w, h int) {
	d.tx = (w + d.tileW - 1) / d.tileW
	d.ty = (h + d.tileH - 1) / d.tileH
	if cap(d.rowMark) < h {
		d.rowMark = make([]bool, h)
	}
	d.rowMark = d.rowMark[:h]
	if cap(d.allRuns) < d.ty {
		d.allRuns = make([][]tileRun, d.ty)
	}
	d.allRuns = d.allRuns[:d.ty]
	for i := range d.allRuns {
		if cap(d.allRuns[i]) < d.tx {
			d.allRuns[i] = make([]tileRun, 0, d.tx)
		}
		d.allRuns[i] = d.allRuns[i][:0]
	}
}

// sameRuns 判断两组脏区间是否逐项相同（用于垂直合并）。
func sameRuns(a, b []tileRun) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
