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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// TestIntegrationClipboardAndLocal 用真实 SSH 服务器建立两个会话，
// 经真实 HTTP 路由验证 M2 的剪贴板与本机文件交换：
//   - remote→remote 跨会话流式拷贝（/api/clipboard/set + /api/clipboard/paste）
//   - remote→local 下载（/api/clipboard/paste-local）
//   - 本机浏览（/api/local/ls）与本机目录下载（/api/local/download → zip）
func TestIntegrationClipboardAndLocal(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	app := New(&config.Config{}, nil)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	app.mgr = sshx.NewManager(khPath) // 替换为临时 known_hosts，避免污染真实配置

	ctx := context.Background()
	spec := sshx.ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password}

	s1, err := app.mgr.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("会话1 连接失败: %v", err)
	}
	defer s1.Close()
	s2, err := app.mgr.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("会话2 连接失败: %v", err)
	}
	defer s2.Close()

	// 说明：测试服务器在 Windows 上 WithServerWorkingDirectory 仅对“相对路径”生效，
	// 绝对路径会被当作真实文件系统根（C:\），从而污染真实磁盘。故集成测试统一使用
	// 相对路径，使所有文件落在服务器的临时根目录内。这正是验证剪贴板/拷贝逻辑所需的。
	const srcPath = "hello.txt"
	const dstDir = "dst"

	// 在 s1 放一个文件，供后续拷贝
	wf, err := s1.Create(srcPath)
	if err != nil {
		t.Fatalf("创建远程文件失败: %v", err)
	}
	if _, err := wf.Write([]byte("hello-from-s1")); err != nil {
		t.Fatalf("写入远程文件失败: %v", err)
	}
	wf.Close()

	handler := app.Handler()

	// 目标会话先建好目标目录（源与目标路径不同，避免 self-overwrite）
	if err := s2.Mkdir(dstDir); err != nil {
		t.Fatalf("创建目标目录失败: %v", err)
	}

	// 1) 设置剪贴板：s1:hello.txt（复制，非剪切）
	setBody, _ := json.Marshal(map[string]any{
		"items": []map[string]any{{"session": s1.ID, "path": srcPath, "is_dir": false}},
		"cut":   false,
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/set", bytes.NewReader(setBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clipboard/set 状态码 %d: %s", rec.Code, rec.Body.String())
	}

	// 2) 粘贴到 s2 的 dst 目录（remote→remote 跨会话流式拷贝）
	pasteBody, _ := json.Marshal(map[string]any{"session": s2.ID, "dest": dstDir})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/paste", bytes.NewReader(pasteBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clipboard/paste 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var pres struct {
		Ok     bool   `json:"ok"`
		Copied int    `json:"copied"`
		Failed int    `json:"failed"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pres); err != nil {
		t.Fatalf("解析 paste 响应失败: %v", err)
	}
	if !pres.Ok || pres.Copied != 1 {
		t.Fatalf("paste 结果异常: %+v", pres)
	}

	// 验证 s2 上确实收到文件且内容一致（位于目标目录 dst 下）
	rf, err := s2.Open(dstDir + "/hello.txt")
	if err != nil {
		t.Fatalf("s2 未收到文件: %v", err)
	}
	got, _ := io.ReadAll(rf)
	rf.Close()
	if string(got) != "hello-from-s1" {
		t.Fatalf("拷贝内容不一致: %q", string(got))
	}
	t.Logf("remote→remote 跨会话拷贝成功，内容一致")

	// 3) paste-local 下载到本机
	localDir := t.TempDir()
	plBody, _ := json.Marshal(map[string]any{"dest": localDir})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/paste-local", bytes.NewReader(plBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clipboard/paste-local 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	localFile := filepath.Join(localDir, "hello.txt")
	data, rerr := os.ReadFile(localFile)
	if rerr != nil {
		t.Fatalf("本机文件未下载: %v", rerr)
	}
	if string(data) != "hello-from-s1" {
		t.Fatalf("下载内容不一致: %q", string(data))
	}
	t.Logf("remote→local 下载成功，内容一致")

	// 4) 本机目录浏览
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/local/ls?path="+localDir, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("local/ls 状态码 %d", rec.Code)
	}
	var ls struct {
		Entries []localEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ls); err != nil {
		t.Fatalf("解析 ls 响应失败: %v", err)
	}
	found := false
	for _, e := range ls.Entries {
		if e.Name == "hello.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("local/ls 未列出 hello.txt: %+v", ls)
	}

	// 5) 本机目录下载（实时打包 zip）
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/local/download?path="+localDir, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("local/download 状态码 %d", rec.Code)
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte("PK\x03\x04")) {
		t.Fatalf("local/download 返回的不是 zip 文件（缺少 PK 魔数）")
	}
	t.Logf("local/ls 与 local/download(zip) 验证通过")
}
