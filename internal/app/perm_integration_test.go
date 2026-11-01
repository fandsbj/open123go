// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build integration

package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"open123go/internal/config"
	"open123go/internal/sshtest"
	"open123go/internal/sshx"
)

// 本文件验证「拷贝/上传/下载均保留源权限」在真实 SSH/SFTP 服务器（internal/sshtest）
// 上确实生效，覆盖四条路径：本机→远端、远端→远端、远端→本机、本机目录打包下载(zip)。
//
// 断言策略（Windows 宿主也能给出有效信号）：
//   - 远端条目的权限位是**真实的**（由服务端 os.Chmod 决定），所以在任何宿主上都能
//     断言「写位是否一致」（0765→可写、0444→只读），Windows 的 os.Chmod 恰好只表达
//     这一位（只读属性）。
//   - 本机 POSIX 宿主（Linux/macOS）额外断言权限位**完全相等**。
//   - 本机 Windows 作为**源**时权限位是 Go 合成值（普通文件 0666），按设计不套用
//     （见 perm.go 约束 2），该方向只断言层级与内容，不断言权限。

// hostPosixOnce / hostPosixOK 缓存「本机文件系统是否真的支持 POSIX 权限位」的探测结果。
var (
	hostPosixOnce sync.Once
	hostPosixOK   bool
)

// hostHasPosixPerm 探测本机是否支持 POSIX 权限位（Windows 只支持只读属性，
// chmod 0600 后 Mode().Perm() 依然是 0666，据此可判定）。
func hostHasPosixPerm(t *testing.T) bool {
	t.Helper()
	hostPosixOnce.Do(func() {
		p := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			return
		}
		if err := os.Chmod(p, 0o600); err != nil {
			return
		}
		fi, err := os.Stat(p)
		if err != nil {
			return
		}
		hostPosixOK = fi.Mode().Perm() == 0o600
	})
	return hostPosixOK
}

// permTestEnv 一次权限测试的公共装置：真实 SSH 服务器 + 应用 + 若干会话 + HTTP 路由。
type permTestEnv struct {
	srv      *sshtest.Server
	app      *App
	sessions []*sshx.Session
	handler  http.Handler
	posix    bool
}

func newPermTestEnv(t *testing.T, n int) *permTestEnv {
	t.Helper()
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	t.Cleanup(srv.Stop)

	app := New(&config.Config{}, nil)
	app.mgr = sshx.NewManager(filepath.Join(t.TempDir(), "known_hosts"))
	handler := app.Handler()
	env := &permTestEnv{srv: srv, app: app, handler: handler, posix: hostHasPosixPerm(t)}
	spec := sshx.ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password}
	for i := 0; i < n; i++ {
		s, err := app.mgr.Connect(context.Background(), spec)
		if err != nil {
			t.Fatalf("会话%d 连接失败: %v", i+1, err)
		}
		t.Cleanup(s.Close)
		env.sessions = append(env.sessions, s)
	}
	return env
}

// postJSON 向本机路由发一个 JSON POST，返回响应体。
func (e *permTestEnv) postJSON(t *testing.T, path string, body any, wantCode int) []byte {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
	if rec.Code != wantCode {
		t.Fatalf("%s 状态码 %d（期望 %d）: %s", path, rec.Code, wantCode, rec.Body.String())
	}
	return rec.Body.Bytes()
}

// remoteMode 读取远端条目权限（真实 SFTP 属性）。
func remoteMode(t *testing.T, s *sshx.Session, p string) os.FileMode {
	t.Helper()
	fi, err := s.Stat(p)
	if err != nil {
		t.Fatalf("读取远端属性失败 %s: %v", p, err)
	}
	m, ok := sshx.RemoteMode(fi)
	if !ok {
		t.Fatalf("远端 %s 未上报权限位", p)
	}
	return m
}

// mustJSON 把任意值序列化为 JSON 请求体。
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// assertMode 校验目标权限与源权限一致：POSIX 宿主要求完全相等，
// Windows 宿主只比较「属主写位」（唯一能表达的位，见文件头说明）。
func (e *permTestEnv) assertMode(t *testing.T, got, want os.FileMode, what string) {
	t.Helper()
	if e.posix {
		if got.Perm() != want.Perm() {
			t.Fatalf("%s 权限未保留: 得到 %04o，期望 %04o", what, got.Perm(), want.Perm())
		}
		return
	}
	if (got&0o200 != 0) != (want&0o200 != 0) {
		t.Fatalf("%s 写权限未保留: 得到 %04o，期望 %04o（Windows 只映射只读位）", what, got.Perm(), want.Perm())
	}
}

// mustWrite 写文件并设置权限（父目录不存在时自动创建）。
func mustWrite(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // WriteFile 受 umask 影响，显式再设一次
		t.Fatal(err)
	}
}

// expectContent 校验文件内容。
func expectContent(t *testing.T, r io.Reader, want, what string) {
	t.Helper()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", what, err)
	}
	if string(got) != want {
		t.Fatalf("%s 内容不一致: 得到 %q，期望 %q", what, string(got), want)
	}
}

// TestIntegrationPermPreserveUpload 本机→远端：目录 0750 / 脚本 0755 / 私有目录 0700 /
// 密钥 0600 上传后权限保持不变（Windows 作源时不套用，仅校验层级与内容）。
func TestIntegrationPermPreserveUpload(t *testing.T) {
	env := newPermTestEnv(t, 1)
	s1 := env.sessions[0]

	base := t.TempDir()
	src := filepath.Join(base, "perm-src") // 顶层名固定，便于断言远端落位
	mustWrite(t, filepath.Join(src, "run.sh"), "#!/bin/sh\necho hi\n", 0o755)
	mustWrite(t, filepath.Join(src, "priv", "key.pem"), "PRIVATE-KEY", 0o600)
	if err := os.Chmod(src, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "priv"), 0o700); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/upload-local",
		bytes.NewReader(mustJSON(t, map[string]any{"session": s1.ID, "src": src, "dest_dir": "up1", "overwrite": true}))))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload-local 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	done := parseNDJSON(t, rec.Body)
	if done["copied"] != float64(2) || done["failed"] != float64(0) {
		t.Fatalf("上传汇总异常: %v", done)
	}

	// 层级 + 内容（任何宿主都必须正确）
	for p, want := range map[string]string{
		"up1/perm-src/run.sh":       "#!/bin/sh\necho hi\n",
		"up1/perm-src/priv/key.pem": "PRIVATE-KEY",
	} {
		rf, err := s1.Open(p)
		if err != nil {
			t.Fatalf("远端缺少 %s: %v", p, err)
		}
		expectContent(t, rf, want, "远端 "+p)
		rf.Close()
	}

	if !env.posix {
		t.Log("Windows 宿主：本地源权限位是 Go 合成值，按设计不套用（perm.go 约束 2），仅校验层级与内容")
		return
	}
	env.assertMode(t, remoteMode(t, s1, "up1/perm-src"), 0o750, "远端 目录 up1/perm-src")
	env.assertMode(t, remoteMode(t, s1, "up1/perm-src/run.sh"), 0o755, "远端 脚本 up1/perm-src/run.sh")
	env.assertMode(t, remoteMode(t, s1, "up1/perm-src/priv"), 0o700, "远端 私有目录 up1/perm-src/priv")
	env.assertMode(t, remoteMode(t, s1, "up1/perm-src/priv/key.pem"), 0o600, "远端 密钥 up1/perm-src/priv/key.pem")
	t.Logf("本机→远端权限保留通过：0750/0755/0700/0600")
}

// TestIntegrationPermPreserveRemoteCopy 远端→远端、远端→本机、本机目录 zip 三路均保留权限。
// 远端权限由服务端真实设置，故「写位一致」在 Windows 宿主同样成立。
func TestIntegrationPermPreserveRemoteCopy(t *testing.T) {
	env := newPermTestEnv(t, 2)
	s1, s2 := env.sessions[0], env.sessions[1]

	// 远端源树（相对路径，避免 pkg/sftp 在 Windows 上把绝对路径解析到真实盘根）
	mustWriteRemote := func(p, content string, mode os.FileMode) {
		f, err := s1.Create(p)
		if err != nil {
			t.Fatalf("创建远端 %s 失败: %v", p, err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatalf("写入远端 %s 失败: %v", p, err)
		}
		f.Close()
		if err := s1.Chmod(p, mode); err != nil {
			t.Fatalf("设置远端权限 %s 失败: %v", p, err)
		}
	}
	if err := s1.Mkdir("psrc"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Mkdir("psrc/bin"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Mkdir("psrc/priv"); err != nil {
		t.Fatal(err)
	}
	mustWriteRemote("psrc/bin/run.sh", "#!/bin/sh\nrun\n", 0o755)
	mustWriteRemote("psrc/priv/key.pem", "KEY", 0o600)
	mustWriteRemote("psrc/plain.txt", "PLAIN", 0o644)
	mustWriteRemote("psrc/readonly.txt", "RO", 0o444)
	if err := s1.Chmod("psrc", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := s1.Chmod("psrc/priv", 0o700); err != nil {
		t.Fatal(err)
	}

	// 源权限快照（供断言比对）
	want := map[string]os.FileMode{
		"psrc":         remoteMode(t, s1, "psrc"),
		"psrc/bin":     remoteMode(t, s1, "psrc/bin"),
		"psrc/priv":    remoteMode(t, s1, "psrc/priv"),
		"bin/run.sh":   remoteMode(t, s1, "psrc/bin/run.sh"),
		"priv/key.pem": remoteMode(t, s1, "psrc/priv/key.pem"),
		"plain.txt":    remoteMode(t, s1, "psrc/plain.txt"),
		"readonly.txt": remoteMode(t, s1, "psrc/readonly.txt"),
	}
	// 源树里必须有「不可写」的条目，否则这条测试在 Windows 上等于没测
	if want["readonly.txt"]&0o200 != 0 {
		t.Fatalf("远端只读文件权限设置失败（服务端未生效）: %04o", want["readonly.txt"].Perm())
	}

	// ---- 0) 单文件远端→本机：先独立验证「权限随文件走」（不涉及目录层级）----
	env.postJSON(t, "/api/clipboard/set", map[string]any{
		"items": []map[string]any{{"session": s1.ID, "path": "psrc/readonly.txt", "is_dir": false}},
		"cut":   false,
	}, http.StatusOK)
	soloDir := t.TempDir()
	env.postJSON(t, "/api/clipboard/paste-local", map[string]any{"dest": soloDir}, http.StatusOK)
	soloFile := filepath.Join(soloDir, "readonly.txt")
	fi, err := os.Stat(soloFile)
	if err != nil {
		t.Fatalf("单文件 paste-local 未落盘: %v", err)
	}
	env.assertMode(t, fi.Mode(), want["readonly.txt"], "单文件 paste-local "+soloFile)
	t.Logf("远端→本机 单文件权限保留通过（只读文件落地仍只读）")

	// ---- 1) 远端→远端（程序内剪贴板粘贴）----
	if err := s2.Mkdir("pdst"); err != nil {
		t.Fatal(err)
	}
	env.postJSON(t, "/api/clipboard/set", map[string]any{
		"items": []map[string]any{{"session": s1.ID, "path": "psrc", "is_dir": true}},
		"cut":   false,
	}, http.StatusOK)
	body := env.postJSON(t, "/api/clipboard/paste", map[string]any{"session": s2.ID, "dest": "pdst"}, http.StatusOK)
	var pres struct {
		Ok     bool   `json:"ok"`
		Copied int    `json:"copied"`
		Failed int    `json:"failed"`
		Err    string `json:"error"`
	}
	if err := json.Unmarshal(body, &pres); err != nil {
		t.Fatal(err)
	}
	if !pres.Ok || pres.Copied != 1 || pres.Failed != 0 {
		t.Fatalf("远端→远端拷贝异常: %+v", pres)
	}
	// 目录以同名顶层目录落入目标（pdst/psrc/…），并保留权限
	for rel, content := range map[string]string{
		"bin/run.sh":   "#!/bin/sh\nrun\n",
		"priv/key.pem": "KEY",
		"plain.txt":    "PLAIN",
		"readonly.txt": "RO",
	} {
		p := "pdst/psrc/" + rel
		rf, err := s2.Open(p)
		if err != nil {
			t.Fatalf("远端→远端缺少 %s（目录层级或未建顶层目录）: %v", p, err)
		}
		expectContent(t, rf, content, "远端 "+p)
		rf.Close()
		env.assertMode(t, remoteMode(t, s2, p), want[rel], "远端→远端 "+p)
	}
	env.assertMode(t, remoteMode(t, s2, "pdst/psrc"), want["psrc"], "远端→远端 目录 pdst/psrc")
	env.assertMode(t, remoteMode(t, s2, "pdst/psrc/bin"), want["psrc/bin"], "远端→远端 目录 pdst/psrc/bin")
	env.assertMode(t, remoteMode(t, s2, "pdst/psrc/priv"), want["psrc/priv"], "远端→远端 目录 pdst/psrc/priv")
	t.Logf("远端→远端：层级与权限保留通过")

	// ---- 2) 远端→本机（程序内剪贴板 paste-local）----
	localDir := t.TempDir()
	env.postJSON(t, "/api/clipboard/paste-local", map[string]any{"dest": localDir}, http.StatusOK)
	for rel, content := range map[string]string{
		"bin/run.sh":   "#!/bin/sh\nrun\n",
		"priv/key.pem": "KEY",
		"plain.txt":    "PLAIN",
		"readonly.txt": "RO",
	} {
		lp := filepath.Join(localDir, "psrc", filepath.FromSlash(rel))
		data, err := os.ReadFile(lp)
		if err != nil {
			t.Fatalf("paste-local 缺少 %s: %v", lp, err)
		}
		if string(data) != content {
			t.Fatalf("paste-local %s 内容不一致: %q", lp, string(data))
		}
		fi, err := os.Stat(lp)
		if err != nil {
			t.Fatal(err)
		}
		env.assertMode(t, fi.Mode(), want[rel], "paste-local "+lp)
	}
	for rel, w := range map[string]os.FileMode{"psrc": want["psrc"], "psrc/bin": want["psrc/bin"], "psrc/priv": want["psrc/priv"]} {
		fi, err := os.Stat(filepath.Join(localDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("paste-local 缺少目录 %s: %v", rel, err)
		}
		env.assertMode(t, fi.Mode(), w, "paste-local 目录 "+rel)
	}
	t.Logf("远端→本机：层级与权限保留通过")

	// ---- 3) 远端→本机（拖拽下载 /api/sftp/download-local）----
	dlDir := t.TempDir()
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sftp/download-local",
		bytes.NewReader(mustJSON(t, map[string]any{"session": s1.ID, "remote_path": "psrc", "local_dir": dlDir}))))
	if rec.Code != http.StatusOK {
		t.Fatalf("download-local 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if d := parseNDJSON(t, rec.Body); d["copied"] != float64(4) || d["failed"] != float64(0) {
		t.Fatalf("下载汇总异常: %v", d)
	}
	for rel, w := range map[string]os.FileMode{
		"psrc":              want["psrc"],
		"psrc/bin":          want["psrc/bin"],
		"psrc/priv":         want["psrc/priv"],
		"psrc/bin/run.sh":   want["bin/run.sh"],
		"psrc/priv/key.pem": want["priv/key.pem"],
		"psrc/plain.txt":    want["plain.txt"],
		"psrc/readonly.txt": want["readonly.txt"],
	} {
		fi, err := os.Stat(filepath.Join(dlDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("下载缺少 %s: %v", rel, err)
		}
		env.assertMode(t, fi.Mode(), w, "下载 "+rel)
	}
	t.Logf("远端→本机拖拽：权限保留通过")

	// ---- 4) 本机目录打包下载（zip 条目必须带上权限位）----
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/local/download?path="+filepath.Join(dlDir, "psrc"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("local/download 状态码 %d", rec.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("解析 zip 失败: %v", err)
	}
	entries := map[string]os.FileMode{}
	for _, f := range zr.File {
		entries[f.Name] = f.Mode()
	}
	for rel, w := range map[string]os.FileMode{
		"bin/run.sh":   want["bin/run.sh"],
		"priv/key.pem": want["priv/key.pem"],
		"plain.txt":    want["plain.txt"],
		"readonly.txt": want["readonly.txt"],
	} {
		got, ok := entries[rel]
		if !ok {
			t.Fatalf("zip 缺少条目 %s（实有 %v）", rel, entries)
		}
		env.assertMode(t, got, w, "zip 条目 "+rel)
	}
	t.Logf("本机目录 zip 下载：条目权限带出通过（解压端可还原）")
}
