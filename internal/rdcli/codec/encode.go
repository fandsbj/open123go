// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package codec

import (
	"bytes"
	"compress/flate"
	"errors"
	"image"
	"image/jpeg"
	"strings"
	"sync/atomic"
)

// Format 编码格式，对应 proto.Frame.Format。
type Format uint32

const (
	// FormatJPEG 有损 JPEG。浏览器用 createImageBitmap(blob) 原生解码，无需 JS 库。
	// 适合带宽紧张或画面含渐变/照片的场景。
	FormatJPEG Format = 1
	// FormatDeflate 无损 raw-deflate（不含 zlib 头）。
	// 浏览器用 new DecompressionStream("deflate-raw") 原生解码——
	// 查看日志/操作界面这类文本密集场景下，无损编码文字锐利，且纯色区域压缩比极高。
	FormatDeflate Format = 2
	// FormatH264 H.264/AVC（浏览器 WebCodecs 原生编解码，Windows/macOS 多有硬件加速）。
	// 有帧间预测，带宽远低于逐帧 JPEG，适合“看操作过程”而非“读清每一个字”。
	FormatH264 Format = 3
	// FormatH265 H.265/HEVC。同画质下比 H.264 再省 30~50% 带宽，
	// 代价是解码端必须有硬解（无硬解时浏览器会直接报不支持）。
	FormatH265 Format = 4
	// FormatVP9 VP9。免专利费、浏览器普遍支持，画质/带宽介于 H.264 与 H.265 之间，
	// 是“两端都想要视频编码但不敢赌 H.265 硬解”时的稳妥选择。
	FormatVP9 Format = 5
	// FormatRGBA 未压缩 RGBA（仅兼容旧端；新端不使用，浪费带宽）。
	FormatRGBA Format = 0
)

// IsVideo 是否为帧间预测类视频编码（H.264 / H.265 / VP9）。
//
// 视频编码与 JPEG/deflate 的差别不只是“格式不同”：编码器**有状态**，
// P 帧依赖前一个关键帧，因此不能像 JPEG 那样对脏矩形单独编码后拼接——
// 必须整帧送进编码器。调用方据此切换发送路径。
func IsVideo(f Format) bool {
	switch f {
	case FormatH264, FormatH265, FormatVP9:
		return true
	}
	return false
}

// ParseFormat 把名字解析为格式号（不区分大小写）；未知返回 0。
func ParseFormat(name string) Format {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "jpeg", "jpg":
		return FormatJPEG
	case "deflate":
		return FormatDeflate
	case "h264", "avc", "avc1":
		return FormatH264
	case "h265", "hevc", "hvc1":
		return FormatH265
	case "vp9", "vp09":
		return FormatVP9
	case "rgba":
		return FormatRGBA
	}
	return 0
}

// String 返回格式名（日志/UI 展示用）。
func (f Format) String() string {
	switch f {
	case FormatJPEG:
		return "jpeg"
	case FormatDeflate:
		return "deflate"
	case FormatH264:
		return "h264"
	case FormatH265:
		return "h265"
	case FormatVP9:
		return "vp9"
	case FormatRGBA:
		return "rgba"
	default:
		return "unknown"
	}
}

// Label 带中文说明的名字（UI 下拉用）。
func (f Format) Label() string {
	switch f {
	case FormatJPEG:
		return "JPEG（有损，带宽省）"
	case FormatH264:
		return "H.264（视频编码，兼容性最好）"
	case FormatH265:
		return "H.265/HEVC（视频编码，最省带宽）"
	case FormatVP9:
		return "VP9（视频编码，免专利）"
	case FormatRGBA:
		return "RGBA（未压缩，仅兼容旧端）"
	default:
		return "deflate（无损，文字锐利）"
	}
}

// 质量/级别取值范围（自适应控制器在此区间内调节）。
//
// MinQuality 是有损（JPEG）模式的质量地板：低于此值文字会糊到难以辨认。
// 之前取 20，网络轻微抖动就会把画质一路打到 20，表现为“JPEG 模式模糊到看不见”。
// 抬到 45 后，即便链路持续吃紧，画质也至少保持“网页级可读”，不会彻底废掉。
// 无损（deflate）模式忽略质量，不受此影响。
const (
	MinQuality = 45
	MaxQuality = 90

	// MinScale / MaxScale 降采样分母区间：1=原始，4=1/4 分辨率。
	MinScale = 1
	MaxScale = 4
)

// Encoder 帧编码器。可插拔：JPEG 与 raw-deflate 均为浏览器原生可解格式。
//
// quality 语义随实现：JPEG → 图像质量，Deflate → 忽略（无损编码器恒定用最快级别，
// 因为“流畅优先”下压缩级别升高的收益不及延迟代价；码率调节交给分辨率与帧率）。
type Encoder interface {
	// Format 对应的线上格式号。
	Format() Format
	// Name 编码器名（UI/日志）。
	Name() string
	// Lossless 是否无损。无损时自适应控制器只降帧率/分辨率，不降质量。
	Lossless() bool
	// Hardware 是否由硬件（GPU / 专用编码单元）完成。
	// 纯 Go 零 CGO 方案下恒为 false；为将来接入 Windows Media Foundation /
	// VAAPI 等平台编码器预留能力位，UI 据此如实展示“硬件加速: 否”。
	Hardware() bool
	// Encode 把 full 缓冲区中 (x,y,w,h) 区域的像素编码为独立字节流。
	// full 为整屏 RGBA（Stride=stride），矩形坐标即整屏坐标。
	// scale 为降采样分母（1=原始 2=1/2 …）；输出比特流的像素尺寸随之变小，
	// 解码端按目标矩形 W×H 拉伸绘制，故协议无需感知 scale。
	Encode(full []byte, stride, x, y, w, h, scale, quality int) ([]byte, error)
}

// NewEncoder 按格式号返回编码器；未知格式回退无损 deflate（文本锐利、解码零依赖）。
func NewEncoder(f Format) Encoder {
	switch f {
	case FormatJPEG:
		return JPEGEncoder{}
	default:
		return DeflateEncoder{}
	}
}

// Available 返回当前构建可用的全部编码器（供 UI 下拉与能力展示）。
//
// 视频编码（H.264/H.265/VP9）是否真的可用，取决于运行时有没有可用的
// 帧编码器（目前由浏览器 WebCodecs 桥提供），所以带一个 available 标记：
// 不可用时 UI 明确置灰并说明原因，而不是让用户选了才发现画面不出来。
func Available() []Encoder {
	return []Encoder{DeflateEncoder{}, JPEGEncoder{}}
}

// Capability 一种编码能力（能力协商与 UI 展示共用）。
type Capability struct {
	Format    Format
	Name      string
	Lossless  bool
	Video     bool
	Available bool // 本机当前是否真的能编码
	Reason    string
}

// Capabilities 返回全部格式及其在本机的可用情况。
//
// avail 为"当前已确认可用"的视频格式集合（由运行时探测浏览器桥得到）；
// 传 nil 表示尚未探测——此时视频格式一律标为不可用，避免 UI 承诺做不到的事。
func Capabilities(avail map[Format]bool) []Capability {
	out := []Capability{
		{Format: FormatDeflate, Name: "deflate", Lossless: true, Available: true},
		{Format: FormatJPEG, Name: "jpeg", Available: true},
	}
	reason := "尚未探测到可用编码器（需浏览器 WebCodecs 支持）"
	for _, f := range []Format{FormatH264, FormatH265, FormatVP9} {
		c := Capability{Format: f, Name: f.String(), Video: true}
		if avail != nil && avail[f] {
			c.Available = true
		} else {
			c.Reason = reason
		}
		out = append(out, c)
	}
	return out
}

// hardwareAvailable 最近一次成功打开的帧编码器是否走了硬件。
var hardwareAvailable atomic.Bool

// HardwareAccelerated 返回当前是否有硬件编码器在用。
func HardwareAccelerated() bool { return hardwareAvailable.Load() }

// noteHardware 由帧编码器在打开成功时上报是否硬件加速。
func noteHardware(hw bool) { hardwareAvailable.Store(hw) }

// ---- JPEG ----

// JPEGEncoder 基于标准库 image/jpeg 的有损编码器。
type JPEGEncoder struct{}

func (JPEGEncoder) Format() Format { return FormatJPEG }
func (JPEGEncoder) Name() string   { return "jpeg" }
func (JPEGEncoder) Lossless() bool { return false }
func (JPEGEncoder) Hardware() bool { return false }

// Encode 编码脏矩形为 JPEG。质量越高越清晰、字节越多。
func (JPEGEncoder) Encode(full []byte, stride, x, y, w, h, scale, quality int) ([]byte, error) {
	pix, dw, dh, err := Pack(full, stride, x, y, w, h, scale)
	if err != nil {
		return nil, err
	}
	quality = clampInt(quality, 1, 100)
	img := &image.RGBA{Pix: pix, Stride: dw * 4, Rect: image.Rect(0, 0, dw, dh)}
	var buf bytes.Buffer
	buf.Grow(len(pix)/8 + 1024)
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- raw-deflate（无损） ----

// DeflateEncoder 基于 compress/flate 的无损编码器，输出 raw-deflate 流。
type DeflateEncoder struct{}

func (DeflateEncoder) Format() Format { return FormatDeflate }
func (DeflateEncoder) Name() string   { return "deflate" }
func (DeflateEncoder) Lossless() bool { return true }
func (DeflateEncoder) Hardware() bool { return false }

// Encode 以 BestSpeed 级别压缩脏矩形像素（无损）。
// 用最快级别而非最高压缩比：单帧 4MB 上限下，压缩比提升带来的带宽节省
// 远不如压缩耗时对帧率的伤害明显——这正是“流畅优先”的取舍。
func (DeflateEncoder) Encode(full []byte, stride, x, y, w, h, scale, _ int) ([]byte, error) {
	pix, _, _, err := Pack(full, stride, x, y, w, h, scale)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(pix)/4 + 1024)
	fw, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(pix); err != nil {
		_ = fw.Close()
		return nil, err
	}
	if err := fw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- 像素抽取 / 降采样 ----

// Pack 把整屏缓冲 full（Stride=stride）中 (x,y,w,h) 区域抽取为紧凑 RGBA
// （Stride=dw*4），并按 scale 做盒式(box)降采样。返回紧凑像素与输出宽高。
//
// 独立导出便于测试与将来接入其它编码器（如平台硬件编码器需要裸平面）。
func Pack(full []byte, stride, x, y, w, h, scale int) ([]byte, int, int, error) {
	if scale < 1 {
		scale = 1
	}
	if w <= 0 || h <= 0 || stride <= 0 {
		return nil, 0, 0, errors.New("codec: 非法矩形")
	}
	if x < 0 || y < 0 || x+w > stride/4 || (y+h)*stride > len(full) {
		return nil, 0, 0, errors.New("codec: 矩形越界")
	}
	dw := maxInt(1, w/scale)
	dh := maxInt(1, h/scale)
	out := make([]byte, dw*dh*4)

	if scale == 1 {
		rowBytes := w * 4
		for j := 0; j < h; j++ {
			src := (y+j)*stride + x*4
			copy(out[j*rowBytes:(j+1)*rowBytes], full[src:src+rowBytes])
		}
		return out, dw, dh, nil
	}

	// 盒式降采样：对 scale×scale 邻域取平均，比最近邻更能保住文字边缘。
	inv := 1.0 / float64(scale*scale)
	for j := 0; j < dh; j++ {
		for i := 0; i < dw; i++ {
			var r, g, b, a int
			for dy := 0; dy < scale; dy++ {
				yy := y + j*scale + dy
				if yy >= y+h {
					break
				}
				base := yy*stride + (x+i*scale)*4
				for dx := 0; dx < scale; dx++ {
					xx := i*scale + dx
					if xx >= w {
						break
					}
					p := base + dx*4
					r += int(full[p])
					g += int(full[p+1])
					b += int(full[p+2])
					a += int(full[p+3])
				}
			}
			o := (j*dw + i) * 4
			out[o] = byte(float64(r) * inv)
			out[o+1] = byte(float64(g) * inv)
			out[o+2] = byte(float64(b) * inv)
			out[o+3] = byte(float64(a) * inv)
		}
	}
	return out, dw, dh, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
