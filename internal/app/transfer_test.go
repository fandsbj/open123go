// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build integration

package app

import (
	"bufio"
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

// TestIntegrationTransferLocal 双向拖拽传输端到端验证（真实 SSH/SFTP 服务器）：
//   - 上传：POST /api/sftp/upload-local   本地目录（含子目录）→ 远端，递归自动建目录
//   - 下载：POST /api/sftp/download-local 远端目录 → 本地目录，递归还原层级
//
// 响应为 NDJSON 进度流，末行 done 汇总。注意：测试统一用相对路径，
// 避免 pkg/sftp 在 Windows 上把绝对路径解析到真实文件系统根（见 integration_test.go 说明）。
func TestIntegrationTransferLocal(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	app := New(&config.Config{}, nil)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	app.mgr = sshx.NewManager(khPath)

	s1, err := app.mgr.Connect(context.Background(), sshx.ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password})
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer s1.Close()

	handler := app.Handler()

	// 本地源目录：up/a.txt + up/sub/b.txt（目录树）
	upDir := t.TempDir()
	sub := filepath.Join(upDir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upDir, "a.txt"), []byte("AAA-上传"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.txt"), []byte("BBB-子目录"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) 上传本地目录 → 远端 rmt
	body, _ := json.Marshal(map[string]any{"session": s1.ID, "src": upDir, "dest_dir": "rmt"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload-local 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	done := parseNDJSON(t, rec.Body)
	if done["copied"] != float64(2) || done["failed"] != float64(0) {
		t.Fatalf("上传汇总异常: %v", done)
	}
	// 验证远端文件与内容（目录上传会在 dest_dir 下建立同名顶层目录，再放内容）
	top := filepath.Base(upDir)
	for path, want := range map[string]string{
		filepath.Join("rmt", top, "a.txt"):        "AAA-上传",
		filepath.Join("rmt", top, "sub", "b.txt"): "BBB-子目录",
	} {
		rf, err := s1.Open(path)
		if err != nil {
			t.Fatalf("远端未收到 %s: %v", path, err)
		}
		got, _ := io.ReadAll(rf)
		rf.Close()
		if string(got) != want {
			t.Fatalf("远端 %s 内容不一致: %q", path, string(got))
		}
	}
	t.Logf("本地目录 → 远端递归上传成功（含顶层同名目录与子目录）")

	// 2) 下载远端目录 → 本地 dlDir（同样保留顶层目录名 rmt）
	dlDir := t.TempDir()
	body, _ = json.Marshal(map[string]any{"session": s1.ID, "remote_path": "rmt", "local_dir": dlDir})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/download-local", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("download-local 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	done = parseNDJSON(t, rec.Body)
	if done["copied"] != float64(2) || done["failed"] != float64(0) {
		t.Fatalf("下载汇总异常: %v", done)
	}
	for rel, want := range map[string]string{
		filepath.Join("rmt", top, "a.txt"):        "AAA-上传",
		filepath.Join("rmt", top, "sub", "b.txt"): "BBB-子目录",
	} {
		data, err := os.ReadFile(filepath.Join(dlDir, rel))
		if err != nil {
			t.Fatalf("本地未下载 %s: %v", rel, err)
		}
		if string(data) != want {
			t.Fatalf("本地 %s 内容不一致: %q", rel, string(data))
		}
	}
	t.Logf("远端目录 → 本地递归下载成功（顶层目录名保留，层级还原）")
}

// parseNDJSON 逐行解析 NDJSON，返回末行 done 汇总对象。
func parseNDJSON(t *testing.T, r io.Reader) map[string]any {
	t.Helper()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var done map[string]any
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(line, &obj); err != nil {
			t.Fatalf("NDJSON 解析失败: %v（%s）", err, line)
		}
		if obj["done"] == true {
			done = obj
		} else if obj["ok"] != true && obj["error"] != nil {
			t.Fatalf("传输进度行报错: %s", line)
		}
	}
	if done == nil {
		t.Fatalf("NDJSON 缺少 done 汇总行")
	}
	return done
}

// TestIntegrationBatchDeleteExistsOverwrite 验证本轮新增端点（真实 SSH/SFTP 服务器）：
//   - 批量删除 /api/sftp/delete（paths 数组，目录递归）
//   - 存在性检查 /api/sftp/exists 与 /api/local/exists
//   - 上传覆盖开关：目标已存在且 overwrite=false → 整项跳过；overwrite=true → 覆盖
func TestIntegrationBatchDeleteExistsOverwrite(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	app := New(&config.Config{}, nil)
	app.mgr = sshx.NewManager(filepath.Join(t.TempDir(), "known_hosts"))
	s1, err := app.mgr.Connect(context.Background(), sshx.ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password})
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer s1.Close()
	handler := app.Handler()

	// 准备远端：del/a.txt、del/b.txt、del/sub（Create 句柄须关闭，否则 Windows 占用无法删除）
	mkRemoteFile := func(p string) {
		f, e := s1.Create(p)
		if e != nil {
			t.Fatal(e)
		}
		f.Close()
	}
	mkRemoteDir := func(p string) {
		if e := s1.Mkdir(p); e != nil {
			t.Fatal(e)
		}
	}
	mkRemoteDir("del")
	mkRemoteFile("del/a.txt")
	mkRemoteFile("del/b.txt")
	mkRemoteDir("del/sub")

	// 1) 批量删除三个路径（含文件与目录）
	body, _ := json.Marshal(map[string]any{"session": s1.ID, "paths": []string{"del/a.txt", "del/b.txt", "del/sub"}})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/delete", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var dr struct {
		OK      bool     `json:"ok"`
		Deleted int      `json:"deleted"`
		Failed  int      `json:"failed"`
		Errors  []string `json:"errors"`
	}
	json.Unmarshal(rec.Body.Bytes(), &dr)
	if !dr.OK || dr.Deleted != 3 || dr.Failed != 0 {
		t.Fatalf("批量删除结果异常: %+v", dr)
	}
	if _, e := s1.Stat("del/a.txt"); e == nil {
		t.Fatal("del/a.txt 应已被删除")
	}
	t.Logf("批量删除（含目录递归）成功")

	// 2) 存在性检查（远端）
	if ef, e := s1.Create("existed.txt"); e != nil {
		t.Fatal(e)
	} else {
		ef.Close()
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sftp/exists?session="+s1.ID+"&path=existed.txt", nil))
	var ex struct {
		Exists bool `json:"exists"`
		IsDir  bool `json:"is_dir"`
	}
	json.Unmarshal(rec.Body.Bytes(), &ex)
	if !ex.Exists {
		t.Fatal("existed.txt 应存在")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sftp/exists?session="+s1.ID+"&path=nope.txt", nil))
	json.Unmarshal(rec.Body.Bytes(), &ex)
	if ex.Exists {
		t.Fatal("nope.txt 不应存在")
	}
	t.Logf("远端存在性检查正确")

	// 2b) 存在性检查（本地）
	lf := filepath.Join(t.TempDir(), "local_exist.txt")
	if e := os.WriteFile(lf, []byte("x"), 0o644); e != nil {
		t.Fatal(e)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/local/exists?path="+lf, nil))
	json.Unmarshal(rec.Body.Bytes(), &ex)
	if !ex.Exists {
		t.Fatal("本地文件应存在")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/local/exists?path="+filepath.Join(t.TempDir(), "gone.txt"), nil))
	json.Unmarshal(rec.Body.Bytes(), &ex)
	if ex.Exists {
		t.Fatal("本地 gone.txt 不应存在")
	}
	t.Logf("本地存在性检查正确")

	// 3) 上传覆盖开关（用相对 dest_dir，规避 pkg/sftp 服务端绝对路径 chroot 限制）
	upFile := filepath.Join(t.TempDir(), "up.txt")
	if e := os.WriteFile(upFile, []byte("V1"), 0o644); e != nil {
		t.Fatal(e)
	}
	// 首次上传（overwrite 与否都该成功）
	body, _ = json.Marshal(map[string]any{"session": s1.ID, "src": upFile, "dest_dir": "ov", "overwrite": true})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	d1 := parseNDJSON(t, rec.Body)
	if d1["copied"] != float64(1) {
		t.Fatalf("首次上传应 copied=1，实际 %v", d1)
	}
	// 改内容后，overwrite=false 应跳过
	if e := os.WriteFile(upFile, []byte("V2"), 0o644); e != nil {
		t.Fatal(e)
	}
	body, _ = json.Marshal(map[string]any{"session": s1.ID, "src": upFile, "dest_dir": "ov", "overwrite": false})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	d2 := parseNDJSON(t, rec.Body)
	if d2["skipped"] != float64(1) || d2["copied"] != float64(0) {
		t.Fatalf("overwrite=false 应 skipped=1 copied=0，实际 %v", d2)
	}
	rf, _ := s1.Open("ov/up.txt")
	c, _ := io.ReadAll(rf)
	rf.Close()
	if string(c) != "V1" {
		t.Fatalf("overwrite=false 不应覆盖，内容应为 V1，实际 %q", string(c))
	}
	// overwrite=true 应覆盖
	body, _ = json.Marshal(map[string]any{"session": s1.ID, "src": upFile, "dest_dir": "ov", "overwrite": true})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	d3 := parseNDJSON(t, rec.Body)
	if d3["copied"] != float64(1) {
		t.Fatalf("overwrite=true 应 copied=1，实际 %v", d3)
	}
	rf, _ = s1.Open("ov/up.txt")
	c, _ = io.ReadAll(rf)
	rf.Close()
	if string(c) != "V2" {
		t.Fatalf("overwrite=true 应覆盖为 V2，实际 %q", string(c))
	}
	t.Logf("上传覆盖开关（跳过/覆盖）正确")
}
