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
	"testing"
	"time"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// TestDownloadMidTransferBreakReportsError 验证「传输途中 SSH 连接断开」时，
// 下载内核应返回错误而不是「假成功（0 字节）」。
func TestDownloadMidTransferBreakReportsError(t *testing.T) {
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

	// 大文件，确保 loopback 下也能持续 > 200ms
	big := make([]byte, 300*1024*1024)
	for i := range big {
		big[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(srv.RootDir, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		localDir := t.TempDir()
		e := remoteToLocalCopy(s1, "big.bin", localDir)
		fi, _ := os.Stat(filepath.Join(localDir, "big.bin"))
		var sz int64
		if fi != nil {
			sz = fi.Size()
		}
		done <- result{n: int(sz), err: e}
	}()

	// 传输进行约 120ms 后强制断开所有客户端连接，模拟网络中断
	time.Sleep(120 * time.Millisecond)
	srv.CloseAllClients()

	res := <-done
	t.Logf("下载结果: 本地字节数=%d 期望=%d err=%v", res.n, len(big), res.err)
	if res.err == nil && res.n == 0 {
		t.Errorf("⚠ 复现到『假成功 0 字节』：连接中断却未报错（err=nil, 字节=0）")
	}
	if res.err != nil {
		t.Logf("（符合预期）连接中断导致下载报错，未产生假成功: %v", res.err)
	}
}

// TestClipboardPasteLocalOverwritesStaleZeroByteFile 是「SFTP 复制→本地粘贴 0 字节」的回归测试。
//
// 根因：旧逻辑在 overwrite=false 时只看「目标存在」即整项跳过。若上次传输被中止/中断，
// 已 os.Create 出的 0 字节残缺文件残留磁盘，下次粘贴被跳过 → 表现为「复制成功但字节数为 0」。
//
// 修复：localTargetComplete 仅在「本机已是完整副本（文件大小与远端一致且 >0，或目录非空）」
// 时才跳过；否则清理残留后重写。本测试断言残留 0 字节文件会被正确覆盖、写出真实内容。
func TestClipboardPasteLocalOverwritesStaleZeroByteFile(t *testing.T) {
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

	content := []byte("REAL-CONTENT-12345")
	if err := os.WriteFile(filepath.Join(srv.RootDir, "f.txt"), content, 0o644); err != nil {
		t.Fatal(err)
	}

	localDir := t.TempDir()
	// 先放一个 0 字节同名文件（模拟上次失败残留）
	if err := os.WriteFile(filepath.Join(localDir, "f.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	app.clip.Set([]clipItem{{Session: s1.ID, Path: "f.txt", IsDir: false}}, false)
	body, _ := json.Marshal(map[string]any{"dest": localDir}) // overwrite 默认 false
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/clipboard/paste-local", bytes.NewReader(body)))
	t.Logf("paste-local 响应=%s", rec.Body.String())

	var resp struct {
		OK      bool `json:"ok"`
		Copied  int  `json:"copied"`
		Skipped int  `json:"skipped"`
		Failed  int  `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Failed != 0 {
		t.Fatalf("粘贴不应失败: %+v", resp)
	}
	if resp.Skipped != 0 {
		t.Errorf("残留 0 字节文件应被重写而非跳过，但 skipped=%d", resp.Skipped)
	}
	if resp.Copied != 1 {
		t.Errorf("应成功写入 1 个文件，但 copied=%d", resp.Copied)
	}

	got, _ := os.ReadFile(filepath.Join(localDir, "f.txt"))
	t.Logf("本地 f.txt 字节数=%d 期望=%d", len(got), len(content))
	if len(got) != len(content) {
		t.Errorf("残留 0 字节文件未被覆盖，真实内容缺失（got=%d want=%d）", len(got), len(content))
	}
	if string(got) != string(content) {
		t.Errorf("本地文件内容与远端不一致: got=%q want=%q", string(got), string(content))
	}
}
