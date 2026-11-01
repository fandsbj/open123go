// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux

package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"open123go/internal/x11clip"
)

// Linux 剪贴板（文本与文件列表）读写。
//
// 与 Windows / macOS 不同，Linux 没有统一的内核剪贴板 API：剪贴板由显示服务器的
// 「选区所有权」模型实现 —— 谁拥有选区谁负责在别人来取数据时把内容交出去，owner
// 一退出选区立刻失效。xclip / wl-copy 之所以写入后要 fork 常驻进程，正是这个原因。
// 因此本文件按下面的顺序取第一个可用通道：
//
//  1. 外部工具：wl-clipboard（Wayland 原生）、xclip、xsel —— 桌面常见但不保证安装；
//  2. 内建 X11 客户端（internal/x11clip，纯 Go 直连 X server，零 CGO）—— 不依赖
//     任何外部程序，覆盖「X11 桌面但没装剪贴板工具」的最小化安装；本程序本身常驻，
//     自己做选区 owner 即可，无需 fork；
//  3. 前端还有浏览器兜底（execCommand('copy') / navigator.clipboard），用于既无工具
//     也拿不到 X11 的极端情况（例如纯 Wayland 会话且未装 wl-clipboard）。
//
// 历史教训（两次都被用户撞到）：
//   - 最初按 WAYLAND_DISPLAY 二选一挑工具，装的是另一个工具的会话会永远读到空串；
//   - 随后改为探测工具，但机器上一个都没装时直接失败。
// 现在的原则是：**任何一条通道能成就成，全都不成也要给出可执行的提示**，绝不静默。
//
// 注意：终端里的 Ctrl+V 走浏览器原生粘贴手势（前端直接读 clipboardData），不经这里，
// 因此**没有任何剪贴板通道时键盘粘贴依然可用**；本文件服务于右键菜单「粘贴/复制」
// 这类没有原生手势可用的入口，以及「复制文件到远端」的文件列表读取。

const (
	// clipTimeout 单次工具调用的整体超时。X server / Wayland compositor 异常时
	// 调用可能永久阻塞，而这是在 HTTP 请求路径上，必须有上界。
	clipTimeout = 3 * time.Second
	// clipWaitDelay 进程已退出、但其 fork 出的子进程仍继承着管道时的等待上限。
	// wl-copy / xclip 写入后会 fork 一个后台进程长期持有选区，该子进程会继承
	// os/exec 创建的管道；没有 WaitDelay 时 Wait 会一直等管道关闭，导致请求永久挂起。
	clipWaitDelay = 3 * time.Second
)

// errNoClipTool 表示本机既没有剪贴板工具，也用不了内建 X11（例如纯 Wayland 会话）。
var errNoClipTool = errors.New("未找到可用的剪贴板通道")

// clipInstallHint 给用户的处理建议（前端会展示在提示条里）。
const clipInstallHint = "可安装剪贴板工具解决：X11 会话装 xclip（sudo apt install xclip），" +
	"Wayland 会话装 wl-clipboard（sudo apt install wl-clipboard）；" +
	"终端内用 Ctrl+V / Shift+Insert 粘贴不需要任何工具"

// clipTool 返回工具在本机的绝对路径；未安装返回 ""。
func clipTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// clipRead 执行一次剪贴板读取并返回其 stdout；工具不存在 / 执行失败 / 无内容时返回空串，
// 由调用方继续尝试下一个候选（不在此报错，避免把「该工具在本会话不适用」当成硬失败）。
func clipRead(name string, args ...string) string {
	p := clipTool(name)
	if p == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.WaitDelay = clipWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// clipWrite 把 text 写入剪贴板。
//
// 刻意**不捕获 stdout/stderr**：xclip / wl-copy 会 fork 出常驻进程持有选区，该子进程
// 继承我们创建的管道，一旦捕获输出，Wait 就要等它退出（只能靠 WaitDelay 兜到超时），
// 每次写入都会白等数秒。只喂 stdin 则无此问题 —— 写端由 Go 侧关闭后即可返回。
func clipWrite(name, text string, args ...string) error {
	p := clipTool(name)
	if p == "" {
		return errNoClipTool
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Stdin = strings.NewReader(text)
	cmd.WaitDelay = clipWaitDelay
	return cmd.Run()
}

// ---- 内建 X11 客户端 ----

var (
	x11Mu  sync.Mutex
	x11Cur *x11clip.Client
)

// x11Client 惰性建立内建 X11 剪贴板客户端。
//
// 连接必须常驻：选区区所有权挂在窗口上，连接一断选区就没了。因此这里缓存实例；
// 仅当连接确实断开时才重连（重连后旧的选区自然失效，属于预期行为）。
// 连接失败（无 DISPLAY、纯 Wayland、认证失败）也会被缓存，避免每次请求都白试一遍。
func x11Client() (*x11clip.Client, error) {
	x11Mu.Lock()
	defer x11Mu.Unlock()
	if x11Cur != nil && !x11Cur.Dead() {
		return x11Cur, nil
	}
	x11Cur = nil
	c, err := x11clip.Dial()
	if err != nil {
		return nil, err
	}
	// 把 X11 客户端的内部诊断接到本程序日志，便于在真机上定位问题。
	x11clip.SetLogger(func(format string, args ...any) { log.Printf("[x11clip] "+format, args...) })
	log.Printf("[clipboard] 已启用内建 X11 剪贴板（无需 wl-clipboard / xclip）")
	x11Cur = c
	return c, nil
}

func x11ReadText() (string, error) {
	c, err := x11Client()
	if err != nil {
		return "", err
	}
	return c.Read("text/plain")
}

func x11WriteText(text string) error {
	c, err := x11Client()
	if err != nil {
		return err
	}
	return c.Write(text)
}

func x11ReadURIList() (string, error) {
	c, err := x11Client()
	if err != nil {
		return "", err
	}
	return c.Read("text/uri-list")
}

// ---- 候选清单 ----

// toolReadCandidates 外部工具读取候选，按「先 Wayland 原生、再 X11」排列。
// X11 会话下 wl-paste 会立刻以「连不上 Wayland 服务」失败并落到 xclip，代价极小；
// X11 侧先 CLIPBOARD 再 PRIMARY（Linux「鼠标选中即复制」的惯例，从终端拖选出来的
// 文本往往只存在于 PRIMARY）。
func toolReadCandidates() []clipCandidate {
	return []clipCandidate{
		{tool: "wl-paste", args: []string{"--no-newline"}},
		{tool: "xclip", args: []string{"-selection", "clipboard", "-o"}},
		{tool: "xsel", args: []string{"--clipboard", "-o"}},
		{tool: "xclip", args: []string{"-selection", "primary", "-o"}},
		{tool: "xsel", args: []string{"--primary", "-o"}},
	}
}

// osClipboardText 读取 Linux 剪贴板纯文本。
func osClipboardText() (string, error) {
	cands := append(toolReadCandidates(), clipCandidate{builtin: x11ReadText})
	return resolveClipText(cands, errNoClipTool, clipTool, clipRead)
}

// setOSClipboardText 写入 Linux 剪贴板纯文本。
// 先试外部工具（Wayland 下 wl-copy 才是正解），都不行则用内建 X11 客户端。
func setOSClipboardText(text string) error {
	var lastErr error
	for _, c := range []clipCandidate{
		{tool: "wl-copy", args: []string{"--type", "text/plain"}},
		{tool: "xclip", args: []string{"-selection", "clipboard", "-i"}},
		{tool: "xsel", args: []string{"--clipboard", "-i"}},
	} {
		if clipTool(c.tool) == "" {
			continue
		}
		if err := clipWrite(c.tool, text, c.args...); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if err := x11WriteText(text); err != nil {
		lastErr = err
	} else {
		return nil
	}
	if lastErr != nil {
		return fmt.Errorf("写入系统剪贴板失败：%w。%s", lastErr, clipInstallHint)
	}
	return fmt.Errorf("写入系统剪贴板失败。%s", clipInstallHint)
}

// osClipboardFiles 读取 Linux 剪贴板中的文件/目录列表。
//
// 两种 MIME 都要试，因为不同文件管理器用的不一致：
//   - text/uri-list                  KDE Dolphin、Thunar、多数 GTK 应用
//   - x-special/gnome-copied-files   GNOME「文件」(Nautilus)，首行是 copy/cut
//
// 解析统一交给 parseURIList（非 file:// 行自动跳过，故首行 copy/cut 无影响）。
// 无文件（或所有通道都不可用）时返回 (nil, nil)：该功能失败不应干扰正常的文本复制粘贴。
func osClipboardFiles() ([]osClipFile, error) {
	cands := []clipCandidate{
		{tool: "wl-paste", args: []string{"--no-newline", "--type", "text/uri-list"}},
		{tool: "wl-paste", args: []string{"--no-newline", "--type", "x-special/gnome-copied-files"}},
		{tool: "xclip", args: []string{"-selection", "clipboard", "-t", "text/uri-list", "-o"}},
		{tool: "xclip", args: []string{"-selection", "clipboard", "-t", "x-special/gnome-copied-files", "-o"}},
		{builtin: x11ReadURIList},
	}
	for _, c := range cands {
		if c.builtin != nil {
			if s, err := c.builtin(); err == nil {
				if files := parseURIList(s); len(files) > 0 {
					return files, nil
				}
			}
			continue
		}
		if clipTool(c.tool) == "" {
			continue
		}
		if files := parseURIList(clipRead(c.tool, c.args...)); len(files) > 0 {
			return files, nil
		}
	}
	return nil, nil
}

// setOSClipboardFilesCut 把 paths 以“剪切”语义放入 Linux 系统剪贴板（文件列表）。
// 走 x-special/gnome-copied-files（首行 cut），Nautilus 等文件管理器据此移动（而非复制）
// 文件，从而“复制后就删除临时 inbox”。纯 Wayland 且未装 wl-clipboard、纯 X11 且未装
// xclip 时返回错误——此时由前端“打开接收目录”兜底手动复制。
func setOSClipboardFilesCut(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("cut\n")
	for _, p := range paths {
		// 规范 file:// URI：PathEscape 处理空格/中文/特殊字符（裸拼会让
		// Nautilus/Peony 等文件管理器拒识，粘贴无反应且无任何报错）。
		u := url.URL{Scheme: "file", Path: p}
		sb.WriteString(u.String())
		sb.WriteString("\n")
	}
	content := sb.String()
	// 优先 wl-clipboard（Wayland），其次 xclip（X11）。
	for _, tool := range []string{"wl-copy", "xclip"} {
		if clipTool(tool) == "" {
			continue
		}
		var args []string
		if tool == "xclip" {
			args = []string{"-selection", "clipboard", "-t", "x-special/gnome-copied-files"}
		} else {
			args = []string{"x-special/gnome-copied-files"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
		cmd := exec.CommandContext(ctx, clipTool(tool), args...)
		cmd.Stdin = strings.NewReader(content)
		cmd.WaitDelay = clipWaitDelay
		err := cmd.Run()
		cancel()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("写入文件剪贴板失败（%w）。%s", errNoClipTool, clipInstallHint)
}

// openFolder 在文件管理器中打开目录（剪贴板不支持平台的兜底）。
func openFolder(dir string) error {
	p := clipTool("xdg-open")
	if p == "" {
		return errors.New("未找到 xdg-open，无法打开目录")
	}
	return exec.Command(p, dir).Start()
}
