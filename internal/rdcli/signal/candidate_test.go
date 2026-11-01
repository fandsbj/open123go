// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"context"
	"net"
	"testing"
	"time"
)

// mustUDP 把 "ip:port" 解析成 UDPAddr；测试里地址都是合法的，失败即 fatal。
func mustUDP(t *testing.T, s string) net.UDPAddr {
	t.Helper()
	ua, err := net.ResolveUDPAddr("udp", s)
	if err != nil {
		t.Fatalf("解析候选地址失败 %q: %v", s, err)
	}
	return *ua
}

// TestCandidateHubMultiExchange 核心回归：信令侧的候选交换必须**完整保存并交换**
// 两端的多候选列表（反射公网地址 + 多个本地接口地址），而不是只取第一个。
//
// 这是"打洞多候选交换"（#56）在信令层的兜底测试——dial.go 的 Hole 会一次性发布
// 本机所有接口地址，若 hub 只存了首地址，NAT 模式虚拟机与宿主虚拟网卡那种
// "非默认路由网卡"的直连路径就永远拿不到，打洞必败。
//
// 用进程内 hub 直接测，避免 WaitPeerTimeout(60s) 把测试拖长。
func TestCandidateHubMultiExchange(t *testing.T) {
	h := newCandidateHub()

	mineHost := []net.UDPAddr{
		mustUDP(t, "192.168.75.140:51000"), // 宿主虚拟网卡网段（受助机侧）
		mustUDP(t, "120.244.223.69:7000"),  // STUN 反射公网地址
	}
	mineViewer := []net.UDPAddr{
		mustUDP(t, "192.168.75.1:60000"), // 宿主虚拟网卡（操作员侧）
		mustUDP(t, "10.0.0.9:60001"),
	}

	type res struct {
		list []net.UDPAddr
		err  error
	}
	rh := make(chan res, 1)
	go func() {
		// 受助机先到，阻塞等操作员。
		list, err := h.exchange(context.Background(), "sess-1", mineHost)
		rh <- res{list, err}
	}()
	// 让受助机先登记，避免两端竞态导致各自独立配对（虽然 hub 按 token 配对仍能工作，
	// 这里明确"先到/后到"顺序，断言更稳）。
	time.Sleep(20 * time.Millisecond)
	rv := make(chan res, 1)
	go func() {
		list, err := h.exchange(context.Background(), "sess-1", mineViewer)
		rv <- res{list, err}
	}()

	hostRes := <-rh
	viewerRes := <-rv
	if hostRes.err != nil || viewerRes.err != nil {
		t.Fatalf("候选交换不应失败：host=%v viewer=%v", hostRes.err, viewerRes.err)
	}
	// 受助机应拿回操作员的两个候选，操作员应拿回受助机的两个候选——一个都不能少。
	if len(hostRes.list) != len(mineViewer) {
		t.Fatalf("受助机应拿回 %d 个对端候选，实际 %d: %v", len(mineViewer), len(hostRes.list), hostRes.list)
	}
	if len(viewerRes.list) != len(mineHost) {
		t.Fatalf("操作员应拿回 %d 个对端候选，实际 %d: %v", len(mineHost), len(viewerRes.list), viewerRes.list)
	}
	// 内容也要对齐（顺序不必一致，hub 未排序）。
	wantHost := map[string]bool{}
	for _, a := range mineViewer {
		wantHost[a.String()] = true
	}
	for _, a := range hostRes.list {
		if !wantHost[a.String()] {
			t.Fatalf("受助机拿到了非对端候选 %s", a.String())
		}
	}
}

// TestCandidateHTTPEndToEndMulti 经真实 HTTP 端点 /api/candidate 验证多候选交换：
// 分号分隔的候选串在序列化 → hub 存储 → 反序列化后完整还原，两端都拿到对端全部候选。
//
// 这条测的是 wire 层：dial.go 发 `strings.Join(addrs,";")`，服务端 handler 拆 `;`
// 再 hub.exchange，响应再 `;`。任一处若只取首个，这里就会断言失败。
func TestCandidateHTTPEndToEndMulti(t *testing.T) {
	base := newTestService(t, "")
	a := newProbeClient(base, "")
	b := newProbeClient(base, "")

	mineA := []string{"192.168.1.10:5000", "10.0.0.5:5000", "120.244.223.69:7000"}
	mineB := []string{"192.168.1.20:6000", "120.244.223.70:8000"}

	type res struct {
		list []net.UDPAddr
		err  error
	}
	ra := make(chan res, 1)
	go func() {
		list, err := a.ExchangeCandidate("sess-multi", mineA)
		ra <- res{list, err}
	}()
	// 略等让 A 先登记，减少两端同时到达的竞态噪声（hub 按 token 配对，顺序不影响结果）。
	time.Sleep(50 * time.Millisecond)
	rb := make(chan res, 1)
	go func() {
		list, err := b.ExchangeCandidate("sess-multi", mineB)
		rb <- res{list, err}
	}()

	ra_ := <-ra
	rb_ := <-rb
	if ra_.err != nil || rb_.err != nil {
		t.Fatalf("HTTP 候选交换失败：A=%v B=%v", ra_.err, rb_.err)
	}
	// A 应拿回 B 的全部候选（2 个），B 应拿回 A 的全部候选（3 个）。
	if len(ra_.list) != len(mineB) {
		t.Fatalf("A 应拿回 %d 个对端候选，实际 %d: %v", len(mineB), len(ra_.list), ra_.list)
	}
	if len(rb_.list) != len(mineA) {
		t.Fatalf("B 应拿回 %d 个对端候选，实际 %d: %v", len(mineA), len(rb_.list), rb_.list)
	}
	gotA := map[string]bool{}
	for _, x := range ra_.list {
		gotA[x.String()] = true
	}
	for _, want := range mineB {
		if !gotA[want] {
			t.Fatalf("A 漏掉对端候选 %s（多候选交换被截断）", want)
		}
	}
}

// TestCandidateHTTPRejectsEmpty 空候选（分号拆出来啥都没有）必须 400，
// 而不是回一个空 peer 让 dial.go 误判成"对端未参与"。
func TestCandidateHTTPRejectsEmpty(t *testing.T) {
	base := newTestService(t, "")
	c := newProbeClient(base, "")
	if _, err := c.ExchangeCandidate("sess-empty", []string{}); err == nil {
		t.Fatal("空候选应返回错误")
	}
}
