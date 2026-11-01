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
	"runtime"
	"testing"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// TestIntegrationSftpMetaOps 用真实 SSH/SFTP 服务器验证新增的远端对象操作：
//   - GET  /api/sftp/stat   读取属性（类型/大小/权限）
//   - POST /api/sftp/rename 同目录重命名
//   - POST /api/sftp/chmod  修改权限位
//
// 说明：Windows 下 os.Chmod 仅映射只读位，无法还原 0640 等完整权限位，
// 故仅对非 Windows 精确校验权限回读值。
func TestIntegrationSftpMetaOps(t *testing.T) {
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

	// 测试服务器在 Windows 上 WithServerWorkingDirectory 仅对相对路径生效，故用相对路径。
	const content = "meta-data-123"
	wf, err := s1.Create("meta.txt")
	if err != nil {
		t.Fatalf("创建远程文件失败: %v", err)
	}
	if _, err := wf.Write([]byte(content)); err != nil {
		t.Fatalf("写入远程文件失败: %v", err)
	}
	wf.Close()

	handler := app.Handler()

	// 1) stat 属性
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/sftp/stat?session="+s1.ID+"&path=meta.txt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stat 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("stat 响应解析失败: %v", err)
	}
	if st["is_dir"] != false {
		t.Fatalf("期望文件，得到 is_dir=%v", st["is_dir"])
	}
	if got := int64(st["size"].(float64)); got != int64(len(content)) {
		t.Fatalf("大小不一致：want %d got %d", len(content), got)
	}
	t.Logf("stat 属性读取成功: mode=%v perm=%v size=%v", st["mode"], st["perm"], st["size"])

	// 2) rename 重命名
	rb, _ := json.Marshal(map[string]any{"session": s1.ID, "path": "meta.txt", "new_name": "renamed.txt"})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/rename", bytes.NewReader(rb)))
	if rec.Code != http.StatusOK {
		t.Fatalf("rename 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if _, e := s1.Stat("meta.txt"); e == nil {
		t.Fatal("重命名后旧文件仍存在")
	}
	if _, e := s1.Stat("renamed.txt"); e != nil {
		t.Fatalf("重命名后新文件不存在: %v", e)
	}
	t.Logf("rename 重命名成功")

	// 3) ls 列表项与 stat 均带所有者/用户组
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sftp/ls?session="+s1.ID+"&path=.", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ls 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var ls struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ls); err != nil {
		t.Fatalf("ls 响应解析失败: %v", err)
	}
	found := false
	for _, e := range ls.Entries {
		if e["name"] != "renamed.txt" {
			continue
		}
		found = true
		// owner/group 字段必须存在；非 Unix 服务端可能回退为数字字符串，故只校验非空
		owner, _ := e["owner"].(string)
		group, _ := e["group"].(string)
		if owner == "" || group == "" {
			t.Fatalf("列表项缺少所有者/用户组: owner=%q group=%q", owner, group)
		}
		t.Logf("ls 列表所有者/用户组: owner=%s group=%s uid=%v gid=%v", owner, group, e["uid"], e["gid"])
	}
	if !found {
		t.Fatal("ls 未返回 renamed.txt")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/sftp/stat?session="+s1.ID+"&path=renamed.txt", nil))
	var st2 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st2); err != nil {
		t.Fatalf("stat 响应解析失败: %v", err)
	}
	if o, _ := st2["owner"].(string); o == "" {
		t.Fatalf("stat 缺少所有者: %v", st2["owner"])
	}
	t.Logf("stat 所有者/用户组: owner=%v group=%v", st2["owner"], st2["group"])

	// 4) chmod 改权限
	cb, _ := json.Marshal(map[string]any{"session": s1.ID, "path": "renamed.txt", "perm": 0o640})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/chmod", bytes.NewReader(cb)))
	if rec.Code != http.StatusOK {
		t.Fatalf("chmod 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if runtime.GOOS == "windows" {
		t.Logf("chmod 调用成功（Windows 仅映射只读位，跳过权限精确回读）")
		return
	}
	fi, err := s1.Stat("renamed.txt")
	if err != nil {
		t.Fatalf("chmod 后 stat 失败: %v", err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("chmod 未生效：want 0640 got %o", fi.Mode().Perm())
	}
	t.Logf("chmod 权限修改成功: %o", fi.Mode().Perm())
}
