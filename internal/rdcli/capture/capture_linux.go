// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

package capture

import (
	"fmt"
	"os"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// x11Capturer 通过 X11（xgb 纯 Go，已依赖）采集根窗口画面。
// 无头/纯控制台场景优先用 DRM/KMS（capture_drm_linux.go），X11 作为回退（桌面合成器场景）。
//
// 为什么分条带抓取（tiling）：X11 的 GetImage 回包走 X 套接字，单条全屏回包可达数 MB，
// 部分 X 服务端会在回包过大时直接断开连接（io.EOF），表现为「XGetImage 失败: EOF」。
// 按水平条带分块抓再拼接，可把单条回包压到很小，规避该问题。
type x11Capturer struct {
	conn *xgb.Conn
	root xproto.Window
	w, h int
}

func newPlatformCapturer() (Capturer, error) {
	// 优先级必须按「会话类型」而不是「先 DRM 后 X11」：
	// 桌面会话（DISPLAY 已设置，Xorg/XWayland 在跑）一律走 X11——DRM DUMB 缓冲
	// 不含合成器画面（capture_drm_linux.go 顶部注释也这么说），且它还会尝试
	// SetCRTC 抢显示控制器：失败被静默吞掉 → 抓到的是过期/乱数据；万一成功则
	// 直接把桌面从合成器手里抢走，与 Xorg 争抢 CRTC，表现为高 CPU、画面异常、
	// 桌面卡死。DRM 只服务无头/控制台场景（DISPLAY 未设置）。
	if os.Getenv("DISPLAY") != "" {
		return newX11Capturer()
	}
	if c, err := newDRMCapturer(); err == nil {
		return c, nil
	}
	// 无 DISPLAY 且 DRM 不可用：仍尝试 X11（如 ssh -X 转发、某些自组会话），
	// 失败则把两条路径的原因一并报给上层。
	return newX11Capturer()
}

func newX11Capturer() (*x11Capturer, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, fmt.Errorf("连接 X11 失败（是否运行在 Xorg 会话？）: %w", err)
	}
	c := &x11Capturer{conn: conn}
	if err := c.resolveRoot(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// resolveRoot 取默认屏幕的根窗口与尺寸，写入接收者字段。
func (c *x11Capturer) resolveRoot() error {
	screen := xproto.Setup(c.conn).DefaultScreen(c.conn)
	root := screen.Root
	w, h := int(screen.WidthInPixels), int(screen.HeightInPixels)
	if w == 0 || h == 0 {
		return fmt.Errorf("无法获取 X11 屏幕尺寸")
	}
	c.root, c.w, c.h = root, w, h
	return nil
}

// Capture 返回全屏 RGBA。任一帧失败则重建 X 连接后重试一次（自愈）。
func (c *x11Capturer) Capture() (*Frame, error) {
	f, err := c.captureTiled()
	if err != nil {
		// 连接可能已被服务端关闭：重建后重试一次。
		if rerr := c.reconnect(); rerr != nil {
			return nil, fmt.Errorf("XGetImage 失败（重连也失败: %v）: %w", rerr, err)
		}
		f, err = c.captureTiled()
		if err != nil {
			return nil, fmt.Errorf("XGetImage 失败: %w", err)
		}
	}
	return f, nil
}

// reconnect 关闭旧连接并重新建立，刷新 root/尺寸。
func (c *x11Capturer) reconnect() error {
	if c.conn != nil {
		c.conn.Close()
	}
	conn, err := xgb.NewConn()
	if err != nil {
		return err
	}
	c.conn = conn
	return c.resolveRoot()
}

// maxStripBytes 单条 GetImage 回包上限（远小于任何 X 服务端限制），据此切条带。
const maxStripBytes = 1 * 1024 * 1024 // 1MB

// captureTiled 按水平条带分块抓全屏并拼接为一份 RGBA。
func (c *x11Capturer) captureTiled() (*Frame, error) {
	stride := c.w * 4
	rgba := make([]byte, stride*c.h)

	maxRows := maxStripBytes / stride
	if maxRows < 1 {
		maxRows = 1
	}

	y := 0
	for y < c.h {
		rows := c.h - y
		if rows > maxRows {
			rows = maxRows
		}
		cookie := xproto.GetImage(c.conn, xproto.ImageFormatZPixmap, xproto.Drawable(c.root),
			0, int16(y), uint16(c.w), uint16(rows), 0xFFFFFFFF)
		reply, err := cookie.Reply()
		if err != nil {
			return nil, fmt.Errorf("XGetImage 失败: %w", err)
		}
		data := reply.Data
		dst := y * stride
		// X11 ZPixmap（小端字节序）为 BGRX，转换为 RGBA 并强制不透明。
		for i := 0; i+4 <= len(data); i += 4 {
			b, g, r := data[i], data[i+1], data[i+2]
			rgba[dst+i], rgba[dst+i+1], rgba[dst+i+2], rgba[dst+i+3] = r, g, b, 0xFF
		}
		y += rows
	}
	return &Frame{Width: c.w, Height: c.h, Stride: stride, RGBA: rgba}, nil
}

// Size 返回采集输出尺寸。
//
// 用途：键鼠注入需要知道操作员看到的画面有多大，才能把坐标换算到真实桌面
// 像素（DPI 虚拟化或采集降采样时两者不等，不换算鼠标就会偏）。
func (c *x11Capturer) Size() (int, int) { return c.w, c.h }

func (c *x11Capturer) Close() error {
	if c.conn != nil {
		c.conn.Close()
	}
	return nil
}
