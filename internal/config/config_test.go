// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"open123go/internal/secret"
)

// isolate 把 HOME/USERPROFILE 指向临时目录，使配置与主密钥都落在临时目录内。
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	// 避免宿主机环境变量影响加密后端的选择（口令模式会改变密钥来源）
	t.Setenv("123GO_MASTER_PASSWORD", "")
	t.Setenv("123GO_MASTER_PASSPHRASE", "")
	return dir
}

// readRaw 读取 config.json 的原始文本与解析后的对象（未解密，直接看磁盘内容）。
func readRaw(t *testing.T) (string, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(Path())
	if err != nil {
		t.Fatalf("读取配置文件失败: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("配置文件不是合法 JSON: %v", err)
	}
	return string(raw), obj
}

// TestLoadCreatesDefaults 首次运行生成默认配置。
func TestLoadCreatesDefaults(t *testing.T) {
	dir := isolate(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	if cfg.Theme != "deep" {
		t.Fatalf("默认值异常: %+v", cfg)
	}
	if Path() != filepath.Join(dir, ".123go", "config.json") {
		t.Fatalf("配置路径异常: %s", Path())
	}
	fi, err := os.Stat(Path())
	if err != nil {
		t.Fatalf("配置文件未生成: %v", err)
	}
	// Windows 无 POSIX 权限语义（Go 统一报 0666），权限断言仅在类 Unix 平台有意义；
	// Windows 上的保护来自 DPAPI 加密本身。
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("配置文件权限过宽: %o", perm)
		}
	}
	return
}

// TestProfileSecretsEncryptedOnDisk 连接凭据（密码/私钥/代理密码）落盘加密、读回明文。
func TestProfileSecretsEncryptedOnDisk(t *testing.T) {
	isolate(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	const pw, key, proxy = "P@ssw0rd-明文密码", "-----BEGIN OPENSSH PRIVATE KEY-----k", "proxy-secret"
	cfg.Profiles = []Profile{{
		Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", AuthType: "password",
		Password: pw, PrivateKey: key, ProxyType: "socks5", ProxyAddr: "127.0.0.1:1080",
		ProxyUser: "pu", ProxyPass: proxy,
	}}
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save 失败: %v", err)
	}

	// 磁盘上：所有敏感值均为密文，且不含明文片段
	raw, obj := readRaw(t)
	for _, plain := range []string{pw, key, proxy} {
		if strings.Contains(raw, plain) {
			t.Fatalf("配置文件中出现明文敏感值: %q\n%s", plain, raw)
		}
	}
	profiles := obj["profiles"].([]any)
	p0 := profiles[0].(map[string]any)
	for _, f := range []string{"password", "private_key", "proxy_pass"} {
		v, _ := p0[f].(string)
		if !secret.IsEncrypted(v) {
			t.Fatalf("%s 字段应为密文，实际 %q", f, v)
		}
	}
	// 非敏感字段保持可读，便于用户直接查看/排障
	if p0["host"] != "10.0.0.1" || p0["user"] != "root" || p0["name"] != "prod" {
		t.Fatalf("非敏感字段不应被加密: %+v", p0)
	}

	// 内存中的原对象未被就地改写（否则连接逻辑会拿到密文）
	if cfg.Profiles[0].Password != pw {
		t.Fatalf("Save 不得修改内存中的明文: %q", cfg.Profiles[0].Password)
	}

	// 重新加载：自动解密为明文
	cfg2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	got := cfg2.Profiles[0]
	if got.Password != pw || got.PrivateKey != key || got.ProxyPass != proxy {
		t.Fatalf("Load 应自动解密: %+v", got)
	}
}

// TestLegacyPlaintextConfigUpgraded 旧版明文配置：Load 能读、Save 后自动转为密文。
func TestLegacyPlaintextConfigUpgraded(t *testing.T) {
	dir := isolate(t)
	if err := os.MkdirAll(filepath.Join(dir, ".123go"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{
  "ai_token": "legacy-token-123",
  "ai_port": 7321,
  "relay_url": "https://relay.example.com",
  "profiles": [
    {"name": "old", "host": "1.2.3.4", "port": 22, "user": "root", "auth_type": "password", "password": "legacy-pass", "proxy_type": "none"}
  ]
}`
	if err := os.WriteFile(Path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load 旧配置失败: %v", err)
	}
	if cfg.Profiles[0].Password != "legacy-pass" {
		t.Fatalf("旧明文配置应原样可用: %+v", cfg)
	}
	// Load 内部已 Save → 磁盘升级为密文
	raw, obj := readRaw(t)
	for _, plain := range []string{"legacy-pass"} {
		if strings.Contains(raw, plain) {
			t.Fatalf("旧明文未被加密升级: %q\n%s", plain, raw)
		}
	}
	p0 := obj["profiles"].([]any)[0].(map[string]any)
	if !secret.IsEncrypted(p0["password"].(string)) {
		t.Fatalf("password 应升级为密文: %v", p0["password"])
	}
	// 再次加载仍能取回原值
	cfg2, _ := Load()
	if cfg2.Profiles[0].Password != "legacy-pass" {
		t.Fatalf("升级后往返不一致: %+v", cfg2)
	}
}

// TestSaveDoesNotMutateProfiles 反复保存不应把密文写回内存（否则连接会拿密文当口令）。
func TestSaveDoesNotMutateProfiles(t *testing.T) {
	isolate(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles = []Profile{{Name: "a", Host: "h", Port: 22, Password: "p1"}}
	for i := 0; i < 3; i++ {
		if err := cfg.Save(); err != nil {
			t.Fatal(err)
		}
		if cfg.Profiles[0].Password != "p1" {
			t.Fatalf("第 %d 次 Save 后内存被污染: %q", i+1, cfg.Profiles[0].Password)
		}
		reloaded, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.Profiles[0].Password != "p1" {
			t.Fatalf("第 %d 轮往返失败: %q", i+1, reloaded.Profiles[0].Password)
		}
		cfg = reloaded
	}
}

// TestSealerInfo 暴露加密后端信息（供 UI 展示）。
func TestSealerInfo(t *testing.T) {
	isolate(t)
	s, info := Sealer()
	if !s.Enabled() {
		t.Fatalf("加密应可用: %+v", info)
	}
	if info.Label == "" || info.KeyID == "" {
		t.Fatalf("后端信息不完整: %+v", info)
	}
}

// TestRdcliDefaults 远程协助（rdcli）信令/中继地址留空时回落官方缺省——
// 否则界面只会显示「未配置信令地址」而无处下手；已填写时绝不能被缺省顶掉。
func TestRdcliDefaults(t *testing.T) {
	isolate(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Rdcli.SignalURL != DefaultSignalURL || cfg.Rdcli.RelayURL != DefaultRdcliRelayURL {
		t.Fatalf("空 rdcli 配置未回落官方缺省: %+v", cfg.Rdcli)
	}
	if cfg.Rdcli.Transport != "tcp" {
		t.Fatalf("传输方式缺省应为 tcp，实际 %q", cfg.Rdcli.Transport)
	}

	// 自建服务端：显式地址必须原样保留
	cfg.Rdcli.SignalURL = "http://127.0.0.1:18080"
	cfg.Rdcli.RelayURL = "127.0.0.1:18443"
	cfg.Rdcli.Auth = "relay-secret"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Rdcli.SignalURL != "http://127.0.0.1:18080" || cfg2.Rdcli.RelayURL != "127.0.0.1:18443" {
		t.Fatalf("自建地址被缺省覆盖: %+v", cfg2.Rdcli)
	}
	// 共享口令落盘加密、读回明文（与其它凭据一致）
	raw, _ := readRaw(t)
	if strings.Contains(raw, "relay-secret") {
		t.Fatalf("rdcli.auth 不应以明文落盘:\n%s", raw)
	}
	if cfg2.Rdcli.Auth != "relay-secret" {
		t.Fatalf("rdcli.auth 应自动解密，实际 %q", cfg2.Rdcli.Auth)
	}
}
