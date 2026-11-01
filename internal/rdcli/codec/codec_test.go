// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

import (
	"bytes"
	"compress/flate"
	"image/jpeg"
	"io"
	"testing"
)

// newBuf 构造纯色 RGBA 帧缓冲（Stride = w*4）。
func newBuf(w, h int, r, g, b byte) []byte {
	buf := make([]byte, w*h*4)
	for i := 0; i+4 <= len(buf); i += 4 {
		buf[i], buf[i+1], buf[i+2], buf[i+3] = r, g, b, 0xff
	}
	return buf
}

// fillRect 在 Stride=stride 的缓冲里填充矩形。
func fillRect(buf []byte, stride, x, y, w, h int, r, g, b byte) {
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			p := j*stride + i*4
			buf[p], buf[p+1], buf[p+2] = r, g, b
		}
	}
}

func TestDifferKeyframeAndNoChange(t *testing.T) {
	const w, h = 128, 128
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 10, 10, 10)

	r := d.Diff(buf, w, h, stride)
	if len(r) != 1 || r[0] != (Rect{X: 0, Y: 0, W: w, H: h}) {
		t.Fatalf("首帧应为整屏关键帧，实际 %+v", r)
	}
	if r := d.Diff(buf, w, h, stride); r != nil {
		t.Fatalf("画面未变化应返回 nil，实际 %+v", r)
	}
}

func TestDifferSingleTile(t *testing.T) {
	const w, h = 128, 128
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 10, 10, 10)
	_ = d.Diff(buf, w, h, stride) // 关键帧

	fillRect(buf, stride, 5, 5, 15, 15, 200, 0, 0)
	r := d.Diff(buf, w, h, stride)
	if len(r) != 1 || r[0] != (Rect{X: 0, Y: 0, W: 64, H: 64}) {
		t.Fatalf("期望仅左上图块脏，实际 %+v", r)
	}
	// 再取一次应为空（已记录新状态）
	if r := d.Diff(buf, w, h, stride); r != nil {
		t.Fatalf("重复帧应为 nil，实际 %+v", r)
	}
}

func TestDifferVerticalMerge(t *testing.T) {
	const w, h = 128, 128
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 0, 0, 0)
	_ = d.Diff(buf, w, h, stride)

	// 同一图块列、跨越两行图块的变化 → 应垂直合并成一个高矩形
	fillRect(buf, stride, 5, 5, 15, 120, 255, 255, 255)
	r := d.Diff(buf, w, h, stride)
	if len(r) != 1 || r[0] != (Rect{X: 0, Y: 0, W: 64, H: 128}) {
		t.Fatalf("期望垂直合并为 {0,0,64,128}，实际 %+v", r)
	}
}

func TestDifferTwoSeparateRunsInOneRow(t *testing.T) {
	const w, h = 192, 64
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 0, 0, 0)
	_ = d.Diff(buf, w, h, stride)

	// 第 0 列与第 2 列图块各改一处，中间列不动 → 两个独立矩形
	fillRect(buf, stride, 1, 1, 5, 5, 1, 1, 1)
	fillRect(buf, stride, 129, 1, 5, 5, 2, 2, 2)
	r := d.Diff(buf, w, h, stride)
	want := []Rect{{X: 0, Y: 0, W: 64, H: 64}, {X: 128, Y: 0, W: 64, H: 64}}
	if len(r) != len(want) {
		t.Fatalf("期望 2 个矩形，实际 %+v", r)
	}
	for i := range want {
		if r[i] != want[i] {
			t.Fatalf("第 %d 个矩形不符：期望 %+v 实际 %+v", i, want[i], r[i])
		}
	}
}

func TestDifferCollapsesToFullWhenMostlyChanged(t *testing.T) {
	const w, h = 256, 256
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 0, 0, 0)
	_ = d.Diff(buf, w, h, stride)

	// 覆盖 200x200：脏图块占比 ≥3/4 → 收敛为整屏关键帧
	fillRect(buf, stride, 0, 0, 200, 200, 7, 7, 7)
	r := d.Diff(buf, w, h, stride)
	if len(r) != 1 || r[0] != (Rect{X: 0, Y: 0, W: w, H: h}) {
		t.Fatalf("大范围变化应整屏发送，实际 %+v", r)
	}
}

// TestDifferSameBufferReuse 锁死一个关键正确性约定：采集层复用同一块缓冲
// （就地改写）时，差分器必须仍能判脏——内部持有私有副本而非别名。
func TestDifferSameBufferReuse(t *testing.T) {
	const w, h = 64, 64
	stride := w * 4
	d := NewDiffer(32, 32)
	buf := newBuf(w, h, 1, 1, 1)
	_ = d.Diff(buf, w, h, stride)
	if r := d.Diff(buf, w, h, stride); r != nil {
		t.Fatalf("同缓冲第二次不应判脏，实际 %+v", r)
	}
	fillRect(buf, stride, 0, 0, 4, 4, 9, 9, 9) // 就地改写
	r := d.Diff(buf, w, h, stride)
	if len(r) == 0 {
		t.Fatal("就地改写同一缓冲必须被检测到（别名 bug）")
	}
}

func TestDifferResetForcesKeyframe(t *testing.T) {
	const w, h = 64, 64
	stride := w * 4
	d := NewDiffer(64, 64)
	buf := newBuf(w, h, 3, 3, 3)
	_ = d.Diff(buf, w, h, stride)
	d.Reset()
	r := d.Diff(buf, w, h, stride)
	if len(r) != 1 || r[0] != (Rect{X: 0, Y: 0, W: w, H: h}) {
		t.Fatalf("Reset 后应重新整屏，实际 %+v", r)
	}
}

func TestDifferRejectsBadInput(t *testing.T) {
	d := NewDiffer(64, 64)
	if r := d.Diff(nil, 0, 0, 0); r != nil {
		t.Fatalf("非法输入应返回 nil，实际 %+v", r)
	}
	// len 不足
	if r := d.Diff(make([]byte, 10), 64, 64, 256); r != nil {
		t.Fatalf("缓冲过短应返回 nil，实际 %+v", r)
	}
}

func TestPackIdentityAndScale(t *testing.T) {
	const w, h = 8, 8
	stride := w * 4
	buf := newBuf(w, h, 0, 0, 0)
	fillRect(buf, stride, 0, 0, 4, 4, 100, 200, 50)

	// 1) scale=1：原样抽取
	pix, dw, dh, err := Pack(buf, stride, 0, 0, 4, 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	if dw != 4 || dh != 4 || len(pix) != 4*4*4 {
		t.Fatalf("scale=1 尺寸错误 dw=%d dh=%d len=%d", dw, dh, len(pix))
	}
	if pix[0] != 100 || pix[1] != 200 || pix[2] != 50 {
		t.Fatalf("scale=1 像素错误 %v", pix[:4])
	}

	// 2) scale=2：盒式平均（4×4 纯色 → 2×2 仍是同色）
	pix, dw, dh, err = Pack(buf, stride, 0, 0, 4, 4, 2)
	if err != nil {
		t.Fatal(err)
	}
	if dw != 2 || dh != 2 || len(pix) != 2*2*4 {
		t.Fatalf("scale=2 尺寸错误 dw=%d dh=%d len=%d", dw, dh, len(pix))
	}
	for i := 0; i+4 <= len(pix); i += 4 {
		if pix[i] != 100 || pix[i+1] != 200 || pix[i+2] != 50 {
			t.Fatalf("scale=2 盒式平均结果错误 %v", pix[i:i+4])
		}
	}

	// 3) 越界必须报错
	if _, _, _, err := Pack(buf, stride, 0, 0, w+1, h, 1); err == nil {
		t.Fatal("越界矩形应报错")
	}
	if _, _, _, err := Pack(buf, stride, -1, 0, 4, 4, 1); err == nil {
		t.Fatal("负坐标应报错")
	}
}

func TestDeflateEncoderRoundTripLossless(t *testing.T) {
	const w, h = 64, 64
	stride := w * 4
	buf := newBuf(w, h, 20, 30, 40)
	fillRect(buf, stride, 5, 7, 11, 13, 200, 100, 0)

	enc := DeflateEncoder{}
	out, err := enc.Encode(buf, stride, 0, 0, w, h, 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	fr := flate.NewReader(bytes.NewReader(out))
	defer fr.Close()
	got, err := io.ReadAll(fr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, buf) {
		t.Fatalf("无损编码后像素不一致：len %d vs %d", len(got), len(buf))
	}
	if !enc.Lossless() || enc.Format() != FormatDeflate || enc.Hardware() {
		t.Fatalf("Deflate 能力位错误: lossless=%v format=%v hw=%v", enc.Lossless(), enc.Format(), enc.Hardware())
	}
}

func TestDeflateEncoderScales(t *testing.T) {
	const w, h = 32, 32
	stride := w * 4
	buf := newBuf(w, h, 5, 5, 5)
	out, err := (DeflateEncoder{}).Encode(buf, stride, 0, 0, w, h, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	fr := flate.NewReader(bytes.NewReader(out))
	defer fr.Close()
	got, err := io.ReadAll(fr)
	if err != nil {
		t.Fatal(err)
	}
	want := (w / 2) * (h / 2) * 4
	if len(got) != want {
		t.Fatalf("scale=2 解压后应为 %d 字节，实际 %d", want, len(got))
	}
}

func TestJPEGEncoderDecodable(t *testing.T) {
	const w, h = 48, 32
	stride := w * 4
	buf := newBuf(w, h, 120, 60, 30)

	out, err := (JPEGEncoder{}).Encode(buf, stride, 0, 0, w, h, 1, 70)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("JPEG 不可解码: %v", err)
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Fatalf("JPEG 尺寸错误 %dx%d", b.Dx(), b.Dy())
	}

	// 带缩放
	out, err = (JPEGEncoder{}).Encode(buf, stride, 0, 0, w, h, 2, 70)
	if err != nil {
		t.Fatal(err)
	}
	if img, err = jpeg.Decode(bytes.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != w/2 || b.Dy() != h/2 {
		t.Fatalf("JPEG scale=2 尺寸错误 %dx%d", b.Dx(), b.Dy())
	}
}

func TestEncoderRegistry(t *testing.T) {
	if NewEncoder(FormatJPEG).Format() != FormatJPEG {
		t.Fatal("NewEncoder(JPEG) 错误")
	}
	if NewEncoder(Format(99)).Lossless() != true {
		t.Fatal("未知格式应回退无损 deflate")
	}
	if len(Available()) < 2 {
		t.Fatal("应至少有两个可用编码器")
	}
	// 纯 Go 块编码器（deflate/jpeg）恒非硬件。
	// HardwareAccelerated() 是进程级标记，反映"当前是否有视频编码器走了硬件"
	// （由 WebCodecs 桥上报），同包其它用例可能已置位，这里先复位再断言。
	for _, e := range Available() {
		if e.Hardware() {
			t.Fatalf("纯 Go 编码器 %s 不应宣称硬件加速", e.Name())
		}
	}
	noteHardware(false)
	if HardwareAccelerated() {
		t.Fatal("纯 Go 实现不应宣称硬件加速")
	}
	noteHardware(true)
	if !HardwareAccelerated() {
		t.Fatal("视频编码器上报硬件后应能查到")
	}
	noteHardware(false) // 复位，避免污染后续用例
	if FormatJPEG.String() != "jpeg" || FormatDeflate.String() != "deflate" {
		t.Fatal("格式名错误")
	}
}
