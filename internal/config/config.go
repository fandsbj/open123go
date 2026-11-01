// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package config 提供 123go 客户端配置的加载与持久化。
// 配置文件位于 ~/.123go/config.json。
//
// 落盘规则：billing.api_key 以及 profiles 里的连接凭据
// （password / private_key / proxy_pass）一律经 internal/secret 加密后再写入，
// 读取时自动解密——因此内存里的 Config 始终是明文可用状态，磁盘上不是。
// 首次运行旧版明文配置时，Load 原样读入、Save 时自动转为密文。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"

	"open123go/internal/secret"
)

// 官方远程协助服务端（123go-relay）缺省地址；config.json 里的 rdcli.* 为空时回落到这里，
// 用户自建服务端时在「远程协助 → 信令设置」或 config.json 里覆盖即可。
const (
	// DefaultSignalURL hbbs 信令服务基址（123go-relay 的 HTTP 端点，客户端按 <base>/api/health 探活）
	DefaultSignalURL = "https://relay.example.com"
	// DefaultRdcliRelayURL hbbr 中继地址（host:port，受助机侧直连）
	DefaultRdcliRelayURL = "relay.example.com:18443"
)

// Config 应用配置。
type Config struct {
	// RelayURL 远程协助中继服务端地址（类 bitbang 服务器）
	RelayURL string `json:"relay_url"`
	// Theme 界面风格（主题）标识，默认 deep；取值见 internal/app/settings.go 的白名单
	Theme string `json:"theme,omitempty"`
	// LocalPath 上次使用的本机目录（SFTP 左栏），下次启动直接打开该目录；
	// 为空表示从未使用过（首次运行），此时回落到用户主目录。
	LocalPath string `json:"local_path,omitempty"`
	// Profiles 已保存的连接配置（凭据落盘加密）
	Profiles []Profile `json:"profiles"`
	// Rdcli 远程协助（屏幕协助 + 文件传输）客户端配置。
	Rdcli RdcliConfig `json:"rdcli,omitempty"`
}

// RdcliConfig 远程协助（rdcli）客户端配置。
type RdcliConfig struct {
	SignalURL string   `json:"signal_url"`          // hbbs 信令 HTTP 基址（如 http://relay.example.com:8080）
	RelayURL  string   `json:"relay_url"`           // hbbr 中继地址 host:port（受助机侧直连用）
	Auth      string   `json:"auth"`                // 共享口令（落盘加密）
	Transport string   `json:"transport,omitempty"` // tcp/quic/kcp（默认 tcp）
	KCPKey    string   `json:"kcp_key,omitempty"`   // KCP 对称口令（落盘加密）
	Stun      []string `json:"stun,omitempty"`      // STUN 服务器（P2P 打洞用）
	// AuthToken 设备凭据（`c1.<id>.<secret>`，落盘加密）。
	//
	// 由「一次性注册码」向服务端换得，与 Auth 是**二选一**的关系：
	// AuthToken 优先，为空时才用 Auth。这样老部署不用改任何配置就能继续跑，
	// 新部署则不必再手抄口令到三处（见 internal/rdcli/signal/credential.go）。
	AuthToken string `json:"auth_token,omitempty"`
	// DeviceID 本机标识（落盘，首次使用时生成）。仅用于在服务端凭据列表里
	// 区分是哪台设备，**不是**安全凭据——真正的凭证是 AuthToken 里的 secret。
	DeviceID string `json:"device_id,omitempty"`
	// P2P 是否尝试 UDP 打洞直连（nil = 开启）。
	// 关闭后一律经服务器中继——排查"画面卡但服务端正常"时可临时关掉做对照。
	P2P *bool `json:"p2p,omitempty"`
	// P2PPort 本地 P2P UDP 套接字绑定的固定端口（0 = 系统随机分配，默认）。
	//
	// 受助机（被控端）常因 Windows Defender 防火墙按"入站 UDP + 未知端口"默认丢弃
	// P2P 探通包，导致宿主机↔虚拟机这类同网段直连时通时不通（首次运行弹过允许、之后
	// 规则失效）。固定端口后，只需在受助机建一条"按端口"的持久入站放行规则即可根治。
	// 绑定失败会自动回退随机端口，不因此中断打洞。建议取值如 39180。
	P2PPort int `json:"p2p_port,omitempty"`
}

// P2PEnabled 是否启用 P2P 打洞（未配置时默认开启）。
func (r RdcliConfig) P2PEnabled() bool { return r.P2P == nil || *r.P2P }

// Profile 一个服务器连接配置（书签，持久化于 config.json）。
// 说明：本工具为纯本地单用户运维助手，password / private_key / proxy_pass
// 以 AES-256-GCM 加密后存于 ~/.123go/config.json（主密钥由平台托管，
// 见 internal/secret）；内存中为明文，供连接时直接使用。
type Profile struct {
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	AuthType   string `json:"auth_type"` // password | key
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	ProxyType  string `json:"proxy_type"` // none | socks5 | http | https
	ProxyAddr  string `json:"proxy_addr"`
	ProxyUser  string `json:"proxy_user"`
	ProxyPass  string `json:"proxy_pass"`
}

// forDir 是加密封套器的获取入口（提为变量，便于测试替换）。
var forDir = secret.ForDir

// Sealer 返回配置文件所用的加密封套器（不可用时返回 nil，即降级为明文）。
func Sealer() (*secret.Sealer, secret.Info) { return forDir(Dir()) }

// sealField 加密单个字段；失败时保持明文并记录（极罕见：仅系统熵源异常）。
func sealField(s *secret.Sealer, v string) string {
	if v == "" {
		return v
	}
	out, err := s.Seal(v)
	if err != nil {
		log.Printf("[config] 加密失败，该字段将以明文保存: %v", err)
		return v
	}
	return out
}

// openField 解密单个字段；失败时保留密文（不丢数据）并记录。
func openField(s *secret.Sealer, v, what string) string {
	if v == "" {
		return v
	}
	out, err := s.Open(v)
	if err != nil {
		log.Printf("[config] %s 解密失败，保留原值: %v", what, err)
		return v
	}
	return out
}

// forDisk 返回用于落盘的副本：profiles 深拷贝后加密各敏感字段，
// 不修改内存中的原值（调用方拿到的 c 仍可直接用于连接）。
func (c *Config) forDisk() *Config {
	s, _ := Sealer()
	if !s.Enabled() {
		return c
	}
	cp := *c // 值拷贝：Profiles 切片需另行深拷贝，避免改到原数组
	if len(c.Profiles) > 0 {
		cp.Profiles = make([]Profile, len(c.Profiles))
		copy(cp.Profiles, c.Profiles)
		for i := range cp.Profiles {
			cp.Profiles[i].Password = sealField(s, cp.Profiles[i].Password)
			cp.Profiles[i].PrivateKey = sealField(s, cp.Profiles[i].PrivateKey)
			cp.Profiles[i].ProxyPass = sealField(s, cp.Profiles[i].ProxyPass)
		}
	}
	cp.Rdcli.Auth = sealField(s, cp.Rdcli.Auth)
	cp.Rdcli.AuthToken = sealField(s, cp.Rdcli.AuthToken)
	cp.Rdcli.KCPKey = sealField(s, cp.Rdcli.KCPKey)
	return &cp
}

// unseal 就地把磁盘读入的密文字段解密为明文。
func (c *Config) unseal() {
	s, _ := Sealer()
	c.Rdcli.Auth = openField(s, c.Rdcli.Auth, "rdcli 共享口令")
	c.Rdcli.AuthToken = openField(s, c.Rdcli.AuthToken, "rdcli 设备凭据")
	c.Rdcli.KCPKey = openField(s, c.Rdcli.KCPKey, "rdcli KCP 口令")
	for i := range c.Profiles {
		c.Profiles[i].Password = openField(s, c.Profiles[i].Password, "连接密码")
		c.Profiles[i].PrivateKey = openField(s, c.Profiles[i].PrivateKey, "连接私钥")
		c.Profiles[i].ProxyPass = openField(s, c.Profiles[i].ProxyPass, "代理密码")
	}
}

// KnownHostsPath 返回 known_hosts 文件完整路径（~/.123go/known_hosts）。
func KnownHostsPath() string { return filepath.Join(Dir(), "known_hosts") }

// Dir 返回配置目录（~/.123go）。
func Dir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".123go"
	}
	return filepath.Join(home, ".123go")
}

// Path 配置文件完整路径。
func Path() string { return filepath.Join(Dir(), "config.json") }

// Load 读取配置；文件不存在则创建默认配置。
// 磁盘上的密文字段在此处自动解密，返回的 Config 一律为明文可用状态。
func Load() (*Config, error) {
	cfg := &Config{
		RelayURL: DefaultSignalURL,
	}
	data, err := os.ReadFile(Path())
	if err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, err
		}
		cfg.unseal()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if cfg.RelayURL == "" {
		cfg.RelayURL = DefaultSignalURL
	}
	// rdcli（屏幕协助）信令/中继地址：留空即回落官方缺省，避免界面只显示
	// 「未配置信令地址」而让用户无处下手；自建服务端时覆盖即可。
	if cfg.Rdcli.SignalURL == "" {
		cfg.Rdcli.SignalURL = DefaultSignalURL
	}
	if cfg.Rdcli.RelayURL == "" {
		cfg.Rdcli.RelayURL = DefaultRdcliRelayURL
	}
	if cfg.Rdcli.Transport == "" {
		cfg.Rdcli.Transport = "tcp"
	}
	if cfg.Theme == "" {
		cfg.Theme = "deep" // 默认风格（取值白名单见 internal/app/settings.go）
	}
	_ = cfg.Save()
	return cfg, nil
}

// Save 持久化配置到 ~/.123go/config.json（敏感字段加密后落盘，文件权限 0600）。
func (c *Config) Save() error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c.forDisk(), "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(Path(), data, 0o600)
}

// writeAtomic 先写临时文件再改名，避免写入过程中崩溃留下半截配置。
func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	// Windows 上 Chmod 仅映射只读位，失败不致命，忽略即可
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// randomToken 生成 n 字节的十六进制随机令牌。
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // 系统熵源不可用属于致命错误
	}
	return hex.EncodeToString(b)
}
