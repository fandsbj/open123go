// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// TestClipboardPasteLocalWritesFullBytes 回归测试：健康连接下，
// 远端有内容文件分别走 ① 拖拽下载 /download-local 与 ② 程序内剪贴板粘贴 /paste-local，
// 均应将完整字节写入本机（排除基础逻辑产生 0 字节的 bug）。
func TestClipboardPasteLocalWritesFullBytes(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	app := New(&config.Config{}, nil)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	app.mgr = sshx.NewManager(khPath)

	s1, err := app.mgr.Connect(context.Background(), sshx.ConnSpec{
		Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password,
	})
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer s1.Close()

	// 在远端根直接放一个有内容的文件（测试服务 RootDir 即 SFTP 根）
	content := []byte(strings.Repeat("123go-copy-paste-bug-", 1000) + "END")
	if err := os.WriteFile(filepath.Join(srv.RootDir, "file.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	remotePath := "file.bin"

	// ---------- ① 拖拽下载路径 ----------
	dlDir := t.TempDir()
	body, _ := json.Marshal(map[string]any{"session": s1.ID, "remote_path": remotePath, "local_dir": dlDir})
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/download-local", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("download-local 状态码=%d body=%s", rec.Code, rec.Body.String())
	}
	dlBytes, _ := os.ReadFile(filepath.Join(dlDir, "file.bin"))
	t.Logf("[拖拽] 下载字节数=%d (期望 %d)", len(dlBytes), len(content))

	// ---------- ② 程序内剪贴板粘贴路径 ----------
	pasteDir := t.TempDir()
	app.clip.Set([]clipItem{{Session: s1.ID, Path: remotePath, IsDir: false}}, false)
	body2, _ := json.Marshal(map[string]any{"dest": pasteDir})
	rec2 := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/clipboard/paste-local", bytes.NewReader(body2)))
	t.Logf("[粘贴] 响应=%s", rec2.Body.String())
	if rec2.Code != http.StatusOK {
		t.Fatalf("paste-local 状态码=%d", rec2.Code)
	}
	pasteBytes, _ := os.ReadFile(filepath.Join(pasteDir, "file.bin"))
	t.Logf("[粘贴] 下载字节数=%d (期望 %d)", len(pasteBytes), len(content))

	if len(pasteBytes) != len(content) {
		t.Errorf("剪贴板粘贴下载字节数异常: got=%d want=%d（拖拽路径 got=%d）",
			len(pasteBytes), len(content), len(dlBytes))
	}
}
