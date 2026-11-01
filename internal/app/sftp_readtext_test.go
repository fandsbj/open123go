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
	"path/filepath"
	"testing"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// TestIntegrationSftpReadText 用真实 SSH/SFTP 服务器验证「文本打开」端点：
//   - GET /api/sftp/read-text  普通文本 → 200 + content；
//   - 二进制文件（前 8 KiB 含 NUL）→ 415；
//   - 目录 → 400；
//   - 超过 2 MiB 截断 → truncated=true 且长度等于上限。
func TestIntegrationSftpReadText(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	application := New(&config.Config{}, nil)
	application.mgr = sshx.NewManager(filepath.Join(t.TempDir(), "known_hosts"))

	s1, err := application.mgr.Connect(context.Background(), sshx.ConnSpec{
		Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password,
	})
	if err != nil {
		t.Fatalf("会话连接失败: %v", err)
	}
	defer s1.Close()

	// 造三个文件：纯文本 / 二进制（含 NUL）/ 大文本（> 2 MiB）
	const textContent = "hello 123go\n文本打开测试\n"
	writeRemote := func(name string, data []byte) {
		t.Helper()
		f, e := s1.Create(name)
		if e != nil {
			t.Fatalf("创建远程文件 %s 失败: %v", name, e)
		}
		if _, e := f.Write(data); e != nil {
			t.Fatalf("写入远程文件 %s 失败: %v", name, e)
		}
		f.Close()
	}
	writeRemote("note.txt", []byte(textContent))
	writeRemote("blob.bin", append(bytes.Repeat([]byte{0xAA}, 100), 0x00))
	big := bytes.Repeat([]byte("x"), textReadLimit+1024)
	writeRemote("big.log", big)

	if e := s1.Mkdir("adir"); e != nil {
		t.Fatalf("创建远程目录失败: %v", e)
	}

	handler := application.Handler()
	get := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/sftp/read-text?session="+s1.ID+"&path="+p, nil))
		return rec
	}

	// 1) 普通文本 → 200 + content + valid_utf8
	rec := get("note.txt")
	if rec.Code != http.StatusOK {
		t.Fatalf("文本打开状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if d["content"] != textContent {
		t.Fatalf("content 不一致: %q", d["content"])
	}
	if d["valid_utf8"] != true || d["truncated"] != false {
		t.Fatalf("valid_utf8/truncated 异常: %v %v", d["valid_utf8"], d["truncated"])
	}
	t.Logf("文本文件读取成功: name=%v size=%v", d["name"], d["size"])

	// 2) 二进制 → 415
	rec = get("blob.bin")
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("二进制文件应返回 415，实际 %d: %s", rec.Code, rec.Body.String())
	}
	t.Logf("二进制拒绝成功: %s", rec.Body.String())

	// 3) 目录 → 400
	rec = get("adir")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("目录应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 4) 超大文件 → 截断至 textReadLimit
	rec = get("big.log")
	if rec.Code != http.StatusOK {
		t.Fatalf("大文件状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("大文件响应解析失败: %v", err)
	}
	if d["truncated"] != true {
		t.Fatal("大文件应标记 truncated=true")
	}
	if len(d["content"].(string)) != textReadLimit {
		t.Fatalf("截断长度应等于 %d，实际 %d", textReadLimit, len(d["content"].(string)))
	}
	t.Logf("大文件截断成功: size=%v truncated=%v", d["size"], d["truncated"])
}
