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

// TestIntegrationTransferResume 用真实 SSH/SFTP 服务器验证断点续传：
//   - 上传续传：远端已存在「前半段」时，resume=true 应只补传剩余部分，且最终内容完整
//   - 下载续传：本机已存在「前半段」时，resume=true 应只补齐剩余部分，且最终内容完整
//   - 目标已完整时：resume=true 应跳过不重传（resumed=true）
//
// 判定「确实续传而非全量重传」的方式：解析 NDJSON 首个 prog 行的 bytes 字段，
// 它等于本次拷贝的起始偏移量 —— 续传时应等于预置的半段大小。
func TestIntegrationTransferResume(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	app := New(&config.Config{}, nil)
	app.mgr = sshx.NewManager(filepath.Join(t.TempDir(), "known_hosts"))

	s1, err := app.mgr.Connect(context.Background(), sshx.ConnSpec{
		Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password,
	})
	if err != nil {
		t.Fatalf("会话连接失败: %v", err)
	}
	defer s1.Close()

	handler := app.Handler()

	// 构造 300KB 确定性内容，并按 1/3 切分作为「已传半段」
	full := bytes.Repeat([]byte("0123456789abcdef"), 300*1024/16)
	half := len(full) / 3

	// ---------- 1) 上传断点续传 ----------
	localDir := t.TempDir()
	localFile := filepath.Join(localDir, "resume.bin")
	if err := os.WriteFile(localFile, full, 0o644); err != nil {
		t.Fatalf("写本地文件失败: %v", err)
	}
	// 远端预置前半段：目标名为 dest_dir/源文件名 = "resume.bin"（模拟上次中断留下的部分文件）
	wf, err := s1.Create("resume.bin")
	if err != nil {
		t.Fatalf("创建远端部分文件失败: %v", err)
	}
	if _, err := wf.Write(full[:half]); err != nil {
		t.Fatalf("写入远端半段失败: %v", err)
	}
	wf.Close()

	body, _ := json.Marshal(map[string]any{
		"session": s1.ID, "src": localFile, "dest_dir": ".", "overwrite": false, "resume": true,
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("上传续传状态码 %d: %s", rec.Code, rec.Body.String())
	}
	lines := parseNDJSONLines(t, rec.Body)
	done := lastDone(t, lines)
	if done["copied"] != float64(1) || done["failed"] != float64(0) {
		t.Fatalf("上传续传汇总异常: %v", done)
	}
	if start := firstProgBytes(t, lines); start != int64(half) {
		t.Fatalf("上传未从断点续传：起始偏移 %d，期望 %d（说明发生了全量重传）", start, half)
	}
	if got := readRemote(t, s1, "resume.bin"); !bytes.Equal(got, full) {
		t.Fatalf("上传续传后远端内容不一致：got %d 字节 want %d 字节", len(got), len(full))
	}
	t.Logf("上传断点续传成功：起始偏移 %d，最终 %d 字节", half, len(full))

	// 目标已完整：再次 resume 上传应直接跳过（resumed=true，无 prog 行）
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local", bytes.NewReader(body)))
	lines = parseNDJSONLines(t, rec.Body)
	skippedFull := false
	for _, l := range lines {
		if l["resumed"] == true {
			skippedFull = true
		}
	}
	if !skippedFull {
		t.Fatalf("目标已完整时 resume 上传未跳过: %v", lines)
	}
	t.Logf("上传目标已完整 → 正确跳过（不重传）")

	// ---------- 2) 下载断点续传 ----------
	// 远端源文件（相对路径，落在测试服务器工作目录）
	rf, err := s1.Create("download-src.bin")
	if err != nil {
		t.Fatalf("创建远端源文件失败: %v", err)
	}
	if _, err := rf.Write(full); err != nil {
		t.Fatalf("写入远端源文件失败: %v", err)
	}
	rf.Close()

	dlDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dlDir, "download-src.bin"), full[:half], 0o644); err != nil {
		t.Fatalf("预置本地半段失败: %v", err)
	}
	body, _ = json.Marshal(map[string]any{
		"session": s1.ID, "remote_path": "download-src.bin", "local_dir": dlDir,
		"overwrite": false, "resume": true,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/download-local", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("下载续传状态码 %d: %s", rec.Code, rec.Body.String())
	}
	lines = parseNDJSONLines(t, rec.Body)
	done = lastDone(t, lines)
	if done["copied"] != float64(1) || done["failed"] != float64(0) {
		t.Fatalf("下载续传汇总异常: %v", done)
	}
	if start := firstProgBytes(t, lines); start != int64(half) {
		t.Fatalf("下载未从断点续传：起始偏移 %d，期望 %d", start, half)
	}
	data, err := os.ReadFile(filepath.Join(dlDir, "download-src.bin"))
	if err != nil {
		t.Fatalf("读取下载结果失败: %v", err)
	}
	if !bytes.Equal(data, full) {
		t.Fatalf("下载续传后本地内容不一致：got %d 字节 want %d 字节", len(data), len(full))
	}
	t.Logf("下载断点续传成功：起始偏移 %d，最终 %d 字节", half, len(data))
}

// parseNDJSONLines 解析 NDJSON 响应体为若干 map（跳过不可解析行）。
func parseNDJSONLines(t *testing.T, r io.Reader) []map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	var out []map[string]any
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

// lastDone 取最后一条汇总行。
func lastDone(t *testing.T, lines []map[string]any) map[string]any {
	t.Helper()
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i]["done"] == true {
			return lines[i]
		}
	}
	t.Fatalf("响应中缺少 done 汇总行: %v", lines)
	return nil
}

// firstProgBytes 取首个字节进度行的已传字节数（即本次拷贝的起始偏移量）。
func firstProgBytes(t *testing.T, lines []map[string]any) int64 {
	t.Helper()
	for _, l := range lines {
		if l["prog"] == true {
			if v, ok := l["bytes"].(float64); ok {
				return int64(v)
			}
		}
	}
	t.Fatalf("响应中缺少 prog 进度行: %v", lines)
	return 0
}

// readRemote 读取远端文件全部内容。
func readRemote(t *testing.T, s *sshx.Session, p string) []byte {
	t.Helper()
	f, err := s.Open(p)
	if err != nil {
		t.Fatalf("打开远端文件 %s 失败: %v", p, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("读取远端文件 %s 失败: %v", p, err)
	}
	return b
}
