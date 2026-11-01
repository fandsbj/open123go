// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"open123go/internal/config"
)

// newSettingsHandler 构造使用临时 HOME 的 App 与路由（避免污染真实 ~/.123go）。
func newSettingsHandler(t *testing.T) (*App, http.Handler) {
	t.Helper()
	isolateHome(t)
	a := &App{cfg: &config.Config{}, clip: NewClipboard()}
	return a, a.Handler()
}

func doJSON(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// TestSettingsThemeRoundTrip 验证风格主题的读取 / 保存 / 非法值拒绝 / 重新加载持久化。
func TestSettingsThemeRoundTrip(t *testing.T) {
	_, h := newSettingsHandler(t)

	type settingsResp struct {
		Theme string `json:"theme"`
	}
	decode := func(rec *httptest.ResponseRecorder) settingsResp {
		t.Helper()
		var s settingsResp
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("解析响应失败: %v（原文 %s）", err, rec.Body.String())
		}
		return s
	}

	// 未设置时返回默认主题
	if rec := doJSON(h, http.MethodGet, "/api/settings", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings 状态码 = %d", rec.Code)
	} else if got := decode(rec).Theme; got != ThemeDefault {
		t.Fatalf("默认主题应为 %q，实际 %q", ThemeDefault, got)
	}

	// 逐个保存合法主题
	for _, th := range []string{"light", "midnight", "contrast"} {
		rec := doJSON(h, http.MethodPost, "/api/settings", `{"theme":"`+th+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("保存主题 %s 应成功，实际 %d（%s）", th, rec.Code, rec.Body.String())
		}
		if got := decode(rec).Theme; got != th {
			t.Fatalf("响应主题应为 %q，实际 %q", th, got)
		}
	}

	// 非法主题必须被拒绝，且不改变已保存的值
	if rec := doJSON(h, http.MethodPost, "/api/settings", `{"theme":"__hack__"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法主题应返回 400，实际 %d", rec.Code)
	}
	if got := decode(doJSON(h, http.MethodGet, "/api/settings", "")).Theme; got != "contrast" {
		t.Fatalf("非法请求后主题应保持不变（contrast），实际 %q", got)
	}

	// 落盘校验：配置文件里确实写入了 theme
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("重新加载配置失败: %v", err)
	}
	if cfg.Theme != "contrast" {
		t.Fatalf("配置文件中主题应为 contrast，实际 %q", cfg.Theme)
	}

	// 大小写与空白归一化
	if rec := doJSON(h, http.MethodPost, "/api/settings", `{"theme":"  MIDNIGHT  "}`); rec.Code != http.StatusOK {
		t.Fatalf("带空白的大写主题应被接受，实际 %d", rec.Code)
	} else if got := decode(rec).Theme; got != "midnight" {
		t.Fatalf("主题应归一化为 midnight，实际 %q", got)
	}
}

func TestNormalizeTheme(t *testing.T) {
	cases := map[string]string{
		"":         ThemeDefault,
		"deep":     "deep",
		" LIGHT ":  "light",
		"unknown":  ThemeDefault,
		"Midnight": "midnight",
		"graphite": "graphite",
		"__hack__": ThemeDefault,
	}
	for in, want := range cases {
		if got := normalizeTheme(in); got != want {
			t.Errorf("normalizeTheme(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestSettingsLocalPathRoundTrip 验证「上次使用的本机目录」的读取 / 保存 / 校验 / 局部更新语义。
func TestSettingsLocalPathRoundTrip(t *testing.T) {
	_, h := newSettingsHandler(t)

	type resp struct {
		Theme          string `json:"theme"`
		LocalPath      string `json:"local_path"`
		LocalPathValid bool   `json:"local_path_valid"`
	}
	get := func() resp {
		t.Helper()
		rec := doJSON(h, http.MethodGet, "/api/settings", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/settings 状态码 = %d", rec.Code)
		}
		var s resp
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("解析响应失败: %v（原文 %s）", err, rec.Body.String())
		}
		return s
	}
	post := func(body string) *httptest.ResponseRecorder {
		return doJSON(h, http.MethodPost, "/api/settings", body)
	}

	// 首次运行：无记录，前端据此回落到用户主目录
	if s := get(); s.LocalPath != "" || s.LocalPathValid {
		t.Fatalf("首次运行应为空记录且 valid=false，实际 %+v", s)
	}

	// 保存一个存在的目录 → 再次读取应命中且可用
	dir := t.TempDir()
	rec := post(`{"local_path":` + jsonString(dir) + `}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存本机目录应成功，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	s := get()
	if s.LocalPath != filepath.Clean(dir) {
		t.Fatalf("本机目录应为 %q，实际 %q", filepath.Clean(dir), s.LocalPath)
	}
	if !s.LocalPathValid {
		t.Fatalf("已存在的目录应 valid=true: %+v", s)
	}

	// 落到磁盘：重启后（config.Load）仍能取回，且不覆盖主题
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("重新加载配置失败: %v", err)
	}
	if cfg.LocalPath != filepath.Clean(dir) {
		t.Fatalf("配置文件中 local_path 应为 %q，实际 %q", filepath.Clean(dir), cfg.LocalPath)
	}

	// 局部更新：只改主题时 local_path 必须保持不变
	if rec := post(`{"theme":"light"}`); rec.Code != http.StatusOK {
		t.Fatalf("仅更新主题应成功，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if s = get(); s.LocalPath != filepath.Clean(dir) || s.Theme != "light" {
		t.Fatalf("仅更新主题后 local_path 不应变化: %+v", s)
	}

	// 目录被删除后仍保留记录，但 valid=false（前端提示并回落主目录）
	gone := filepath.Join(dir, "not-exist")
	if rec := post(`{"local_path":` + jsonString(gone) + `}`); rec.Code != http.StatusOK {
		t.Fatalf("保存不存在的目录应被接受（便于临时未挂载的路径恢复），实际 %d", rec.Code)
	}
	if s = get(); s.LocalPath != filepath.Clean(gone) || s.LocalPathValid {
		t.Fatalf("不存在的目录应保留记录且 valid=false，实际 %+v", s)
	}

	// 相对路径必须拒绝
	for _, bad := range []string{`{"local_path":"relative/dir"}`, `{"local_path":"   "}`, `{"local_path":"."}`, `{"local_path":".."}`} {
		if rec := post(bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d", bad, rec.Code)
		}
	}

	// 空串表示清除（回到缺省主目录）
	if rec := post(`{"local_path":""}`); rec.Code != http.StatusOK {
		t.Fatalf("清空本机目录应成功，实际 %d", rec.Code)
	}
	if s = get(); s.LocalPath != "" || s.LocalPathValid {
		t.Fatalf("清空后应回到首次运行状态，实际 %+v", s)
	}

	// 无任何字段的请求应被拒绝
	if rec := post(`{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("空请求体应返回 400，实际 %d", rec.Code)
	}
}

// jsonString 生成 JSON 字符串字面量（Windows 路径含反斜杠，必须转义）。
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestUsableDir 验证「目录当前是否可用」的判定（记录保留语义的前提）。
func TestUsableDir(t *testing.T) {
	dir := t.TempDir()
	if !usableDir(dir) {
		t.Fatalf("已存在目录应判定为可用: %s", dir)
	}
	if usableDir("") {
		t.Fatalf("空路径应判定为不可用")
	}
	if usableDir(filepath.Join(dir, "not-exist")) {
		t.Fatalf("不存在的路径应判定为不可用")
	}
	// 存在但是文件（不是目录）→ 不可用
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if usableDir(file) {
		t.Fatalf("普通文件应判定为不可用")
	}
}

// TestLocalListUsesSavedDir 验证 /api/local/ls 不带 path 时的默认目录：
// 「上次使用的本机目录（仍可用）→ 用户主目录」，且**任何情况下都不清除记录**
// （清除会让暂时未挂载的目录永久丢失，用户看到的现象就是「启动永远回到主目录」）。
func TestLocalListUsesSavedDir(t *testing.T) {
	_, h := newSettingsHandler(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("取用户主目录失败: %v", err)
	}

	listPath := func(t *testing.T) string {
		t.Helper()
		rec := doJSON(h, http.MethodGet, "/api/local/ls", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("ls 状态码 %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v（原文 %s）", err, rec.Body.String())
		}
		return filepath.Clean(resp.Path)
	}
	savedPath := func(t *testing.T) string {
		t.Helper()
		var s struct {
			LocalPath string `json:"local_path"`
		}
		rec := doJSON(h, http.MethodGet, "/api/settings", "")
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("解析 settings 失败: %v", err)
		}
		return s.LocalPath
	}

	// ① 无记录（首次运行）→ 用户主目录
	if got := listPath(t); got != filepath.Clean(home) {
		t.Fatalf("无记录时应打开主目录 %q，实际 %q", filepath.Clean(home), got)
	}

	// ② 有记录且可用 → 打开记录目录
	saved := t.TempDir()
	if rec := doJSON(h, http.MethodPost, "/api/settings", `{"local_path":`+jsonString(saved)+`}`); rec.Code != http.StatusOK {
		t.Fatalf("保存记录失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := listPath(t); got != filepath.Clean(saved) {
		t.Fatalf("有可用记录时应打开 %q，实际 %q", filepath.Clean(saved), got)
	}

	// ③ 记录不可用（目录被删/改名、盘未挂载）→ 回落主目录，但记录必须保留
	gone := filepath.Join(saved, "not-exist")
	if rec := doJSON(h, http.MethodPost, "/api/settings", `{"local_path":`+jsonString(gone)+`}`); rec.Code != http.StatusOK {
		t.Fatalf("保存记录失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := listPath(t); got != filepath.Clean(home) {
		t.Fatalf("记录不可用时应回落主目录 %q，实际 %q", filepath.Clean(home), got)
	}
	if got := savedPath(t); got != filepath.Clean(gone) {
		t.Fatalf("列出目录后记录被改写：期望仍为 %q，实际 %q", filepath.Clean(gone), got)
	}

	// ④ 记录恢复可用（目录重新出现）→ 无需任何设置动作即自动生效
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := listPath(t); got != filepath.Clean(gone) {
		t.Fatalf("记录恢复可用后应自动打开 %q，实际 %q", filepath.Clean(gone), got)
	}

	// ⑤ 记录指向文件（不是目录）→ 视同不可用，回落主目录
	fileRec := filepath.Join(saved, "rec.txt")
	if err := os.WriteFile(fileRec, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(h, http.MethodPost, "/api/settings", `{"local_path":`+jsonString(fileRec)+`}`); rec.Code != http.StatusOK {
		t.Fatalf("保存记录失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := listPath(t); got != filepath.Clean(home) {
		t.Fatalf("记录为文件时应回落主目录 %q，实际 %q", filepath.Clean(home), got)
	}
}

func TestNormalizeLocalPath(t *testing.T) {
	dir := t.TempDir()
	if got, ok := normalizeLocalPath(dir + string(filepath.Separator) + "."); !ok || got != filepath.Clean(dir) {
		t.Fatalf("应 Clean 为 %q，实际 (%q, %v)", filepath.Clean(dir), got, ok)
	}
	if got, ok := normalizeLocalPath(""); !ok || got != "" {
		t.Fatalf("空串应视为清空，实际 (%q, %v)", got, ok)
	}
	if _, ok := normalizeLocalPath("   "); ok {
		t.Fatalf("纯空白应被拒绝（不等于清空）")
	}
	if _, ok := normalizeLocalPath("relative/path"); ok {
		t.Fatalf("相对路径应被拒绝")
	}
	if _, ok := normalizeLocalPath(strings.Repeat("x", localPathMaxLen+1)); ok {
		t.Fatalf("超长路径应被拒绝")
	}
	if _, ok := normalizeLocalPath("/tmp/a\x00b"); ok {
		t.Fatalf("含 NUL 的路径应被拒绝")
	}
}
