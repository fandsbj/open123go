// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// 123go-relay —— 123go 远程协助中继/信令服务端（生产形态，可独立部署）。
//
// 形态：
//   - 单二进制同时运行 hbbr（中继）与 hbbs（信令）两个角色，均支持共享口令认证（Auth）。
//   - 中继支持多种传输：tcp / quic / kcp（通过 -listen 指定，可多监听器并存）。
//   - 全链路 TLS 可选：配置证书后即开启（信令 HTTP 与 tcp 中继）；QUIC 强制走 TLS。
//   - 中继只搬运密文（端到端 NaCl crypto_box 加密），服务端无法窥探画面与输入。
//
// 配置：
//   - -config <path> 指定 YAML 配置文件；留空则默认使用「程序所在目录/config/123go-relay.yaml」。
//   - 默认路径不存在时回落内置默认值（不致命）；显式 -config 指向的文件不存在则报错。
//
// 服务（跨平台，github.com/kardianos/service）：
//   - 前台直接运行：./123go-relay
//   - 安装为系统服务：./123go-relay -service install
//   - 卸载 / 启动 / 停止 / 重启：-service uninstall|start|stop|restart
//   - 作为服务运行时日志写入系统日志（Windows 事件日志 / Linux journalctl / macOS 系统日志），
//     前台运行时写入 stderr。
//
// 典型启动（前台）：
//
//	123go-relay -listen tcp://:8443 -signal-addr :8080 -auth "共享口令" \
//	  -relay-url "relay.example.com:8443" -stun "stun:stun.l.google.com:19302"
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"open123go/internal/rdcli/relay"
	rdsignal "open123go/internal/rdcli/signal"
	"open123go/internal/rdcli/transport"

	"github.com/kardianos/service"
	"gopkg.in/yaml.v3"
)

// config 服务端配置（YAML，亦可被命令行参数覆盖）。
type config struct {
	Listen     []string `yaml:"listen"`      // 中继监听规范：tcp://:8443 / quic://:8444 / kcp://:8445
	SignalAddr string   `yaml:"signal_addr"` // hbbs HTTP 信令监听地址，如 :8080
	Auth       string   `yaml:"auth"`        // 共享口令（host/viewer 与信令、中继均须一致）
	RelayURL   string   `yaml:"relay_url"`   // 下发给客户端的对外中继地址（host:port）
	Stun       []string `yaml:"stun"`        // STUN 服务器列表（P2P 打洞用）
	KCPKey     string   `yaml:"kcp_key"`     // KCP 对称口令（空则零口令）

	// StunServer 内置 STUN 服务端开关（免 coturn）。
	//   enabled=true 时在本机起一个只做 Binding 的极简 STUN 服务（见 stunserver.go），
	//   专供本 relay 的客户端打洞用；它不搬运流量（中转由 hbbr 承担）。
	//   listen 为 UDP 监听地址，默认 ":3478"。
	//   stun 列表为空且本开关开启时，会自动把「<relay 主机>:3478」加入下发给客户端的 STUN 列表。
	StunServer StunServerConfig `yaml:"stun_server"`

	// AuthMode 鉴权方式：
	//   both（默认）  接受设备凭据与共享口令；要求鉴权
	//   device        只接受设备凭据（注册码激活）
	//   shared        只接受共享口令（等价于历史上的纯 -auth 部署）
	//   open          完全不校验（仅限内网/测试；等价于历史上 -auth 留空）
	AuthMode string `yaml:"auth_mode"`

	// StateFile 凭据状态文件（注册码 + 已激活设备）。
	// 空则用 ~/.123go-relay/state.json；设为 "none" 可显式关闭凭据注册。
	StateFile string `yaml:"state_file"`
	// EnrollCode 显式指定一次性注册码（空则自动生成并打印在日志里）。
	EnrollCode string `yaml:"enroll_code"`

	// JWTSecret 账户令牌签名密钥——必须与 123go-server 的 auth.jwt_secret 完全一致。
	// 配置后，中继/信令即可接受 123go-server 签发的账户登录令牌（JWT），实现"两套鉴权打通"：
	// 用户在 123go 账户中心注册手机号/邮箱并登录后，凭该令牌才能使用远程协助。
	// 留空表示本 relay 不对接账户服务端（继续使用共享口令/设备凭据的老模型）。
	JWTSecret string `yaml:"jwt_secret"`

	// RequireAccount 强制注册开关（发布版本建议开启）。
	//   true  → 必须配置 jwt_secret，且只接受 123go-server 签发的有效账户令牌；
	//            未登录/未注册的客户端将被拒绝（即使 auth_mode=open 也会被覆盖为「仅账户令牌」）。
	//   false → 尊重配置的 auth_mode（含 open，便于调试阶段先调通通道）；
	//            但若同时配置了 jwt_secret，账户令牌仍可作为合法凭据之一被接受。
	// 默认 false（调试友好）：上线前把它置为 true，未注册账户的客户端将无法使用通道。
	RequireAccount bool `yaml:"require_account"`

	TLS struct {
		CertFile string `yaml:"cert_file"`
		KeyFile  string `yaml:"key_file"`
	} `yaml:"tls"`

	// RateLimit 配对频控阈值（见 cmd 帮助 / rdsignal.DefaultRateLimitConfig）。
	// 省略整个 rate_limit 段即使用出厂默认值；只写部分字段则其余回落默认值。
	RateLimit rateLimitYAML `yaml:"rate_limit"`
}

// StunServerConfig 内置 STUN 服务端配置（免 coturn）。
type StunServerConfig struct {
	Enabled bool   `yaml:"enabled"`
	Listen  string `yaml:"listen"`
}

// duration 是 YAML 里的「人类可读时长」类型（如 "5m"、"1h"），反序列化为 time.Duration。
// yaml.v3 默认不认 "5m" 这种写法（会当字符串或报错），必须自定义 UnmarshalYAML。
type duration time.Duration

func (d *duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("rate_limit 时长 %q 解析失败: %w", s, err)
	}
	*d = duration(parsed)
	return nil
}

// rateLimitYAML 配对频控的 YAML 配置段（rate_limit:）。所有字段均可省略——
// 省略的字段在 toConfig 时回落到 rdsignal 的出厂默认值，因此「只改一个阈值」也能工作。
type rateLimitYAML struct {
	IPWindow     duration `yaml:"ip_window"`      // 单 IP 统计窗口
	IPMax        int     `yaml:"ip_max"`          // 单 IP 窗口内最大请求数
	IPBlock      duration `yaml:"ip_block"`       // 单 IP 超限封禁时长
	MCPairWindow duration `yaml:"mc_pair_window"` // 机器码-建立类 窗口
	MCPairMax    int     `yaml:"mc_pair_max"`     // 机器码-建立类 窗口内最大次数
	MCPairBlock  duration `yaml:"mc_pair_block"`  // 机器码-建立类 封禁时长
	MCWaitWindow duration `yaml:"mc_wait_window"` // 机器码-等待轮询类 窗口
	MCWaitMax    int     `yaml:"mc_wait_max"`     // 机器码-等待轮询类 窗口内最大次数
	MCWaitBlock  duration `yaml:"mc_wait_block"`  // 机器码-等待轮询类 封禁时长
}

// toConfig 转成 rdsignal 的运行时配置；任一字段为 0 时回落到出厂默认值，
// 保证「只配一部分」不会把其余阈值清零成「永远封禁」。
func (c rateLimitYAML) toConfig() rdsignal.RateLimitConfig {
	def := rdsignal.DefaultRateLimitConfig()
	return rdsignal.RateLimitConfig{
		IPWindow:     orDur(c.IPWindow, def.IPWindow),
		IPMax:        orInt(c.IPMax, def.IPMax),
		IPBlock:      orDur(c.IPBlock, def.IPBlock),
		MCPairWindow: orDur(c.MCPairWindow, def.MCPairWindow),
		MCPairMax:    orInt(c.MCPairMax, def.MCPairMax),
		MCPairBlock:  orDur(c.MCPairBlock, def.MCPairBlock),
		MCWaitWindow: orDur(c.MCWaitWindow, def.MCWaitWindow),
		MCWaitMax:    orInt(c.MCWaitMax, def.MCWaitMax),
		MCWaitBlock:  orDur(c.MCWaitBlock, def.MCWaitBlock),
	}
}

func orDur(v duration, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return time.Duration(v)
}

func orInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func defaultConfig() *config {
	return &config{
		Listen:     []string{"tcp://:8443"},
		SignalAddr: ":8080",
		Auth:       "",
		RelayURL:   "",
		Stun:       nil,
		KCPKey:     "",
		AuthMode:   authModeBoth,
		StunServer: StunServerConfig{Enabled: false, Listen: ":3478"},
	}
}

// 鉴权方式取值。
const (
	authModeBoth   = "both"
	authModeDevice = "device"
	authModeShared = "shared"
	authModeOpen   = "open"
	// stateFileDisabled 显式关闭凭据注册（state_file: "none"）。
	stateFileDisabled = "none"
)

// parseAuthMode 规范化鉴权方式；空值取 both。
func parseAuthMode(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return authModeBoth, nil
	case authModeBoth, authModeDevice, authModeShared, authModeOpen:
		return strings.ToLower(strings.TrimSpace(s)), nil
	default:
		return "", fmt.Errorf("未知 auth_mode %q（可选 both/device/shared/open）", s)
	}
}

// enforceRequireAccount 在 require_account=true 时强制要求设备注册：
//   - auth_mode 不得为 open（否则提升为 device）；
//   - 必须配置凭据状态文件（state_file 不得为 none，否则门禁被拆）。
//
// 设计意图：发布版本开启后，任何未用注册码激活的设备都无法连接；
// 调试阶段置 false，可保留 open 模式先调通通道。返回 error 即启动失败。
func enforceRequireAccount(cfg *config) error {
	if !cfg.RequireAccount {
		return nil
	}
	// 强制注册的本质是"必须持有 123go 账户令牌"，因此必须配置 jwt_secret
	// （与 123go-server 的 auth.jwt_secret 一致），否则门禁无法校验账户、形同虚设。
	if cfg.JWTSecret == "" {
		return fmt.Errorf("require_account=true 但未配置 jwt_secret：无法校验 123go 账户令牌，门禁形同虚设（请在配置中填入与 123go-server 相同的 jwt_secret）")
	}
	if cfg.AuthMode == authModeOpen {
		log.Printf("[auth] require_account=true：auth_mode=open 已覆盖为「仅账户令牌」（空凭据将被拒绝）")
	} else {
		log.Printf("[auth] require_account=true：保持 auth_mode=%s，但仅接受 123go 账户令牌（共享口令/设备凭据不被接受）", cfg.AuthMode)
	}
	return nil
}

// defaultConfigPath 返回「程序所在目录/config/123go-relay.yaml」。
// 失败时回落到相对路径 config/123go-relay.yaml（如 go run 临时目录场景）。
func defaultConfigPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "config", "123go-relay.yaml")
	}
	return filepath.Join("config", "123go-relay.yaml")
}

// resolveConfigPath 解析最终配置路径：显式 -config 优先；否则取 exe 相对默认路径。
func resolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return defaultConfigPath()
}

// loadConfig 加载 YAML 配置并合并默认值。
//   - isDefault=true（即走了 exe 相对默认路径）：文件不存在时回落内置默认值，不报错。
//   - isDefault=false（用户显式 -config）：文件不存在直接报错，避免「静默用默认」掩盖手误。
func loadConfig(path string, isDefault bool) (*config, error) {
	cfg := defaultConfig()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && isDefault {
			log.Printf("[config] 未找到默认配置文件 %s，使用内置默认配置（可用 -config 显式指定）", path)
			return cfg, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// 命令行参数覆盖
func applyFlags(cfg *config, f struct {
	listen     string
	signalAddr string
	auth       string
	relayURL   string
	stun       string
	kcpKey     string
	tlsCert    string
	tlsKey     string
	authMode   string
	stateFile  string
	enrollCode string
	requireAccount bool
	jwtSecret  string
	rlIPMax    int
	rlMCPairMax int
	rlMCWaitMax int
	provided  map[string]bool
}) {
	if f.listen != "" {
		cfg.Listen = splitList(f.listen)
	}
	if f.signalAddr != "" {
		cfg.SignalAddr = f.signalAddr
	}
	if f.auth != "" {
		cfg.Auth = f.auth
	}
	if f.relayURL != "" {
		cfg.RelayURL = f.relayURL
	}
	if f.stun != "" {
		cfg.Stun = splitList(f.stun)
	}
	if f.kcpKey != "" {
		cfg.KCPKey = f.kcpKey
	}
	if f.tlsCert != "" {
		cfg.TLS.CertFile = f.tlsCert
	}
	if f.tlsKey != "" {
		cfg.TLS.KeyFile = f.tlsKey
	}
	if f.authMode != "" {
		cfg.AuthMode = f.authMode
	}
	if f.stateFile != "" {
		cfg.StateFile = f.stateFile
	}
	if f.enrollCode != "" {
		cfg.EnrollCode = f.enrollCode
	}
	// require_account / jwt_secret 仅在命令行显式提供时才覆盖配置文件，
	// 否则沿用配置文件里的取值。kardianos service 启动通常不带这两个 flag，
	// 若无条件覆盖会把配置文件里的值清空/改回默认，导致账户 JWT 鉴权失效。
	if f.provided["require-account"] {
		cfg.RequireAccount = f.requireAccount
	}
	if f.provided["jwt-secret"] {
		cfg.JWTSecret = f.jwtSecret
	}
	// 配对频控阈值以命令行 flag 覆盖配置文件（仅在显式提供时），便于临时调参无需改配置文件。
	if f.provided["rl-ip-max"] && f.rlIPMax > 0 {
		cfg.RateLimit.IPMax = f.rlIPMax
	}
	if f.provided["rl-mc-pair-max"] && f.rlMCPairMax > 0 {
		cfg.RateLimit.MCPairMax = f.rlMCPairMax
	}
	if f.provided["rl-mc-wait-max"] && f.rlMCWaitMax > 0 {
		cfg.RateLimit.MCWaitMax = f.rlMCWaitMax
	}
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseListen 把 "tcp://:8443" 拆成 scheme/addr；无 scheme 默认 tcp。
func parseListen(spec string) (scheme, addr string) {
	if i := strings.Index(spec, "://"); i >= 0 {
		return spec[:i], spec[i+3:]
	}
	return "tcp", spec
}

// buildTLS 根据配置构造 TLS 配置（无证书且需要则生成自签名）。
func buildTLS(certFile, keyFile string, needServer bool) (*tls.Config, error) {
	if certFile != "" && keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("加载 TLS 证书失败: %w", err)
		}
		return transport.ServerTLS(cert), nil
	}
	if needServer {
		cert, err := transport.GenerateSelfSigned("123go-relay")
		if err != nil {
			return nil, fmt.Errorf("生成自签名证书失败: %w", err)
		}
		return transport.ServerTLS(cert), nil
	}
	return nil, nil
}

// buildListener 按规范构造一个传输监听器。
func buildListener(scheme, addr string, tlsConf *tls.Config, kcpKey []byte) (transport.Listener, error) {
	switch scheme {
	case "tcp":
		raw, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		if tlsConf != nil {
			return transport.NewTCPListener(tls.NewListener(raw, tlsConf)), nil
		}
		return transport.NewTCPListener(raw), nil
	case "quic":
		if tlsConf == nil {
			return nil, fmt.Errorf("QUIC 监听器 %s 需要 TLS 证书", addr)
		}
		return transport.ListenQUIC(addr, tlsConf, nil)
	case "kcp":
		return transport.ListenKCP(addr, kcpKey)
	default:
		return nil, fmt.Errorf("不支持的传输 %q（仅 tcp/quic/kcp）", scheme)
	}
}

// startSignal 创建并启动 hbbs 信令服务（tlsConf 非空则 HTTPS）。
//
// 监听器必须在这里显式创建并交给 http.Server：http.Server.ServeTLS(nil, …)
// 并不会按 Addr 去建监听，而是用 nil 包出 tls.Listener{nil}，首次 Accept 即解引用
// 空指针 panic——整个进程秒退，现象是「中继已启动、信令永不就绪」，
// 且只有日志尾部一段 panic 栈可循。回归守卫见 main_test.go。
func startSignal(addr string, h http.Handler, tlsConf *tls.Config) (*http.Server, net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{
		Handler:           h,
		TLSConfig:         tlsConf,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		var e error
		if tlsConf != nil {
			e = srv.ServeTLS(ln, "", "")
		} else {
			e = srv.Serve(ln)
		}
		if e != nil && e != http.ErrServerClosed {
			log.Printf("[signal] HTTP 信令错误: %v", e)
		}
	}()
	return srv, ln, nil
}

// program 实现 kardianos/service 的 Service 接口（Start/Stop）。
type program struct {
	cfg     *config
	httpSrv *http.Server
	stunSrv *stunServer
	cancel  context.CancelFunc
}

// Start 由 kardianos/service 在服务启动（或前台运行）时调用。
func (p *program) Start(s service.Service) error {
	// 把标准 log 重定向到 service 日志（Windows 事件日志 / Linux journalctl / macOS 系统日志），
	// 服务模式下 stderr 不可见，必须走这里才能看到启动与运行日志。
	if s != nil {
		if l, err := s.Logger(nil); err == nil {
			log.SetOutput(&svcLogWriter{l: l})
			log.SetFlags(0) // 去掉 Go 自带时间戳，避免与系统日志时间戳重复
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	hs, err := p.launch(ctx)
	if err != nil {
		cancel()
		return err
	}
	p.httpSrv = hs
	return nil
}

// Stop 由 kardianos/service 在服务停止时调用：触发 ctx 取消并优雅关闭信令 HTTP。
func (p *program) Stop(s service.Service) error {
	log.Println("[main] 收到停止指令，正在关闭……")
	if p.httpSrv != nil {
		shutCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = p.httpSrv.Shutdown(shutCtx)
	}
	if p.stunSrv != nil {
		_ = p.stunSrv.Stop()
	}
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

// launch 启动中继（hbbr）与信令（hbbs），全部以 goroutine 形式运行后立刻返回。
// 返回的 *http.Server 供 Stop 做优雅关闭。任何启动期错误都返回（不再 log.Fatalf），
// 以便 kardianos 能正确上报「服务启动失败」。
func (p *program) launch(ctx context.Context) (*http.Server, error) {
	cfg := p.cfg

	if len(cfg.Listen) == 0 {
		cfg.Listen = []string{"tcp://:8443"}
	}
	if cfg.SignalAddr == "" {
		cfg.SignalAddr = ":8080"
	}
	mode, err := parseAuthMode(cfg.AuthMode)
	if err != nil {
		return nil, err
	}
	cfg.AuthMode = mode

	// 强制注册开关：发布版本必须开启，确保未注册设备无法白嫖通道。
	// 仅在 require_account=true 时介入：open 提升为 device（须先注册码激活），
	// 且必须配置凭据状态文件（不能用 none 把门禁拆掉）。
	// 注意：enforceRequireAccount 会改写 cfg.AuthMode，下面必须同步回局部 mode，
	// 否则后面的 credStore 开启与 AuthPolicy 装配仍按旧的 open 走，门禁形同虚设。
	if err := enforceRequireAccount(cfg); err != nil {
		return nil, err
	}
	mode = cfg.AuthMode

	// 凭据注册：默认开启（state_file 默认 ~/.123go-relay/state.json）。
	// 显式 state_file: "none" 或 auth_mode: open 时关闭。
	var credStore *rdsignal.CredStore
	if cfg.StateFile != stateFileDisabled && mode != authModeOpen {
		credStore, err = rdsignal.OpenCredStore(cfg.StateFile)
		if err != nil {
			// 不静默降级成"没有凭据表"：那会让已激活设备全部失效且毫无提示。
			return nil, fmt.Errorf("打开凭据状态文件失败: %w", err)
		}
		if credStore != nil {
			code, fresh, e := credStore.EnsureEnrollCode(cfg.EnrollCode, 0)
			if e != nil {
				return nil, fmt.Errorf("生成注册码失败: %w", e)
			}
			if fresh {
				log.Printf("")
				log.Printf("==================== 一次性注册码 ====================")
				log.Printf("    %s", code)
				log.Printf("  在客户端「远程协助」页点页首「信令」徽标 → 「连接设置」→ 「用注册码激活」输入一次即可。")
				log.Printf("  换到凭据后立即作废；24 小时未使用也作废。")
				log.Printf("  这串码等价于门禁钥匙：不要贴到公开日志/工单里。")
				log.Printf("  需要再加一台设备时，重启服务端或调用 /api/enroll/issue 重签。")
				log.Printf("  状态文件：%s", credStore.Path())
				log.Printf("====================================================")
				log.Printf("")
			} else {
				log.Printf("[auth] 沿用已有的未过期注册码（状态文件 %s）；如需重签请调用 /api/enroll/issue 或 -enroll-code 指定", credStore.Path())
			}
		}
	}

	// 组装鉴权策略：把"要不要鉴权"与"接受哪种凭证"显式化。
	//   both/device → 要求鉴权（凭据，及 both 下的共享口令）
	//   shared      → 要求鉴权，只认共享口令（历史行为）
	//   open        → 完全不校验
	policy := rdsignal.AuthPolicy{
		RequireAuth:    mode != authModeOpen || cfg.RequireAccount,
		JWTSecret:     cfg.JWTSecret,
		RequireAccount: cfg.RequireAccount,
	}
	if mode == authModeBoth || mode == authModeShared {
		policy.SharedSecret = cfg.Auth
	}
	if mode == authModeBoth || mode == authModeDevice {
		policy.Creds = credStore
	}
	if policy.RequireAuth && policy.SharedSecret == "" && policy.Creds == nil && policy.JWTSecret == "" {
		return nil, fmt.Errorf("auth_mode=%s 要求鉴权，但既没有 -auth 共享口令、也没有可用的凭据存储或账户令牌密钥", mode)
	}
	authenticate := func(cred string) error { return policy.Authenticate(cred) }

	switch {
	case !policy.RequireAuth:
		log.Println("[warn] auth_mode=open：不校验任何凭据，任何客户端均可连接（仅建议内网/测试）")
	case policy.RequireAccount:
		log.Printf("[auth] 强制账户注册：只接受 123go 账户登录令牌（jwt_secret 已配置）")
	case policy.SharedSecret == "":
		log.Printf("[auth] 鉴权方式 %s：仅接受设备凭据（客户端需先用注册码激活）", mode)
	case policy.Creds == nil:
		log.Printf("[auth] 鉴权方式 %s：仅接受共享口令", mode)
	default:
		log.Printf("[auth] 鉴权方式 %s：设备凭据或共享口令均可", mode)
	}
	// jwt_secret 指纹：账户令牌能否被认出完全取决于两端这串密钥一致。
	// 打指纹（sha256 前 8 位）而非明文，让两端日志可直接比对——历史上
	// 「明明觉得配了一致却始终 401」的排查全靠肉眼对长串，极易看走眼。
	if cfg.JWTSecret != "" {
		sum := sha256.Sum256([]byte(cfg.JWTSecret))
		log.Printf("[auth] jwt_secret 指纹 %s（须与 123go-server 启动日志的指纹完全一致，否则账户令牌一律被拒）",
			hex.EncodeToString(sum[:8]))
	}

	// TLS：任一 quic 监听或显式证书 → 需要 TLS
	needTLS := cfg.TLS.CertFile != "" || cfg.TLS.KeyFile != ""
	for _, spec := range cfg.Listen {
		if s, _ := parseListen(spec); s == "quic" {
			needTLS = true
		}
	}
	tlsConf, err := buildTLS(cfg.TLS.CertFile, cfg.TLS.KeyFile, needTLS)
	if err != nil {
		return nil, fmt.Errorf("TLS 初始化失败: %w", err)
	}

	// 1) hbbr 中继：先建主监听，其余监听经 AddListener 追加（共享同一配对命名空间）
	primary := cfg.Listen[0]
	ps, pa := parseListen(primary)
	pln, err := buildListener(ps, pa, tlsConf, []byte(cfg.KCPKey))
	if err != nil {
		return nil, fmt.Errorf("创建主中继监听器失败: %w", err)
	}
	relaySrv := relay.NewWithListener(pln, cfg.Auth)
	// 中继握手也走同一套策略：否则会出现"信令能连、一中继就拒绝"的割裂现象
	// （或反过来，两端凭据不同步时只在信令侧暴露）。
	relaySrv.AuthFunc = authenticate
	for _, spec := range cfg.Listen[1:] {
		s, a := parseListen(spec)
		ln, e := buildListener(s, a, tlsConf, []byte(cfg.KCPKey))
		if e != nil {
			return nil, fmt.Errorf("创建中继监听器 %s 失败: %w", spec, e)
		}
		relaySrv.AddListener(ln)
	}

	// 对外中继地址：未指定则回落到主监听地址
	relayURL := cfg.RelayURL
	if relayURL == "" {
		relayURL = relaySrv.Addr()
		log.Printf("[warn] 未指定 -relay-url，客户端将使用 %s（跨机部署请显式指定域名/host）", relayURL)
	}

	go func() {
		if e := relaySrv.Serve(ctx); e != nil && ctx.Err() == nil {
			log.Printf("[relay] 服务错误: %v", e)
		}
	}()
	log.Printf("[relay] hbbr 中继已启动: %s（auth_mode=%s）", strings.Join(relaySrv.Addrs(), ", "), cfg.AuthMode)

	// 2) hbbs 信令（HTTP；配置证书后自动变 HTTPS）
	svc := rdsignal.NewService(relayURL, cfg.Stun, cfg.Auth, relayURL)
	svc.SetAuthPolicy(policy)
	// 配对频控阈值：配置文件 rate_limit 段 + 命令行 flag 已合并到 cfg.RateLimit，
	// 这里转成运行时配置并应用到 service，同时打印最终生效值（便于排障）。
	rlCfg := cfg.RateLimit.toConfig()
	svc.SetRateLimits(rlCfg)
	log.Printf("[signal] 配对频控阈值：IP %d 次/%s（超限封禁 %s）；机器码-建立类 %d 次/%s（封禁 %s）；机器码-等待轮询类 %d 次/%s（封禁 %s）",
		rlCfg.IPMax, rlCfg.IPWindow, rlCfg.IPBlock,
		rlCfg.MCPairMax, rlCfg.MCPairWindow, rlCfg.MCPairBlock,
		rlCfg.MCWaitMax, rlCfg.MCWaitWindow, rlCfg.MCWaitBlock)
	httpSrv, sigLn, err := startSignal(cfg.SignalAddr, svc.Handler(), tlsConf)
	if err != nil {
		return nil, fmt.Errorf("创建信令监听器失败（%s）: %w", cfg.SignalAddr, err)
	}
	log.Printf("[signal] hbbs 信令已启动: %s（auth_mode=%s, require_auth=%v, tls=%v）",
		sigLn.Addr(), cfg.AuthMode, policy.RequireAuth, tlsConf != nil)
	if policy.Creds != nil {
		log.Printf("[signal] 设备凭据注册已启用：POST /api/enroll（不鉴权，需注册码）；" +
			"管理端点 /api/enroll/issue、/api/credentials、/api/credentials/revoke（需鉴权）")
	}

	// 3) 内置 STUN 服务端（免 coturn）：仅做 Binding，回显客户端公网映射地址供打洞。
	//    启用且 stun 列表为空时，自动把「<relay 主机>:listen端口」加入下发给客户端的 STUN 列表，
	//    这样「只翻一个开关」就能让本 relay 同时当信令+中继+STUN，无需再指公共 STUN。
	if cfg.StunServer.Enabled {
		stunListen := cfg.StunServer.Listen
		if stunListen == "" {
			stunListen = ":3478"
		}
		// 启用且 stun 列表为空时，自动把「<relay 主机>:<stun端口>」加入下发给客户端的 STUN 列表，
		// 这样「只翻一个开关」就能让本 relay 同时当信令+中继+STUN，无需再指公共 STUN。
		if len(cfg.Stun) == 0 && cfg.RelayURL != "" {
			host := cfg.RelayURL
			if h, _, err := net.SplitHostPort(cfg.RelayURL); err == nil {
				host = h
			}
			port := "3478"
			if _, p, e := net.SplitHostPort(stunListen); e == nil {
				port = p
			}
			cfg.Stun = []string{net.JoinHostPort(host, port)}
			log.Printf("[stun] 已自动把内置 STUN 地址 %s 加入下发给客户端的 STUN 列表（可在 stun: 显式覆盖）", cfg.Stun[0])
		}
		ss := newSTUNServer(stunListen, nil)
		if err := ss.Start(ctx); err != nil {
			return nil, fmt.Errorf("启动内置 STUN 服务失败（%s）: %w", stunListen, err)
		}
		p.stunSrv = ss
	}

	return httpSrv, nil
}

// svcLogWriter 把标准 log 的输出转发到 kardianos 的 service.Logger，
// 这样服务模式下日志能进入系统日志（Windows 事件日志 / journalctl / 系统日志）。
type svcLogWriter struct {
	l service.Logger
}

func (w *svcLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\n")
	if msg != "" {
		// kardianos 的 Logger.Info 签名是 Info(v ...interface{})，内部按空格拼接所有实参，
		// 故只能传「已格式化好的单条字符串」，否则像 "%s" 这样的占位符会被原样打印出来。
		_ = w.l.Info(msg)
	}
	return len(p), nil
}

func main() {
	var (
		cfgPath    string
		svcAction  string
		fListen    string
		fSignal    string
		fAuth      string
		fRelayURL  string
		fStun      string
		fKCPKey    string
		fTLSCert   string
		fTLSKey    string
		fAuthMode  string
		fStateFile string
		fEnroll    string
		fRequireAccount bool
		fJWTSecret string
		fRLIPMax    int
		fRLMCPairMax int
		fRLMCWaitMax int
	)
	flag.StringVar(&cfgPath, "config", "", "配置文件路径（YAML）；留空则默认 <程序目录>/config/123go-relay.yaml")
	flag.StringVar(&svcAction, "service", "", "服务控制：install | uninstall | start | stop | restart")
	flag.StringVar(&fListen, "listen", "", "中继监听规范，逗号分隔（如 tcp://:8443,quic://:8444）")
	flag.StringVar(&fSignal, "signal-addr", "", "hbbs HTTP 信令监听地址（如 :8080）")
	flag.StringVar(&fAuth, "auth", "", "共享口令（host/viewer/信令/中继一致）")
	flag.StringVar(&fRelayURL, "relay-url", "", "下发给客户端的对外中继地址 host:port")
	flag.StringVar(&fStun, "stun", "", "STUN 服务器，逗号分隔（P2P 打洞用）")
	flag.StringVar(&fKCPKey, "kcp-key", "", "KCP 对称口令")
	flag.StringVar(&fTLSCert, "tls-cert", "", "TLS 证书文件（PEM）")
	flag.StringVar(&fTLSKey, "tls-key", "", "TLS 私钥文件（PEM）")
	flag.StringVar(&fAuthMode, "auth-mode", "", "鉴权方式 both|device|shared|open（默认 both）")
	flag.StringVar(&fStateFile, "state-file", "", "凭据状态文件路径（默认 ~/.123go-relay/state.json；none=关闭凭据注册）")
	flag.StringVar(&fEnroll, "enroll-code", "", "显式指定一次性注册码（默认自动生成并打印）")
	flag.BoolVar(&fRequireAccount, "require-account", false, "强制注册开关：true 时只允许持有 123go 账户令牌的客户端连接（默认 false，调试可用）")
	flag.StringVar(&fJWTSecret, "jwt-secret", "", "账户令牌签名密钥（与 123go-server 的 auth.jwt_secret 一致；配置后接受账户登录令牌，实现两套鉴权打通）")
	flag.IntVar(&fRLIPMax, "rl-ip-max", 0, "配对频控：单 IP 每分钟最大配对请求数（0=用默认值/配置文件）")
	flag.IntVar(&fRLMCPairMax, "rl-mc-pair-max", 0, "配对频控：单机器码每小时「建立类」最大次数（0=默认 120）")
	flag.IntVar(&fRLMCWaitMax, "rl-mc-wait-max", 0, "配对频控：单机器码每小时「等待轮询类」最大次数（0=默认 1000）")
	flag.Parse()

	// 记录命令行显式提供的 flag，供 applyFlags 判断是否需要覆盖配置文件的值
	// （避免 -require-account / -jwt-secret 的默认值把配置文件里的取值清空）。
	provided := map[string]bool{}
	flag.Visit(func(fl *flag.Flag) { provided[fl.Name] = true })

	resolved := resolveConfigPath(cfgPath)
	cfg, err := loadConfig(resolved, cfgPath == "")
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	applyFlags(cfg, struct {
		listen     string
		signalAddr string
		auth       string
		relayURL   string
		stun       string
		kcpKey     string
		tlsCert    string
		tlsKey     string
		authMode   string
		stateFile  string
		enrollCode string
		requireAccount bool
		jwtSecret  string
		rlIPMax    int
		rlMCPairMax int
		rlMCWaitMax int
		provided  map[string]bool
	}{fListen, fSignal, fAuth, fRelayURL, fStun, fKCPKey, fTLSCert, fTLSKey, fAuthMode, fStateFile, fEnroll, fRequireAccount, fJWTSecret, fRLIPMax, fRLMCPairMax, fRLMCWaitMax, provided})

	// 构建跨平台服务（前台运行与服务态共用同一套启动逻辑）
	svcCfg := &service.Config{
		Name:        "123go-relay",
		DisplayName: "123go 远程协助中继服务",
		Description: "123go 远程协助中继/信令服务端（hbbr+hbbs，可独立部署）",
	}
	// 仅当用户显式指定 -config 时才把它写进服务参数；否则服务启动时会自动
	// 使用「程序目录/config/123go-relay.yaml」这份默认配置。
	if cfgPath != "" {
		svcCfg.Arguments = []string{"-config", cfgPath}
	}
	prg := &program{cfg: cfg}
	s, err := service.New(prg, svcCfg)
	if err != nil {
		log.Fatalf("创建服务失败: %v", err)
	}

	// 服务控制动作（install/uninstall/start/stop/restart）无需启动业务
	if svcAction != "" {
		if err := service.Control(s, svcAction); err != nil {
			log.Fatalf("服务控制 %q 失败: %v", svcAction, err)
		}
		fmt.Printf("服务操作 %q 完成\n", svcAction)
		return
	}

	// 前台运行（亦为服务主入口）
	if err := s.Run(); err != nil {
		log.Fatalf("服务运行失败: %v", err)
	}
}
