// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"open123go/internal/config"
)

// TestLegacyProfilesMigratedAndCleared 走真实启动路径验证旧版明文书签的迁移：
// 旧版把连接配置（含明文密码/私钥）存在 ~/.123go/config.json 的 profiles 里，
// 现在应迁入本地库（凭据加密）、并从配置文件中清除副本。
func TestLegacyProfilesMigratedAndCleared(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("123GO_MASTER_PASSWORD", "")
	t.Setenv("123GO_MASTER_PASSPHRASE", "")

	// 造一份旧版明文配置
	if err := os.MkdirAll(filepath.Join(dir, ".123go"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{
  "ai_token": "legacy-token",
  "ai_port": 7321,
  "profiles": [
    {"name": "db1", "host": "10.0.0.2", "port": 22, "user": "admin", "auth_type": "password", "password": "legacy-plain-pw", "proxy_type": "none"}
  ]
}`
	if err := os.WriteFile(config.Path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// 真实启动顺序：先 Load（把明文升级为密文），再 New（装配 + 迁移）
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	if cfg.Profiles[0].Password != "legacy-plain-pw" {
		t.Fatalf("Load 应能读出旧明文密码: %+v", cfg.Profiles[0])
	}
	a := New(cfg, nil)
	if a.db == nil {
		t.Fatal("本地库不可用")
	}
	t.Cleanup(func() { _ = a.db.Close() })

	if n := a.db.LegacyImported(); n != 1 {
		t.Fatalf("应迁入 1 条旧书签，实际 %d", n)
	}
	// 书签进了本地库，且凭据已加密落盘、读出为明文
	got, err := a.db.GetConn("db1")
	if err != nil {
		t.Fatalf("库中应有迁移后的书签: %v", err)
	}
	if got.Password != "legacy-plain-pw" || got.Host != "10.0.0.2" || got.User != "admin" {
		t.Fatalf("迁移内容不正确: %+v", got)
	}
	if len(got.LockedFields) != 0 {
		t.Fatalf("迁移后不应有锁定字段: %+v", got.LockedFields)
	}

	// config.json：profiles 副本被清除，且磁盘上不再有任何明文
	raw, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "legacy-plain-pw") {
		t.Fatalf("配置文件中仍有明文密码:\n%s", text)
	}
	if strings.Contains(text, "db1") {
		t.Fatalf("迁移后应清除 config.json 中的书签副本:\n%s", text)
	}
	// 其它非敏感设置保留（开源版无 ai_token 字段，旧配置中的该键读入即忽略）
	if !strings.Contains(text, "relay_url") {
		t.Fatalf("配置内容异常:\n%s", text)
	}
	reloaded, err := config.Load()
	if err != nil {
		t.Fatalf("重载失败: %v", err)
	}
	if len(reloaded.Profiles) != 0 {
		t.Fatalf("重载后不应再有 profiles: %+v", reloaded.Profiles)
	}
	if reloaded.Theme == "" {
		t.Fatalf("其它字段应保留")
	}
}
