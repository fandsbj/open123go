// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"open123go/internal/config"
)

// TestClipboardSetGet 验证剪贴板的 set/get 与覆盖语义。
func TestClipboardSetGet(t *testing.T) {
	c := NewClipboard()
	if items, _ := c.Get(); len(items) != 0 {
		t.Fatalf("初始剪贴板应为空")
	}
	c.Set([]clipItem{
		{Session: "s1", Path: "/etc/hosts", IsDir: false},
		{Session: "s1", Path: "/var/log", IsDir: true},
	}, true)
	items, cut := c.Get()
	if len(items) != 2 {
		t.Fatalf("期望 2 条，实际 %d", len(items))
	}
	if !cut {
		t.Fatalf("应为 cut=true")
	}
	// 再次 set 应覆盖而非追加
	c.Set([]clipItem{{Session: "s2", Path: "/tmp", IsDir: true}}, false)
	items, cut = c.Get()
	if len(items) != 1 || items[0].Session != "s2" || cut {
		t.Fatalf("set 应覆盖旧内容: %+v cut=%v", items, cut)
	}
}

// TestLocalListAndDownload 验证本地目录列举与文件/目录下载（zip）。
func TestLocalListAndDownload(t *testing.T) {
	a := &App{cfg: &config.Config{}, clip: NewClipboard()}

	// 构造临时本地目录：a.txt 与 sub/b.txt
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.txt"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 列举
	req := httptest.NewRequest(http.MethodGet, "/api/local/ls?path="+dir, nil)
	rec := httptest.NewRecorder()
	a.handleLocalList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ls 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !bytes.Contains([]byte(body), []byte("a.txt")) || !bytes.Contains([]byte(body), []byte("sub")) {
		t.Fatalf("ls 结果缺少条目: %s", body)
	}

	// 目录 zip 下载
	req = httptest.NewRequest(http.MethodGet, "/api/local/download?path="+dir, nil)
	rec = httptest.NewRecorder()
	a.handleLocalDownload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("download 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("目录下载应为 zip，实际 %s", ct)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("zip 解析失败: %v", err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["a.txt"] || !names["sub/b.txt"] {
		t.Fatalf("zip 内容缺失: %v", names)
	}
	// 校验内容可读
	for _, f := range zr.File {
		if f.Name == "a.txt" {
			rc, _ := f.Open()
			data, _ := io.ReadAll(rc)
			rc.Close()
			if string(data) != "hello" {
				t.Fatalf("a.txt 内容错误: %s", data)
			}
		}
	}
}

// localListResp 是 /api/local/ls 的响应结构（仅测试用，字段与前端消费一致）。
type localListResp struct {
	Path     string       `json:"path"`
	Sep      string       `json:"sep"`
	Platform string       `json:"platform"`
	Parent   string       `json:"parent"`
	IsRoot   bool         `json:"is_root"`
	Entries  []localEntry `json:"entries"`
}

// TestLocalListCrossPlatformFields 验证本机目录列举回传的跨平台字段：
// sep 为本机分隔符、每条目携带可直接使用的绝对 path、parent/is_root 正确。
// 回归场景：前端曾硬编码 "\" 拼接本地路径，导致 Linux 下点击子目录报
// "open /home/<user>\go: no such file or directory"。
func TestLocalListCrossPlatformFields(t *testing.T) {
	a := &App{cfg: &config.Config{}, clip: NewClipboard()}
	dir := t.TempDir()
	sub := filepath.Join(dir, "子目录")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	ls := func(p string) localListResp {
		rec := httptest.NewRecorder()
		a.handleLocalList(rec, httptest.NewRequest(http.MethodGet, "/api/local/ls?path="+p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("ls(%s) 状态码 %d: %s", p, rec.Code, rec.Body.String())
		}
		var out localListResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("ls 响应解析失败: %v (%s)", err, rec.Body.String())
		}
		return out
	}

	got := ls(dir)
	if got.Sep != string(filepath.Separator) {
		t.Fatalf("sep 应为本机分隔符 %q，实际 %q", string(filepath.Separator), got.Sep)
	}
	if got.Platform != runtime.GOOS {
		t.Fatalf("platform 应为 %q，实际 %q", runtime.GOOS, got.Platform)
	}
	if got.IsRoot {
		t.Fatalf("临时目录不应被判为文件系统根: %+v", got)
	}
	if got.Parent != filepath.Dir(dir) {
		t.Fatalf("parent 应为 %q，实际 %q", filepath.Dir(dir), got.Parent)
	}
	if len(got.Entries) != 2 {
		t.Fatalf("期望 2 个条目，实际 %d: %+v", len(got.Entries), got.Entries)
	}
	// 关键断言：条目 path 必须是本机分隔符拼出的绝对路径，前端可直接使用
	for _, e := range got.Entries {
		want := filepath.Join(dir, e.Name)
		if e.Path != want {
			t.Fatalf("条目 %q 的 path 应为 %q，实际 %q（分隔符错误会导致子目录无法进入）", e.Name, want, e.Path)
		}
		if !strings.HasPrefix(e.Path, got.Sep) && runtime.GOOS != "windows" {
			t.Fatalf("条目 path 应为绝对路径: %q", e.Path)
		}
	}

	// 进入子目录：其 parent 应为上一层目录，且条目 path 以本机分隔符连接
	subResp := ls(sub)
	if subResp.Parent != filepath.Clean(dir) {
		t.Fatalf("子目录 parent 应为 %q，实际 %q", dir, subResp.Parent)
	}
}

// TestLocalParent 验证上级目录与根判定（POSIX 与 Windows 均成立）。
func TestLocalParent(t *testing.T) {
	dir := t.TempDir()
	up, isRoot := localParent(dir)
	if isRoot {
		t.Fatalf("临时目录不应为根: %s", dir)
	}
	if up != filepath.Dir(filepath.Clean(dir)) {
		t.Fatalf("上级应为 %q，实际 %q", filepath.Dir(dir), up)
	}

	root := "/"
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(dir) + `\`
	}
	if up, isRoot = localParent(root); !isRoot || up != "" {
		t.Fatalf("文件系统根 %q 应返回 (\"\", true)，实际 (%q, %v)", root, up, isRoot)
	}
	if up, isRoot = localParent(filepath.Clean(root)); !isRoot {
		t.Fatalf("Clean 后的根应仍判为根: (%q, %v)", up, isRoot)
	}
}

// TestClipboardOSText 验证系统剪贴板文本读写端点。
//
// 回归背景：前端曾用 navigator.clipboard.readText() 读取剪贴板做终端粘贴，WebView2 会
// 弹出「想要 查看复制到剪贴板的文本和图像 [阻止][允许]」的原生权限框（glaze v0.0.26
// 未暴露 PermissionRequested 钩子，无法自动放行）。改由后端原生读写后，该弹窗不再出现。
// 本测试确保端点契约成立；具体读写能力依赖所在平台（Windows 原生 API / Linux
// wl-clipboard|xclip / macOS pbcopy|pbpaste），平台工具缺失时只校验响应形状。
func TestClipboardOSText(t *testing.T) {
	a := &App{cfg: &config.Config{}, clip: NewClipboard()}

	// 读：永远 200，且必须是合法 JSON（失败时带 error 字段而非 500）
	rec := httptest.NewRecorder()
	a.handleClipboardOSText(rec, httptest.NewRequest(http.MethodGet, "/api/clipboard/os-text", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET os-text 状态码应为 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Text  string `json:"text"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET os-text 响应非法: %v (%s)", err, rec.Body.String())
	}

	// 写：平台无剪贴板工具时可能 500（如 Linux 缺 xclip）；能写则回读应一致。
	//
	// 回读带重试：系统剪贴板是**全局共享资源**，桌面会话里别的进程（或前一个测试进程
	// 退出时的清理）可能在「写入」与「回读」之间把它抢走/清空，表现为偶发读到空串。
	// 因此只对「回读为空」重试（重新写入再读一次）；一旦读到**非空但内容不符**，
	// 立即失败——那是真的写错了，不是竞态。
	const want = "123go 剪贴板自测 § 中文与 emoji ✅"
	body, _ := json.Marshal(map[string]string{"text": want})
	writeClip := func() (int, string) {
		rec := httptest.NewRecorder()
		a.handleSetClipboardOSText(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/os-text", bytes.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	if code, msg := writeClip(); code != http.StatusOK {
		t.Skipf("当前平台不支持写入系统剪贴板（%d: %s），跳过回读断言", code, msg)
	}

	const attempts = 5
	for i := 0; i < attempts; i++ {
		rec = httptest.NewRecorder()
		a.handleClipboardOSText(rec, httptest.NewRequest(http.MethodGet, "/api/clipboard/os-text", nil))
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("回读 os-text 响应非法: %v (%s)", err, rec.Body.String())
		}
		if got.Error != "" {
			t.Skipf("回读失败（%s），跳过一致断言", got.Error)
		}
		if got.Text == want {
			return // 一致，通过
		}
		if got.Text != "" {
			t.Fatalf("剪贴板回读不一致（读到非空但内容不同，非竞态）:\n want %q\n got  %q", want, got.Text)
		}
		if i == attempts-1 {
			t.Fatalf("剪贴板回读始终为空（%d 次重试）：可能被其他进程持续占用或清空；want %q", attempts, want)
		}
		time.Sleep(100 * time.Millisecond)
		if code, msg := writeClip(); code != http.StatusOK {
			t.Fatalf("重试时写入系统剪贴板失败（%d: %s）", code, msg)
		}
	}
}

// TestClipboardOSTextMissingTool 验证「没有任何剪贴板工具」时的错误语义。
//
// 背景：Linux 上剪贴板依赖外部程序（wl-clipboard / xclip / xsel），最小安装或容器里
// 可能一个都没有。旧实现此时静默返回空串，用户看到的现象是「按了粘贴毫无反应且没有
// 任何提示」，无法定位原因。现在必须返回带安装指引的错误。仅在 linux 下有意义。
func TestClipboardOSTextMissingTool(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅 Linux 依赖外部剪贴板工具")
	}
	// 把 PATH 指向空目录，使 LookPath 找不到任何剪贴板工具
	t.Setenv("PATH", t.TempDir())
	t.Setenv("WAYLAND_DISPLAY", "")

	a := &App{cfg: &config.Config{}, clip: NewClipboard()}
	rec := httptest.NewRecorder()
	a.handleClipboardOSText(rec, httptest.NewRequest(http.MethodGet, "/api/clipboard/os-text", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET os-text 状态码应为 200（错误经 error 字段返回），实际 %d", rec.Code)
	}
	var got struct {
		Text  string `json:"text"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应非法: %v (%s)", err, rec.Body.String())
	}
	if got.Error == "" {
		t.Fatalf("缺少剪贴板工具时必须返回 error（否则前端无法提示），实际 %s", rec.Body.String())
	}
	if !strings.Contains(got.Error, "wl-clipboard") || !strings.Contains(got.Error, "xclip") {
		t.Fatalf("错误信息应给出可执行的安装指引，实际 %q", got.Error)
	}

	// 写入同样要明确报错，而不是静默成功
	body, _ := json.Marshal(map[string]string{"text": "hi"})
	rec = httptest.NewRecorder()
	a.handleSetClipboardOSText(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/os-text", bytes.NewReader(body)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("无剪贴板工具时写入应返回 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestParseURIList 验证「复制的文件列表」两种格式的解析。
//
// 背景：Linux 各文件管理器写入剪贴板的 MIME 不统一 —— KDE Dolphin/Thunar 等用
// text/uri-list，GNOME「文件」(Nautilus) 用 x-special/gnome-copied-files（首行多一个
// copy/cut）。parseURIList 只取 file:// 行，从而同时吃下两种格式。
// 解析逻辑放在平台无关文件里，因此本用例在 Windows/macOS/Linux 都会跑。
func TestParseURIList(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub dir 中文") // 含空格与非 ASCII，验证百分号解码
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// file:// + 空格转义（其余字符保持原样，PathUnescape 对未转义内容是无操作）
	uri := func(p string) string { return "file://" + strings.ReplaceAll(p, " ", "%20") }

	t.Run("text/uri-list 多行+注释+CRLF", func(t *testing.T) {
		raw := "# 这是注释\r\n" + uri(file) + "\r\n" + uri(sub) + "\r\n"
		got := parseURIList(raw)
		if len(got) != 2 {
			t.Fatalf("应解析出 2 项，实际 %d: %+v", len(got), got)
		}
		if got[0].Path != file || got[0].IsDir {
			t.Fatalf("第 1 项应为普通文件 %q，实际 %+v", file, got[0])
		}
		if got[1].Path != sub || !got[1].IsDir {
			t.Fatalf("第 2 项应为目录 %q（空格/中文需正确解码），实际 %+v", sub, got[1])
		}
	})

	t.Run("GNOME x-special/gnome-copied-files 首行 copy", func(t *testing.T) {
		got := parseURIList("copy\n" + uri(sub) + "\n")
		if len(got) != 1 || got[0].Path != sub || !got[0].IsDir {
			t.Fatalf("应跳过 copy 首行并解析出目录 %q，实际 %+v", sub, got)
		}
		if got := parseURIList("cut\n"); got != nil {
			t.Fatalf("只有操作类型、无 file:// 行时应返回 nil，实际 %+v", got)
		}
	})

	t.Run("空输入与不存在的路径", func(t *testing.T) {
		if got := parseURIList(""); got != nil {
			t.Fatalf("空输入应返回 nil，实际 %+v", got)
		}
		missing := filepath.Join(dir, "不存在.txt")
		got := parseURIList(uri(missing) + "\n")
		if len(got) != 1 || got[0].Path != missing || got[0].IsDir {
			t.Fatalf("不存在的路径也应保留（IsDir=false，交由上传阶段报错），实际 %+v", got)
		}
	})
}

// TestResolveClipText 验证剪贴板多通道回退决策 —— 这是「Linux 粘贴没反应」的回归用例。
//
// 两次真实报障：① 旧实现只按 WAYLAND_DISPLAY 二选一（Wayland → wl-paste，否则 → xclip），
// 装的是另一个工具时会永远读到空串并静默失败；② 改为探测工具后，机器上三个工具一个都没装
// 时仍然失败。现在除了外部工具还接了**内建 X11 客户端**，本用例用假实现覆盖整段决策。
func TestResolveClipText(t *testing.T) {
	cands := []clipCandidate{
		{tool: "wl-paste", args: []string{"--no-newline"}},
		{tool: "xclip", args: []string{"-selection", "clipboard", "-o"}},
		{tool: "xsel", args: []string{"--clipboard", "-o"}},
	}
	notInstalled := errors.New("未安装剪贴板工具")
	// lookup 依据 installed 返回工具路径；read 记录调用顺序。
	mk := func(installed map[string]bool, out map[string]string, calls *[]string) (
		func(string) string, func(string, ...string) string) {
		lookup := func(n string) string {
			if installed[n] {
				return "/usr/bin/" + n
			}
			return ""
		}
		read := func(n string, _ ...string) string {
			*calls = append(*calls, n)
			return out[n]
		}
		return lookup, read
	}

	t.Run("前一个工具已装但读空，回退到下一个并成功", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{"wl-paste": true, "xclip": true},
			map[string]string{"wl-paste": "", "xclip": "来自 X11 CLIPBOARD 的文本"}, &calls)
		got, err := resolveClipText(cands, notInstalled, lookup, read)
		if err != nil {
			t.Fatalf("应成功读到文本，实际报错 %v", err)
		}
		if got != "来自 X11 CLIPBOARD 的文本" {
			t.Fatalf("应返回第二个候选的文本，实际 %q", got)
		}
		// 命中即短路：不应再白白调用 xsel
		if seq := strings.Join(calls, ","); seq != "wl-paste,xclip" {
			t.Fatalf("调用顺序应为 wl-paste,xclip（命中即停），实际 %q", seq)
		}
	})

	t.Run("未安装的工具直接跳过", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{"xsel": true},
			map[string]string{"xsel": "只有 xsel 装了"}, &calls)
		got, err := resolveClipText(cands, notInstalled, lookup, read)
		if err != nil || got != "只有 xsel 装了" {
			t.Fatalf("应只调用已安装的 xsel 并拿到文本，实际 %q / %v", got, err)
		}
		if seq := strings.Join(calls, ","); seq != "xsel" {
			t.Fatalf("只应调用 xsel，实际 %q", seq)
		}
	})

	t.Run("一个工具都没有则报错（而不是静默空串）", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{}, nil, &calls)
		got, err := resolveClipText(cands, notInstalled, lookup, read)
		if !errors.Is(err, notInstalled) {
			t.Fatalf("应返回 notInstalled 错误，实际 %q / %v", got, err)
		}
		if len(calls) != 0 {
			t.Fatalf("无可用工具时不应调用任何命令，实际 %v", calls)
		}
	})

	t.Run("工具可用但选区为空 → 非错误（只是没文本）", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{"xclip": true}, map[string]string{}, &calls)
		got, err := resolveClipText(cands, notInstalled, lookup, read)
		if err != nil {
			t.Fatalf("空选区不应报错（前端据此提示「没有文本」），实际 %v", err)
		}
		if got != "" {
			t.Fatalf("空选区应返回空串，实际 %q", got)
		}
	})

	// 以下覆盖「内建实现」（Linux 上是不依赖任何外部程序的 X11 客户端）。
	builtinCands := func(f func() (string, error)) []clipCandidate {
		return append(append([]clipCandidate(nil), cands...), clipCandidate{builtin: f})
	}

	t.Run("一个工具都没装 → 回退到内建实现并成功", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{}, nil, &calls)
		used := 0
		got, err := resolveClipText(builtinCands(func() (string, error) {
			used++
			return "内建 X11 读到的文本", nil
		}), notInstalled, lookup, read)
		if err != nil || got != "内建 X11 读到的文本" {
			t.Fatalf("应回退到内建实现，实际 %q / %v", got, err)
		}
		if used != 1 {
			t.Fatalf("内建实现应被调用 1 次，实际 %d", used)
		}
		if len(calls) != 0 {
			t.Fatalf("无工具时不应执行任何外部命令，实际 %v", calls)
		}
	})

	t.Run("内建实现也失败（如没有 DISPLAY）→ 带出真实原因", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{}, nil, &calls)
		noDisplay := errors.New("empty display string")
		got, err := resolveClipText(builtinCands(func() (string, error) { return "", noDisplay }),
			notInstalled, lookup, read)
		if !errors.Is(err, noDisplay) {
			t.Fatalf("应返回内建实现的错误（前端据此提示并尝试浏览器兜底），实际 %q / %v", got, err)
		}
	})

	t.Run("有工具可用时内建实现失败不影响结论（选区为空）", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{"xclip": true}, map[string]string{}, &calls)
		got, err := resolveClipText(builtinCands(func() (string, error) {
			return "", errors.New("X11 连接已断开")
		}), notInstalled, lookup, read)
		if err != nil || got != "" {
			t.Fatalf("有工具可用即说明「选区为空」，不应因内建实现报错而升级为错误：%q / %v", got, err)
		}
	})

	t.Run("工具读空后仍可回退到内建实现", func(t *testing.T) {
		var calls []string
		lookup, read := mk(map[string]bool{"xclip": true}, map[string]string{}, &calls)
		got, err := resolveClipText(builtinCands(func() (string, error) {
			return "PRIMARY 里的选中文本", nil
		}), notInstalled, lookup, read)
		if err != nil || got != "PRIMARY 里的选中文本" {
			t.Fatalf("工具读空后应继续尝试内建实现，实际 %q / %v", got, err)
		}
	})
}
