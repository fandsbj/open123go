// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package netx 提供对国产 OS（银河麒麟等）网络环境友好的网络工具。
//
// 核心问题：部分国产系统把 IPv6 nameserver（如 fec0::3）写入 /etc/resolv.conf，
// 但进程没有权限发送 IPv6 UDP DNS 报文，导致 Go 原生解析器解析域名时直接失败
// （write udp [fec0::...]:port->[fec0::3]:53: write: permission denied），
// 而 ping 等走系统 libc 的工具却能正常工作。
//
// 解决方案：
//  1. InstallResolver 把进程级 DNS 解析器替换为「遇到 IPv6 nameserver 就将其
//     改写为第一个可用的 IPv4 nameserver 地址」的解析器，一处修复覆盖全进程所有 DNS
//     （HTTP 账户登录、SSH/SFTP、relay、STUN、短信网关等按主机名拨号的路径都受益）。
//  2. 仅在 /etc/resolv.conf 中确实存在 IPv4 nameserver 时才做 IPv6→IPv4 改写，
//     避免误杀纯 IPv6 环境（那种情况下 IPv6 nameserver 是唯一可用的）。
//  3. NewClient 在 http.DefaultTransport 基础上挂一个优先 IPv4 连接的 DialContext，
//     保留 HTTP/2 与代理默认行为。
//  4. DialContextPreferIPv4 把「解析」与「拨号」解耦：解析按「系统解析（/etc/hosts →
//     `ping -c1`（走 libc/getaddrinfo，与 ping 命令、conference(CGO) 同源）→
//     `getent ahosts`/`getent hosts`/`nslookup`，带 5s 缓存）→ 公共 DNS（TCP 53 直连）
//     → Go resolver（IPv6→IPv4 改写）→ 本地 IPv4 nameserver TCP DNS」的来源优先级进行，
//     任一步解析成功即优先 IPv4 拨号；若某来源所有 IP 都拨不通再回落下一来源。每路来源
//     独立限时 sourceTimeout，任一路卡死（如本地 NAT DNS 代理只答 UDP 不答 TCP）都会被
//     取消并回落，避免整体挂起。这样在「系统 DNS 正常、但 Go 自带 resolver 被安全策略
//     拦截」的受限虚拟机上，登录会秒级走通。每一步错误都会透传，便于诊断。
package netx

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// resolverDialTimeout 是目标 TCP 连接尝试的超时；
// 国产 OS / 慢网络环境下 5s 经常不够，放宽到 10s。
// dnsConnectTimeout 是「连 DNS 服务器」的超时，刻意比目标连接更短，
// 让被拦的 DNS 查询快速失败、尽快回落到系统解析 / 公共 DNS。
const (
	resolverDialTimeout = 10 * time.Second
	dnsConnectTimeout   = 5 * time.Second

	// sourceTimeout 是「单路解析来源」的最大耗时。每路来源（系统解析/公共 DNS/
	// Go resolver/本地 TCP DNS）各自独立限时，任一来源卡死（如本地 NAT DNS 代理
	// 只答 UDP 不答 TCP）都会在 sourceTimeout 内被取消并回落下一来源，避免整体挂起。
	sourceTimeout = 6 * time.Second
)

var (
	safeOnce  sync.Once
	safeRes   *net.Resolver
	resolvMu  sync.Mutex
	resolvV4  string // 第一个 IPv4 nameserver地址（host:53），空表示没有
	resolvSet bool

	// sysCache：系统解析（/etc/hosts + getent）结果缓存，避免每次拨号都 fork getent。
	sysCacheMu sync.Mutex
	sysCache   = map[string]sysCacheEntry{}

	// hostOverrides：静态主机名→IP 覆盖表，优先级高于 /etc/hosts 与所有动态解析。
	// 用于「进程内 DNS 被系统安全策略拦截、但网络实际可达」的受限虚拟机：
	// 用户只需在账户设置里填入域名对应的真实 IP，即可绕过所有被拦截的 DNS 路径。
	overrideMu    sync.Mutex
	hostOverrides = map[string]string{} // host(小写) -> ip
)

// sysCacheEntry 是系统解析缓存项。
type sysCacheEntry struct {
	ips []net.IP
	exp time.Time
}

// sysCacheTTL 系统解析缓存有效期；受限环境下 DNS 很少瞬变，5s 足够避免重复 fork。
const sysCacheTTL = 5 * time.Second

// ---- 跨来源解析结果缓存（netx 层） ----
//
// cachedSystemResolve 只缓存「系统解析」一路的成功结果；若成功来自 Go resolver /
// 公共 DNS 等其它来源，下一次拨号仍要把整条来源链重走一遍——当链上有慢来源
// （如本机实测：公共 TCP DNS 全部 i/o timeout，各吃满 5s）时，每个新连接都要
// 白白付出数秒代价，短超时的探活（relaycheck 5s）直接超时。
// 这里把「任一来源解析成功」的最终结果按主机缓存（TTL 30s），命中后直接拨号验证；
// 拨不通再失效回源，兼顾服务端换 IP 的场景。
const resolvedTTL = 30 * time.Second

var (
	resolvedMu sync.Mutex
	resolved   = map[string]resolvedEntry{}
)

type resolvedEntry struct {
	ips []net.IP
	exp time.Time
}

func cachedResolvedLookup(host string) ([]net.IP, bool) {
	resolvedMu.Lock()
	defer resolvedMu.Unlock()
	e, ok := resolved[host]
	if !ok || time.Now().After(e.exp) {
		return nil, false
	}
	return append([]net.IP(nil), e.ips...), true
}

func storeResolved(host string, ips []net.IP) {
	resolvedMu.Lock()
	resolved[host] = resolvedEntry{ips: append([]net.IP(nil), ips...), exp: time.Now().Add(resolvedTTL)}
	resolvedMu.Unlock()
}

func invalidateResolved(host string) {
	resolvedMu.Lock()
	delete(resolved, host)
	resolvedMu.Unlock()
}

// firstV4NameserverIn 从 /etc/resolv.conf 内容里提取第一个 IPv4 nameserver 地址（host）。
// 用于决定「IPv6 nameserver 是否可安全改写」：只有当存在 IPv4 nameserver 时，
// 改写才不会让解析彻底无路可走。
func firstV4NameserverIn(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "nameserver") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if ip := net.ParseIP(f[1]); ip != nil && ip.To4() != nil {
			return f[1]
		}
	}
	return ""
}

// v4NameserverAddr 读取 /etc/resolv.conf 返回第一个 IPv4 nameserver 的 host:53。
// 文件缺失/不可读（Windows/macOS 或非 systemd-resolved 环境）返回空字符串。
func v4NameserverAddr() string {
	resolvMu.Lock()
	defer resolvMu.Unlock()
	if resolvSet {
		return resolvV4
	}
	resolvSet = true
	data, err := os.ReadFile("/etc/resolv.conf")
	if err == nil {
		if host := firstV4NameserverIn(string(data)); host != "" {
			resolvV4 = net.JoinHostPort(host, "53")
			if debug() {
				log.Printf("[netx] /etc/resolv.conf 首选 IPv4 nameserver=%s", resolvV4)
			}
		} else if debug() {
			log.Printf("[netx] /etc/resolv.conf 未找到 IPv4 nameserver")
		}
	} else if debug() {
		log.Printf("[netx] 读取 /etc/resolv.conf 失败: %v", err)
	}
	return resolvV4
}

// debug 是否开启 netx 诊断日志（通过 NETX_DEBUG=1 开启）。
func debug() bool {
	return os.Getenv("NETX_DEBUG") == "1"
}

// safeResolver 返回国产 OS 友好的 DNS 解析器（进程级单例）。
//
// 在国产 OS 上，/etc/resolv.conf 常出现 IPv6 nameserver（fec0::3 等），
// 但内核/安全策略会拦截 IPv6 UDP DNS 报文，导致 Go 原生解析器报
// "write udp ... permission"。本解析器遇到 IPv6 nameserver 时，
// 若系统里还有 IPv4 nameserver，则把连接目标**改写为第一个 IPv4 nameserver**
//（不再依赖 Go resolver 自行回退，因为实测它不会回退）。
// 仅当没有 IPv4 nameserver 时才保留原 IPv6 地址（不误杀纯 IPv6 环境）。
//
// 额外保险：强制 nameserver 连接走 TCP。部分国产 OS 对普通进程的 UDP DNS
// 查询同样做权限拦截，而 TCP DNS 通常放行；同时 TCP 也能避免 UDP 大响应被截断。
func safeResolver() *net.Resolver {
	safeOnce.Do(func() {
		safeRes = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				if debug() {
					log.Printf("[netx] resolver dial network=%s address=%s", network, address)
				}
				if host, _, err := net.SplitHostPort(address); err == nil {
					if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
						// IPv6 nameserver：如果系统还有 IPv4 nameserver，改写到 IPv4。
						if v4 := v4NameserverAddr(); v4 != "" {
							if debug() {
								log.Printf("[netx] rewrite IPv6 nameserver %s -> %s", address, v4)
							}
							address = v4
						}
					}
				}
				// 不再强制 TCP：受限 VM（如 VirtualBox NAT 类 DNS 代理 10.0.2.3）只答
				// UDP、不答 TCP，强制 TCP 会让连接建立后查询永远无响应而卡死。让 Go 走
				// 默认 UDP，即便被 EPERM 拦截也只是快速失败，随后由系统解析/公共 DNS 兜底。
				d := &net.Dialer{Timeout: dnsConnectTimeout}
				return d.DialContext(ctx, network, address)
			},
		}
	})
	return safeRes
}

// InstallResolver 把进程级 DNS 解析器替换为安全解析器。
// 应在 main 启动时尽早调用（在任何网络请求之前），使所有按主机名拨号的路径
// （HTTP/SSH/SFTP/relay/STUN/短信网关）都自动受益，无需逐个改造。
func InstallResolver() {
	net.DefaultResolver = safeResolver()
	if debug() {
		log.Printf("[netx] resolver installed v2026-09-29 (system->local-tcp-dns->go-resolver->public)")
	}
}

// fallbackResolve 在 Go resolver 失败时尝试系统级解析。
//
// 国产 OS 上 Go 的纯 Go resolver 可能因 UDP/TCP DNS 被拦截而失败，
// 但系统工具（ping/getent）仍可走 libc/NSS 解析。本函数按优先级：
//  1. 读 /etc/hosts；2. 执行 getent ahosts <host>。
// 返回的 IP 优先 IPv4，并去重。
func fallbackResolve(ctx context.Context, host string) ([]net.IP, error) {
	// 静态覆盖最高优先级：受限虚拟机 DNS 被拦截、但网络可达时，使用用户配置的服务器 IP 直连。
	if ips := lookupOverride(host); len(ips) > 0 {
		if debug() {
			log.Printf("[netx] fallback override %s -> %v", host, ips)
		}
		return ips, nil
	}
	if ips := lookupHosts(host); len(ips) > 0 {
		if debug() {
			log.Printf("[netx] fallback /etc/hosts %s -> %v", host, ips)
		}
		return ips, nil
	}
	if runtime.GOOS == "windows" {
		// Windows：Go resolver + 系统 DNS 足够，不需要系统级解析兜底；且 GUI 子系统
		// （-H windowsgui）进程 spawn ping 等控制台程序时，Windows 会为其新建可见的
		// 黑色控制台窗口——启动时连接账户服务端/STUN/relay 等多个域名，每个都闪一个
		// 黑窗（用户实测「闪了很多黑窗」）。故 Windows 直接跳过，回落公共 DNS。
		return nil, fmt.Errorf("windows 跳过系统级解析兜底（ping）")
	}
	// ping -c1：走系统 libc/getaddrinfo 解析，与 ping 命令、conference(CGO 构建) 同源，
	// 在「Go 纯 Go resolver 被安全策略拦截、但 ping/getent 等系统工具能解析」的受限虚拟机上
	// 最可靠（受限机器上可先用 ping 验证目标域名能通）。getent 在该类精简系统常不可用
	// （exit status 2），故 ping 优先于 getent。
	pctx, pcancel := context.WithTimeout(ctx, 6*time.Second)
	defer pcancel()
	if ips, perr := pingResolve(pctx, host); perr == nil && len(ips) > 0 {
		if debug() {
			log.Printf("[netx] fallback ping %s -> %v", host, ips)
		}
		return ips, nil
	} else if debug() && perr != nil {
		log.Printf("[netx] ping resolve %s failed: %v", host, perr)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := getentHosts(ctx, host)
	if err != nil {
		return nil, err
	}
	if debug() {
		log.Printf("[netx] fallback getent ahosts %s -> %v", host, ips)
	}
	return ips, nil
}

// pingResolve 通过 `ping` 解析主机名，提取输出中 `PING host (x.x.x.x)` 行里的 IP。
// 解析走的是系统 libc/getaddrinfo（ping 命令本体），与 conference 工程在 CGO 构建下
// Go 自动使用的解析器完全相同；在受限虚拟机上，这是「绕过 Go 纯 Go resolver 被拦截」
// 最简单可靠的系统解析兜底。
func pingResolve(ctx context.Context, host string) ([]net.IP, error) {
	cmd := exec.CommandContext(ctx, "ping", pingArgs(host)...)
	hideConsole(cmd) // Windows：不弹控制台黑窗（防御性；当前 Windows 已整体跳过兜底）
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ping %s: %w", host, err)
	}
	// 解析输出里第一个可解析为 IP 的片段。跨平台格式不同：
	//   Linux/macOS:  PING relay.example.com (x.x.x.x) 56(84) bytes of data.
	//   Windows:      Pinging x.x.x.x with 32 bytes of data
	// 目标 IP 在两种输出里都最先出现，故取首个成功 ParseIP 的 token（先去括号/方括号）。
	for _, tok := range strings.Fields(string(out)) {
		if ip := net.ParseIP(strings.Trim(tok, "()[]")); ip != nil {
			return []net.IP{ip}, nil
		}
	}
	return nil, fmt.Errorf("ping %s 输出无 IP: %q", host, string(out))
}

// pingArgs 返回跨平台正确的 ping 参数。Linux/macOS 用 -c/-W（秒），Windows 用 -n/-w（毫秒）。
func pingArgs(host string) []string {
	if runtime.GOOS == "windows" {
		return []string{"-n", "1", "-w", "2000", host}
	}
	return []string{"-c", "1", "-W", "2", host}
}

// cachedSystemResolve 带短 TTL 缓存地调用 fallbackResolve（/etc/hosts + getent ahosts）。
// 受限 VM 上系统解析可用但 Go 自带 resolver 被拦，登录/SSH/relay 等会高频拨号，
// 每次都 fork getent 既慢又多余；缓存 5s 即可，且只在解析成功时写入。
func cachedSystemResolve(ctx context.Context, host string) ([]net.IP, error) {
	sysCacheMu.Lock()
	if e, ok := sysCache[host]; ok && time.Now().Before(e.exp) {
		ips := append([]net.IP(nil), e.ips...)
		sysCacheMu.Unlock()
		return ips, nil
	}
	sysCacheMu.Unlock()

	ips, err := fallbackResolve(ctx, host)
	if err == nil {
		sysCacheMu.Lock()
		sysCache[host] = sysCacheEntry{ips: ips, exp: time.Now().Add(sysCacheTTL)}
		sysCacheMu.Unlock()
	}
	return ips, err
}

// lookupHosts 从 /etc/hosts 查找主机名对应的 IP。
func lookupHosts(host string) []net.IP {
	data, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		ip := net.ParseIP(f[0])
		if ip == nil {
			continue
		}
		for _, h := range f[1:] {
			if strings.EqualFold(h, host) {
				out = append(out, ip)
				break
			}
		}
	}
	return out
}

// lookupOverride 返回静态主机覆盖表中 host 对应的 IP（若存在）。
// 覆盖表优先级高于 /etc/hosts 与所有动态解析，用于「DNS 被拦但网络可达」的受限虚拟机。
func lookupOverride(host string) []net.IP {
	host = strings.ToLower(strings.TrimSpace(host))
	overrideMu.Lock()
	ip, ok := hostOverrides[host]
	overrideMu.Unlock()
	if !ok {
		return nil
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		return []net.IP{parsed}
	}
	return nil
}

// AddHost 注册一个静态主机名→IP 覆盖项。host 不区分大小写；ip 必须是合法 IP。
// 该覆盖会在进程内所有按主机名拨号的路径（HTTP/SSH/SFTP/relay 等）中优先于 DNS 被使用。
func AddHost(host, ip string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	ip = strings.TrimSpace(ip)
	if host == "" {
		return fmt.Errorf("主机名不能为空")
	}
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("非法的 IP 地址: %q", ip)
	}
	overrideMu.Lock()
	hostOverrides[host] = ip
	overrideMu.Unlock()
	if debug() {
		log.Printf("[netx] host override 已注册 %s -> %s", host, ip)
	}
	return nil
}

// RemoveHost 删除指定主机的覆盖项（恢复走正常 DNS）。
func RemoveHost(host string) {
	host = strings.ToLower(strings.TrimSpace(host))
	overrideMu.Lock()
	delete(hostOverrides, host)
	overrideMu.Unlock()
}

// ClearHosts 清空全部静态覆盖项。重新按配置播种前调用，避免残留旧 IP。
func ClearHosts() {
	overrideMu.Lock()
	hostOverrides = map[string]string{}
	overrideMu.Unlock()
}

// getentHosts 执行 `getent ahosts <host>`（失败时回退 `getent hosts`，再失败回退 `nslookup`）。
// 某些精简系统不支持 ahosts 数据库（exit status 2），此时尝试 hosts；都不行则用 nslookup
// 兜底，最大化「系统 NSS/libc 能解析、但 Go 自带 resolver 被拦」场景下的成功率。
func getentHosts(ctx context.Context, host string) ([]net.IP, error) {
	db := "ahosts"
	cmd := exec.CommandContext(ctx, "getent", db, host)
	hideConsole(cmd)
	out, err := cmd.Output()
	if err == nil {
		if ips := parseGetent(out); len(ips) > 0 {
			return ips, nil
		}
		// 命令成功但无 IP（如 NXDOMAIN），继续回退到 hosts 库。
		err = fmt.Errorf("getent %s %s 无有效 IP", db, host)
	}
	// 任意失败都回退到 getent hosts：包括 ahosts 不被支持（退出码 2），
	// 也包括被安全策略 SIGKILL（退出码 137 等非 2 值）——后者在国产 OS 虚拟机上常见，
	// 若只识别退出码 2 会直接跳到同样被拦截的 nslookup，导致永远解析失败。
	if debug() {
		log.Printf("[netx] getent %s failed (%v), fallback to getent hosts", db, err)
	}
	db = "hosts"
	cmd = exec.CommandContext(ctx, "getent", db, host)
	hideConsole(cmd)
	out, err = cmd.Output()
	if err == nil {
		if ips := parseGetent(out); len(ips) > 0 {
			return ips, nil
		}
		err = fmt.Errorf("getent %s %s 无有效 IP", db, host)
	}
	// getent 不可用（ahosts/hosts 都不支持或空）：回退 nslookup。
	if debug() {
		log.Printf("[netx] getent %s failed (%v), fallback to nslookup", db, err)
	}
	return nslookupHosts(ctx, host)
}

// parseGetent 解析 `getent` 输出，提取去重后的 IP 列表。
func parseGetent(out []byte) []net.IP {
	var ips []net.IP
	seen := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		ip := net.ParseIP(f[0])
		if ip == nil {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ips = append(ips, ip)
	}
	return ips
}

// nslookupHosts 用 `nslookup <host>` 解析，作为 getent 不可用时的兜底。
// 只取「Name:」行之后出现的 Address，避免把 DNS 服务器自身的地址当成答案。
func nslookupHosts(ctx context.Context, host string) ([]net.IP, error) {
	cmd := exec.CommandContext(ctx, "nslookup", host)
	hideConsole(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("nslookup %s: %w", host, err)
	}
	var ips []net.IP
	seen := make(map[string]struct{})
	afterName := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "name:") {
			afterName = true
			continue
		}
		if !strings.HasPrefix(strings.ToLower(line), "address:") {
			continue
		}
		if !afterName {
			continue // 跳过 Server 自身的 Address 行
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		ip := net.ParseIP(f[1])
		if ip == nil {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("nslookup %s 无有效 IP", host)
	}
	return ips, nil
}

// localDNSResolve 直接 TCP 查询 /etc/resolv.conf 里的第一个 IPv4 nameserver。
//
// 与 safeResolver 不同：这里明确指定 nameserver 地址，绕开 Go resolver 内部可能仍走
// UDP 或仍选 IPv6 nameserver 的路径；在「Go 自带 resolver 被安全策略拦截」的 VM 上，
// 自己持有一个独立的 TCP DNS 连接往往反而能通（因为连接目标就是系统配置的 IPv4 DNS）。
func localDNSResolve(ctx context.Context, host string) ([]net.IP, error) {
	ns := v4NameserverAddr()
	if ns == "" {
		return nil, fmt.Errorf("/etc/resolv.conf 无 IPv4 nameserver，无法本地 TCP DNS")
	}
	if debug() {
		log.Printf("[netx] local TCP DNS query %s via %s", host, ns)
	}

	// 独立超时：某些 VM 的本地 NAT DNS 代理（如 10.0.2.3）只答 UDP、不答 TCP，
	// 连上后查询会永远无响应；用 ctx 超时强制在 5s 内返回，避免整体卡死。
	qctx, cancel := context.WithTimeout(ctx, dnsConnectTimeout)
	defer cancel()

	r := &net.Resolver{
		PreferGo: true,
		Dial: func(dctx context.Context, _network, _addr string) (net.Conn, error) {
			// 强制 TCP 直连系统配置的 IPv4 nameserver。
			d := &net.Dialer{Timeout: dnsConnectTimeout}
			return d.DialContext(dctx, "tcp", ns)
		},
	}

	var errs []error
	// A 记录优先
	if ips, err := r.LookupIP(qctx, "ip4", host); err == nil && len(ips) > 0 {
		if debug() {
			log.Printf("[netx] local TCP DNS %s resolved %s -> %v", ns, host, ips)
		}
		return ips, nil
	} else if err != nil {
		errs = append(errs, fmt.Errorf("local A %s via %s: %w", host, ns, err))
	}
	// AAAA 兜底
	if ips, err := r.LookupIP(qctx, "ip6", host); err == nil && len(ips) > 0 {
		if debug() {
			log.Printf("[netx] local TCP DNS %s resolved AAAA %s -> %v", ns, host, ips)
		}
		return ips, nil
	} else if err != nil {
		errs = append(errs, fmt.Errorf("local AAAA %s via %s: %w", host, ns, err))
	}
	return nil, errors.Join(errs...)
}

// publicDNSResolvers 是最后兜底用的公共 DNS（均支持 TCP 53）。
// 用于「本地 resolver 与 getent 都失败、但服务器域名本身是公网可解析」的受限网络
//（常见虚拟机本地 DNS 被安全策略拦截、但公网 DNS 直连可达）。
var publicDNSResolvers = []string{
	"223.5.5.5:53",    // 阿里 AliDNS
	"119.29.29.29:53", // 腾讯 DNSPod
	"8.8.8.8:53",      // Google（兜底）
}

// publicDNSResolve 通过公共 DNS（TCP 53 直连）解析主机，作为 getent 失败后的最后兜底。
// 每个公共 DNS 仅尝试一次、短超时，避免把 caller 的整体超时吃光；全部失败才返回聚合错误。
func publicDNSResolve(ctx context.Context, host string) ([]net.IP, error) {
	var errs []error
	for _, server := range publicDNSResolvers {
		// 每路独立超时，避免某公共 DNS 连上但不响应时把整体拖死。
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := func() ([]net.IP, error) {
			r := &net.Resolver{
				PreferGo: true,
				Dial: func(dctx context.Context, _network, _addr string) (net.Conn, error) {
					// 强制 TCP 直连公共 DNS，绕过被拦截的本地 resolver。
					d := &net.Dialer{Timeout: 5 * time.Second}
					return d.DialContext(dctx, "tcp", server)
				},
			}
			return r.LookupIP(qctx, "ip", host)
		}()
		cancel()
		if err == nil && len(ips) > 0 {
			if debug() {
				log.Printf("[netx] public DNS %s resolved %s -> %v", server, host, ips)
			}
			return ips, nil
		}
		errs = append(errs, fmt.Errorf("public DNS %s: %w", server, err))
	}
	return nil, errors.Join(errs...)
}

// dialOne 尝试用指定协议族连接一个已解析出的地址，并把错误追加到 errs。
func dialOne(ctx context.Context, network, host, port string, ip net.IP, errs *[]error) (net.Conn, bool) {
	addr := net.JoinHostPort(ip.String(), port)
	if debug() {
		log.Printf("[netx] dial %s %s", network, addr)
	}
	conn, err := (&net.Dialer{Resolver: safeResolver(), Timeout: resolverDialTimeout}).
		DialContext(ctx, network, addr)
	if err == nil {
		if debug() {
			log.Printf("[netx] dial %s %s OK", network, addr)
		}
		return conn, true
	}
	*errs = append(*errs, fmt.Errorf("%s %s: %w", network, addr, err))
	return nil, false
}

// DialContextPreferIPv4 优先把目标域名解析成 IPv4 地址再建立 TCP 连接。
//
// 用于 http.Transport.DialContext，避免在「IPv6 DNS 报文被拦截」的系统上
// HTTP 请求第一步解析域名就失败；同时即便 DNS 返回了 AAAA，也优先尝试 IPv4
// 连接（IPv6 链路被拦截时直接走 IPv4）。如果目标只有 IPv6（无 A 记录），则回退到 IPv6。
//
// 本函数会把每一步解析/拨号错误收集起来，最终一次性返回，便于诊断国产 OS 上
// "无法解析...可达地址" 的真实根因。
// dialIPs 按指定协议族（tcp4/tcp6）依次拨号，命中即返回。
func dialIPs(ctx context.Context, network, host, port string, ips []net.IP, errs *[]error) (net.Conn, bool) {
	for _, ip := range ips {
		if network == "tcp4" && ip.To4() == nil {
			continue
		}
		if network == "tcp6" && ip.To4() != nil {
			continue
		}
		if conn, ok := dialOne(ctx, network, host, port, ip, errs); ok {
			return conn, true
		}
	}
	return nil, false
}

// DialContextPreferIPv4 优先把目标域名解析成 IPv4 地址再建立 TCP 连接。
//
// 用于 http.Transport.DialContext，避免在「IPv6 DNS 报文被拦截」的系统上
// HTTP 请求第一步解析域名就失败；同时即便 DNS 返回了 AAAA，也优先尝试 IPv4
// 连接（IPv6 链路被拦截时直接走 IPv4）。如果目标只有 IPv6（无 A 记录），则回退到 IPv6。
//
// 本函数把「解析」与「拨号」解耦：先按来源优先级解析（系统 > 公共 DNS > Go resolver
// > 本地 IPv4 nameserver TCP DNS），拿到一组 IP 后优先 IPv4 拨号；若当前来源全部
// IP 都拨不通，再回落到下一来源，最大化受限网络下的连通率。每路来源独立限时
// sourceTimeout，避免单路卡死拖垮整体。每一步错误都会收集透传，便于诊断。
func DialContextPreferIPv4(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	// 地址已经是 IP：直接按 IPv4/IPv6 拨（无需解析）
	if ip := net.ParseIP(host); ip != nil {
		dialer := &net.Dialer{Resolver: safeResolver(), Timeout: resolverDialTimeout}
		if ip.To4() != nil {
			return dialer.DialContext(ctx, "tcp4", addr)
		}
		return dialer.DialContext(ctx, "tcp6", addr)
	}

	// 来源解析顺序（按平台区分）：
	//   Linux（国产 OS）：系统解析（/etc/hosts + getent/nslookup，走 libc/NSS，与 ping
	//     同源，受限 VM 上最快最可靠）→ 公共 DNS（TCP 53 直连）→ Go resolver（IPv6→IPv4
	//     改写）→ 本地 IPv4 nameserver TCP DNS。公共 DNS 放 Go resolver 之前，是因为国产
	//     OS 上 Go resolver 的 UDP DNS 常被安全策略直接拦死（EPERM 快速失败），公共 DNS
	//     反而是「真实可用」的兜底。
	//   Windows：Go resolver → 公共 DNS。Windows 没有 resolv.conf/IPv6 nameserver 问题，
	//     Go resolver（走系统配置的 DNS）稳定可用；而不少网络环境对「TCP 53 承载的 DNS
	//     查询」只放行建连、不给应答（运营商/防火墙干扰），公共 DNS 每路都要吃满超时
	//     （实测本机 3 路 public DNS 全部 i/o timeout，烧光 6s 预算），放在前面会让
	//     每次拨号都白等好几秒——信令检测（5s 预算）必然超时，表现为「信令未连接/
	//     本地总连不通」。故 Windows 把好用的 Go resolver 提到最前，公共 DNS 只作兜底。
	// 任一来源成功解析出 IP 后，先 IPv4 再 IPv6 拨号；全部拨不通才换下一来源。
	goResolver := func(c context.Context, h string) ([]net.IP, error) {
		return safeResolver().LookupIP(c, "ip", h)
	}
	sources := []func(context.Context, string) ([]net.IP, error){
		cachedSystemResolve,
	}
	if runtime.GOOS == "windows" {
		sources = append(sources, goResolver, publicDNSResolve, localDNSResolve)
	} else {
		sources = append(sources, publicDNSResolve, goResolver, localDNSResolve)
	}

	// 先查解析结果缓存（跨来源）：命中且能拨通就直接返回，不再重付慢来源的超时代价。
	var errs []error
	if ips, ok := cachedResolvedLookup(host); ok {
		if conn, hit := dialIPs(ctx, "tcp4", host, port, ips, &errs); hit {
			return conn, nil
		}
		if conn, hit := dialIPs(ctx, "tcp6", host, port, ips, &errs); hit {
			return conn, nil
		}
		// 缓存的 IP 拨不通（服务端换 IP 等）：失效后继续走完整解析链。
		invalidateResolved(host)
		if debug() {
			log.Printf("[netx] cached IPs stale for %s, re-resolve", host)
		}
	}

	for _, src := range sources {
		// 每路来源独立超时，防止某一来源（尤其本地 nameserver TCP）卡死拖垮整体。
		sctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		ips, serr := src(sctx, host)
		cancel()
		if serr != nil || len(ips) == 0 {
			if serr != nil {
				errs = append(errs, serr)
			}
			if debug() {
				log.Printf("[netx] source failed for %s: %v", host, serr)
			}
			continue
		}
		// 解析成功：写入跨来源缓存（下次拨号免解析，直接拨号验证）。
		storeResolved(host, ips)
		// 拨号用原始 ctx（尊重整体 HTTP 超时），不被单路解析超时截断。
		if conn, ok := dialIPs(ctx, "tcp4", host, port, ips, &errs); ok {
			return conn, nil
		}
		if conn, ok := dialIPs(ctx, "tcp6", host, port, ips, &errs); ok {
			return conn, nil
		}
		// 本来源所有 IP 都拨不通，回落下一来源。
		if debug() {
			log.Printf("[netx] all IPs from source failed for %s, try next", host)
		}
	}

	if len(errs) == 0 {
		return nil, fmt.Errorf("无法解析 %s 的可达地址", host)
	}
	return nil, fmt.Errorf("无法解析 %s 的可达地址: %v", host, errors.Join(errs...))
}

// NewClient 返回一个适合「国产 OS / IPv6 DNS 受限环境」的 http.Client。
//
// 它在 http.DefaultTransport 基础上只覆盖 DialContext（IPv4 优先 + 安全解析器），
// 保留 HTTP/2、代理（ProxyFromEnvironment，由传输层在 DialContext 之上做 CONNECT）等默认行为。
// 为应对受限虚拟机/慢网络，TLS 握手超时放宽到 30s（默认 10s 在该类网络上经常不够）。
func NewClient(timeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// DialContext 优先走 IPv4；若目标实际是代理地址（传输层已决定走代理），
	// 这里解析出的也是代理主机，照常连接，之后由传输层完成 CONNECT 隧道。
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return DialContextPreferIPv4(ctx, network, addr)
	}
	// 受限网络（尤其是虚拟机 NAT、跨境/高延迟链路）上 TLS 握手经常超过默认 10s。
	if t.TLSHandshakeTimeout < 30*time.Second {
		t.TLSHandshakeTimeout = 30 * time.Second
	}
	if debug() {
		log.Printf("[netx] NewClient timeout=%v TLSHandshakeTimeout=%v", timeout, t.TLSHandshakeTimeout)
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: t,
	}
}
