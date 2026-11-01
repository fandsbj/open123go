// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package p2p

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// memEnd 一对互相连通的候选地址交换端（内存实现，模拟信令 hbbs）。
type memEnd struct {
	send chan []net.UDPAddr
	recv chan []net.UDPAddr
}

func newMemPair() (*memEnd, *memEnd) {
	c1 := make(chan []net.UDPAddr, 1)
	c2 := make(chan []net.UDPAddr, 1)
	return &memEnd{send: c1, recv: c2}, &memEnd{send: c2, recv: c1}
}

func (e *memEnd) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	select {
	case e.send <- mine:
	case <-time.After(3 * time.Second):
		return nil, false, errors.New("对端未参与交换")
	}
	select {
	case p := <-e.recv:
		return p, true, nil
	case <-time.After(3 * time.Second):
		return nil, false, errors.New("对端未参与交换")
	}
}

// failExchange 恒失败（模拟服务端未部署候选交换）。
type failExchange struct{}

func (failExchange) Publish([]net.UDPAddr) ([]net.UDPAddr, bool, error) {
	return nil, false, errors.New("信令不支持候选交换")
}

// TestHoleLoopback 同一主机上两端打洞：验证"双向探通"这条主路径真能建起来。
//
// 真实公网穿透（对称 NAT）在沙箱里测不了，但本地回环能覆盖住最关键的几件事：
// KCP conv 派生一致、探通包能双向到达、ARQ 会话能承载一次完整的收发。
func TestHoleLoopback(t *testing.T) {
	a, b := newMemPair()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		c   *Conn
		err error
	}
	ra := make(chan res, 1)
	rb := make(chan res, 1)
	logf := func(tag string) func(string) {
		return func(s string) { t.Logf("[%s] %s", tag, s) }
	}
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Exchange: a, Timeout: 6 * time.Second, Logger: logf("A")})
		ra <- res{c, err}
	}()
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Exchange: b, Timeout: 6 * time.Second, Logger: logf("B")})
		rb <- res{c, err}
	}()

	ra_ := <-ra
	rb_ := <-rb
	if ra_.err != nil || rb_.err != nil {
		t.Fatalf("本地打洞应成功，实际 A=%v B=%v", ra_.err, rb_.err)
	}
	defer func() { _ = ra_.c.Close(); _ = rb_.c.Close() }()

	// 打通之后必须真的能双向传数据——只握手成功但传不动，是最危险的假成功。
	if _, err := ra_.c.Write([]byte("ping-from-a")); err != nil {
		t.Fatalf("P2P 写入失败: %v", err)
	}
	buf := make([]byte, 64)
	_ = rb_.c.SetReadDeadline(time.Now().Add(4 * time.Second))
	n, err := rb_.c.Read(buf)
	if err != nil {
		t.Fatalf("P2P 读取失败: %v", err)
	}
	if string(buf[:n]) != "ping-from-a" {
		t.Fatalf("P2P 数据不一致: %q", string(buf[:n]))
	}
	if ra_.c.Peer() == "" {
		t.Fatal("Peer 应返回对端地址")
	}
}

// TestHoleNoCandidate 对端未参与时必须在预算内失败（而不是永久挂住）。
func TestHoleNoCandidate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := Hole(ctx, Options{Token: "x", Exchange: failExchange{}, Timeout: 2 * time.Second}); err == nil {
		t.Fatal("候选交换失败时应返回错误")
	}
	if d := time.Since(start); d > 3500*time.Millisecond {
		t.Fatalf("失败应快速返回，实际耗时 %v", d)
	}
}

// recordExchange 记录本端发布的候选，并返回一组不可达的对端候选（触发打洞超时），
// 用于在不依赖真实连通的前提下，验证套接字确实按 Options.Port 绑定到固定端口。
type recordExchange struct {
	mu        sync.Mutex
	captured  []net.UDPAddr
	onPublish func([]net.UDPAddr)
	ret       []net.UDPAddr
}

func (e *recordExchange) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	e.mu.Lock()
	e.captured = append([]net.UDPAddr(nil), mine...)
	e.mu.Unlock()
	if e.onPublish != nil {
		e.onPublish(mine)
	}
	if e.ret != nil {
		return e.ret, true, nil
	}
	return nil, false, nil
}

// TestHoleBindsFixedPort 固定端口回归：指定 Options.Port 后，本地套接字必须绑到该端口，
// 且发布出去的所有候选地址都带这个端口——这样受助机才能建一条"按端口"的持久防火墙
// 入站规则，根治 Windows Defender 按"未知入站 UDP 端口"拦截导致的同网段直连时通时不通。
func TestHoleBindsFixedPort(t *testing.T) {
	const fixed = 39555
	ex := &recordExchange{ret: []net.UDPAddr{{IP: net.ParseIP("203.0.113.5"), Port: 9}}} // TEST-NET，不可达
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	// 对端不可达必然失败，但我们只关心"绑定端口是否被采用"，错误可忽略。
	_, _ = Hole(ctx, Options{Token: "RD-TEST", Port: fixed, Exchange: ex, Timeout: 2300 * time.Millisecond})

	ex.mu.Lock()
	got := ex.captured
	ex.mu.Unlock()
	if len(got) == 0 {
		t.Fatal("应已发布候选地址（固定端口绑定应成功）")
	}
	for _, a := range got {
		if a.Port != fixed {
			t.Fatalf("发布候选端口应为固定端口 %d，实际 %d（%s）", fixed, a.Port, a.String())
		}
	}
}

// compatExchange 模拟旧版 hbbs：Addr 只认单个 "ip:port"，多候选串直接 400。
type compatExchange struct{ inner *memEnd }

func (e *compatExchange) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	if len(mine) > 1 {
		return nil, false, errors.New("hbbs 返回 400")
	}
	return e.inner.Publish(mine)
}

// TestHoleFallbackToSingleCandidateOnOldServer 旧版服务端（只认单地址）兼容回归：
// 多候选被 400 拒绝后必须退回单候选重试，打洞仍然成功——而不是整个失败回落中继。
// 线上实测复现：新版客户端发分号分隔多候选，旧 hbbs 当单地址解析直接 400。
func TestHoleFallbackToSingleCandidateOnOldServer(t *testing.T) {
	a, b := newMemPair()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		c   *Conn
		err error
	}
	ra := make(chan res, 1)
	rb := make(chan res, 1)
	logf := func(tag string) func(string) {
		return func(s string) { t.Logf("[%s] %s", tag, s) }
	}
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Exchange: &compatExchange{a}, Timeout: 6 * time.Second, Logger: logf("A")})
		ra <- res{c, err}
	}()
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Exchange: &compatExchange{b}, Timeout: 6 * time.Second, Logger: logf("B")})
		rb <- res{c, err}
	}()

	ra_ := <-ra
	rb_ := <-rb
	if ra_.err != nil || rb_.err != nil {
		t.Fatalf("400 后退回单候选应打洞成功，实际 A=%v B=%v", ra_.err, rb_.err)
	}
	defer func() { _ = ra_.c.Close(); _ = rb_.c.Close() }()

	if _, err := ra_.c.Write([]byte("ping-from-a")); err != nil {
		t.Fatalf("P2P 写入失败: %v", err)
	}
	buf := make([]byte, 64)
	_ = rb_.c.SetReadDeadline(time.Now().Add(4 * time.Second))
	n, err := rb_.c.Read(buf)
	if err != nil {
		t.Fatalf("P2P 读取失败: %v", err)
	}
	if string(buf[:n]) != "ping-from-a" {
		t.Fatalf("P2P 数据不一致: %q", string(buf[:n]))
	}
}

// TestConvStable 同一 token 派生同一个 conv，不同 token 不同（两端配对的前提）。
func TestConvStable(t *testing.T) {
	if convFor("RD-A") != convFor("RD-A") {
		t.Fatal("同一 token 必须派生同一 conv")
	}
	if convFor("RD-A") == convFor("RD-B") {
		t.Fatal("不同 token 应派生不同 conv")
	}
}

// TestConnImplementsNetConn 编译期确认 *Conn 满足 net.Conn（可直接当链路用）。
var _ net.Conn = (*Conn)(nil)

// TestIsReflexiveLike 私有地址不应被当作公网可直连地址。
func TestIsReflexiveLike(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done() }()
	wg.Wait()
	if IsReflexiveLike(net.UDPAddr{IP: net.ParseIP("192.168.1.5"), Port: 5000}) {
		t.Fatal("私有地址不应判为可直连")
	}
	if !IsReflexiveLike(net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 5000}) {
		t.Fatal("公网地址应判为可直连")
	}
}

// TestSortAddrsScoped 同子网候选必须排到最前：这是修复"NAT 模式虚拟机 P2P 通了
// 几十秒又断、反复重连打不通"的关键——受助机与操作员往往就在宿主虚拟网卡的同一
// 网段（如 192.168.75.140 ↔ 192.168.75.1），直连不经 NAT，源地址恒定，链路稳定。
// plain 排序只按字符串比大小，会把经 NAT 转发的 192.168.1.7 排在 192.168.75.1 前面，
// 于是打洞收敛到 NAT 路径，conntrack 超时后源翻转变死链。
func TestSortAddrsScoped(t *testing.T) {
	// 本地接口子网：192.168.75.0/24（VMnet8）与 10.0.0.0/8。
	_, net1, _ := net.ParseCIDR("192.168.75.0/24")
	_, net2, _ := net.ParseCIDR("10.0.0.0/8")
	local := []*net.IPNet{net1, net2}

	peers := []net.UDPAddr{
		{IP: net.ParseIP("120.244.223.69"), Port: 7000}, // 公网反射
		{IP: net.ParseIP("192.168.1.7"), Port: 7000},    // 私网、不同子网（经 NAT）
		{IP: net.ParseIP("10.0.0.9"), Port: 7000},       // 私网、同 10/8 子网
		{IP: net.ParseIP("192.168.75.1"), Port: 7000},   // 私网、同 192.168.75/24 子网
	}
	got := sortAddrsScoped(peers, local)
	want := []net.UDPAddr{
		{IP: net.ParseIP("10.0.0.9"), Port: 7000},       // 同子网（10/8）
		{IP: net.ParseIP("192.168.75.1"), Port: 7000},   // 同子网（192.168.75/24）
		{IP: net.ParseIP("192.168.1.7"), Port: 7000},    // 私网、不同子网（经 NAT）
		{IP: net.ParseIP("120.244.223.69"), Port: 7000}, // 公网反射
	}
	if len(got) != len(want) {
		t.Fatalf("长度不符：got %d want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].String() != want[i].String() {
			t.Fatalf("第 %d 位期望 %s 实得 %s（同子网未优先）", i, want[i].String(), got[i].String())
		}
	}
	// 同子网的两个候选必须都排在非同子网之前。
	if !sameSubnet(got[0].IP, local) || !sameSubnet(got[1].IP, local) {
		t.Fatal("前两位必须都是同子网候选")
	}
}

// TestTrimScheme 用户按常见写法填 "stun:host:port" 时要能剥掉 scheme。
// 否则 net.Dial 会把它整个当主机名，DNS 直接失败且报错信息很难懂。
func TestTrimScheme(t *testing.T) {
	cases := map[string]string{
		"stun:stun.l.google.com:19302": "stun.l.google.com:19302",
		"stuns:stun.example.com:5349":  "stun.example.com:5349",
		"stun.chat.bilibili.com:3478":  "stun.chat.bilibili.com:3478",
		"192.168.1.1:3478":             "192.168.1.1:3478",
		"stun:":                        "stun:",
	}
	for in, want := range cases {
		if got := TrimScheme(in); got != want {
			t.Fatalf("TrimScheme(%q)=%q 期望 %q", in, got, want)
		}
	}
}

// publicOnlyPeersExchange 在收到对端候选时只保留公网反射候选，剥掉私有/回环地址。
// 用于模拟"对端没有可用的局域网地址"这一极端场景，验证同一 NAT 下"无私有候选
// 可直连"时的回落中继保底路径。
type publicOnlyPeersExchange struct{ inner *memEnd }

func (e *publicOnlyPeersExchange) Publish(mine []net.UDPAddr) ([]net.UDPAddr, bool, error) {
	peers, ok, err := e.inner.Publish(mine)
	if err != nil || !ok {
		return peers, ok, err
	}
	var pub []net.UDPAddr
	for _, p := range peers {
		if p.IP != nil && !p.IP.IsPrivate() && !p.IP.IsLoopback() {
			pub = append(pub, p)
		}
	}
	return pub, ok, nil
}

// TestHoleSameNATPrefersLAN 核心回归：同一 NAT（共享公网出口 IP）时，Hole 必须
// 优先尝试私有/局域网地址直连，**而不是**立即回落中继。这正是"受助机是宿主机的 NAT
// 虚拟机、操作员即宿主机本身"拓扑的最优路径——两端在同网段，私有地址可直接直连。
//
// 沙箱里两个 Hole 跑在同一主机、共享同一组本地私网接口，私有地址天然可达，故本测试
// 断言两端都能拿到 P2P 直连（*Conn），且绝不返回 ErrSameNAT。
//
// 通过临时覆盖 stunGetMapped 注入确定性的反射公网地址，避免依赖外部 STUN 服务器。
func TestHoleSameNATPrefersLAN(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过需要内存信令交换的集成测试")
	}
	orig := stunGetMapped
	defer func() { stunGetMapped = orig }()
	stunGetMapped = func(server string, timeout time.Duration) (net.UDPAddr, error) {
		// 模拟两端经 STUN 反射出同一个公网 IP（同一 NAT 出口）。
		return net.UDPAddr{IP: net.ParseIP("120.244.223.69"), Port: 7000}, nil
	}

	a, b := newMemPair()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		c   *Conn
		err error
	}
	ra := make(chan res, 1)
	rb := make(chan res, 1)
	logf := func(tag string) func(string) {
		return func(s string) { t.Logf("[%s] %s", tag, s) }
	}
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Stun: []string{"stun.test.invalid:3478"}, Exchange: a, Timeout: 6 * time.Second, Logger: logf("A")})
		ra <- res{c, err}
	}()
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Stun: []string{"stun.test.invalid:3478"}, Exchange: b, Timeout: 6 * time.Second, Logger: logf("B")})
		rb <- res{c, err}
	}()

	ra_ := <-ra
	rb_ := <-rb
	if ra_.err != nil || rb_.err != nil {
		t.Fatalf("同一 NAT 应优先走局域网直连而非回落中继，实际 A=%v B=%v", ra_.err, rb_.err)
	}
	if errors.Is(ra_.err, ErrSameNAT) || errors.Is(rb_.err, ErrSameNAT) {
		t.Fatal("同一 NAT 且有可达私有地址时不应返回 ErrSameNAT")
	}
	defer func() { _ = ra_.c.Close(); _ = rb_.c.Close() }()

	// 直连必须能双向传数据。
	if _, err := ra_.c.Write([]byte("ping-from-a")); err != nil {
		t.Fatalf("P2P 写入失败: %v", err)
	}
	buf := make([]byte, 64)
	_ = rb_.c.SetReadDeadline(time.Now().Add(4 * time.Second))
	n, err := rb_.c.Read(buf)
	if err != nil {
		t.Fatalf("P2P 读取失败: %v", err)
	}
	if string(buf[:n]) != "ping-from-a" {
		t.Fatalf("P2P 数据不一致: %q", string(buf[:n]))
	}
}

// TestHoleSameNATNoPrivateFallsBackToRelay 回归：同一 NAT（共享公网出口 IP）但
// 两端都没有可用的私有/局域网地址（对端只暴露公网反射候选）时，Hole 必须**先按
// 预算尝试打洞、全败后才**回落中继、返回 ErrSameNAT。
//
// 行为变更（2026-10-06，产品规则）：旧版"同 NAT 无同子网私有候选立即回落"会让
// 同 NAT 跨网段拓扑永远走中继；新规则要求先打洞不通再兜底，因此这里不再快速返回，
// 而是把打洞预算耗完后干净回落（并在返回错误中保留 ErrSameNAT 供会话层钉死中继）。
//
// 通过 publicOnlyPeersExchange 剥掉对端私有候选 + 覆盖 stunGetMapped 注入确定性
// 反射公网地址来构造该场景。
func TestHoleSameNATNoPrivateFallsBackToRelay(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过需要内存信令交换的集成测试")
	}
	orig := stunGetMapped
	defer func() { stunGetMapped = orig }()
	stunGetMapped = func(server string, timeout time.Duration) (net.UDPAddr, error) {
		return net.UDPAddr{IP: net.ParseIP("120.244.223.69"), Port: 7000}, nil
	}

	a, b := newMemPair()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type res struct {
		c   *Conn
		err error
	}
	ra := make(chan res, 1)
	rb := make(chan res, 1)
	logf := func(tag string) func(string) {
		return func(s string) { t.Logf("[%s] %s", tag, s) }
	}
	start := time.Now()
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Stun: []string{"stun.test.invalid:3478"}, Exchange: &publicOnlyPeersExchange{a}, Timeout: 10 * time.Second, Logger: logf("A")})
		ra <- res{c, err}
	}()
	go func() {
		c, err := Hole(ctx, Options{Token: "RD-TEST", Stun: []string{"stun.test.invalid:3478"}, Exchange: &publicOnlyPeersExchange{b}, Timeout: 10 * time.Second, Logger: logf("B")})
		rb <- res{c, err}
	}()

	ra_ := <-ra
	rb_ := <-rb
	elapsed := time.Since(start)

	if ra_.err == nil || rb_.err == nil {
		t.Fatalf("同一 NAT 且无私有候选、打洞失败后应回落中继，实际 A=%v B=%v", ra_.err, rb_.err)
	}
	if !errors.Is(ra_.err, ErrSameNAT) {
		t.Fatalf("A 应返回 ErrSameNAT，实际: %v", ra_.err)
	}
	if !errors.Is(rb_.err, ErrSameNAT) {
		t.Fatalf("B 应返回 ErrSameNAT，实际: %v", rb_.err)
	}
	// 先按预算尝试、全败后回落：总耗时应接近打洞预算（10s）而不是远超它挂死。
	if elapsed > 12*time.Second {
		t.Fatalf("打洞失败后应在预算内回落，实际耗时 %v", elapsed)
	}
}

// TestIsPublicIP 同一 NAT 检测依赖的公网判定：私网/回环/链路本地必须判为非公网，
// 否则会把"同内网"误判成"同公网 NAT"而误回落。
func TestIsPublicIP(t *testing.T) {
	notPublic := []string{
		"127.0.0.1", "10.0.0.1", "192.168.1.1", "172.16.5.5",
		"169.254.1.1", "0.0.0.0",
	}
	for _, s := range notPublic {
		if isPublicIP(net.ParseIP(s)) {
			t.Fatalf("%s 不应判为公网", s)
		}
	}
	if !isPublicIP(net.ParseIP("120.244.223.69")) {
		t.Fatal("公网地址 120.244.223.69 应判为公网")
	}
	if !isPublicIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("公网地址 8.8.8.8 应判为公网")
	}
}

// TestPeerHasIP 同一 NAT 检测：对端候选含与本端相同公网 IP 时须命中。
func TestPeerHasIP(t *testing.T) {
	peers := []net.UDPAddr{
		{IP: net.ParseIP("120.244.223.69"), Port: 7000},
		{IP: net.ParseIP("192.168.1.7"), Port: 7000},
	}
	if !peerHasIP(peers, net.ParseIP("120.244.223.69")) {
		t.Fatal("应命中相同公网 IP")
	}
	if peerHasIP(peers, net.ParseIP("8.8.8.8")) {
		t.Fatal("不应命中不存在的 IP")
	}
	if peerHasIP(nil, net.ParseIP("120.244.223.69")) {
		t.Fatal("空候选不应命中")
	}
}

// TestDefaultStunNonEmpty 内置 STUN 列表不能为空。
//
// 这条看似 trivial，但它守的是"自动选路"的底线：列表一空，没配 stun 的用户
// 就永远只能走中继，而 UI 上显示的却是"P2P 已开启、正在打洞"——假承诺。
// 同时这里只校验格式（host:port 且无 scheme），不联网，避免测试受网络影响。
func TestDefaultStunNonEmpty(t *testing.T) {
	if len(DefaultStun) == 0 {
		t.Fatal("内置 STUN 列表不能为空")
	}
	for _, s := range DefaultStun {
		if s != TrimScheme(s) {
			t.Fatalf("内置 STUN 不应带 scheme 前缀: %q", s)
		}
		if h, p, err := net.SplitHostPort(s); err != nil || h == "" || p == "" {
			t.Fatalf("内置 STUN 格式应为 host:port: %q", s)
		}
	}
}
