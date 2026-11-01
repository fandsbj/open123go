// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build integration

package sshx

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"open123go/internal/sshtest"
)

// TestIntegrationKnownHosts 用真实 SSH 服务器验证 known_hosts 三场景：
// 1) 未知主机首次连接 → accept-new 自动信任（HostKeyNew=true，写入文件）
// 2) 同密钥二次连接 → 已知主机（HostKeyNew=false，成功）
// 3) 更换主机密钥后再连 → 拒绝（防 MITM）
func TestIntegrationKnownHosts(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	m := NewManager(khPath)
	ctx := context.Background()
	spec := ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password}

	// 1) 首次连接：未知主机应自动信任
	sess1, err := m.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}
	defer sess1.Close()
	if !sess1.HostKeyNew {
		t.Errorf("首次连接 HostKeyNew 应为 true")
	}
	data, rerr := os.ReadFile(khPath)
	if rerr != nil {
		t.Fatalf("known_hosts 未写入: %v", rerr)
	}
	if len(data) == 0 {
		t.Fatalf("known_hosts 文件为空")
	}
	t.Logf("known_hosts 已写入:\n%s", string(data))

	// 2) 二次连接：同密钥应视为已知主机
	sess2, err := m.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("二次连接失败: %v", err)
	}
	defer sess2.Close()
	if sess2.HostKeyNew {
		t.Errorf("二次连接 HostKeyNew 应为 false（已知主机）")
	}

	// 3) 更换主机密钥后再连：应被拒绝（防 MITM）
	if _, err := srv.RotateHostKey(); err != nil {
		t.Fatalf("更换主机密钥失败: %v", err)
	}
	_, err = m.Connect(ctx, spec)
	if err == nil {
		t.Fatalf("主机密钥变更后连接应当被拒绝，但意外成功了")
	}
	t.Logf("密钥变更后被拒绝（符合预期）: %v", err)
}

// TestIntegrationReconnect 用真实 SSH 服务器验证断线重连：
// 建立会话并成功 List → 服务端强制断开底层连接 → 再次 List 应自动重连成功。
func TestIntegrationReconnect(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	m := NewManager(khPath)
	ctx := context.Background()
	spec := ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password}

	sess, err := m.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer sess.Close()

	// 初始 SFTP 操作成功
	if _, err := sess.List("."); err != nil {
		t.Fatalf("初始 List 失败: %v", err)
	}

	// 服务端强制断开所有客户端连接（模拟网络中断）
	n := srv.CloseAllClients()
	if n == 0 {
		t.Fatalf("没有可断开的客户端连接")
	}
	t.Logf("已断开 %d 个底层连接", n)

	// 等待客户端感知到断开
	time.Sleep(300 * time.Millisecond)

	// 再次 List 应触发自动重连并成功
	if _, err := sess.List("."); err != nil {
		t.Fatalf("断开后重连 List 失败: %v", err)
	}
	if sess.Dead() {
		t.Errorf("重连成功后不应处于 dead 状态")
	}
	t.Logf("断线重连成功，新会话仍可正常 SFTP 操作")
}

// TestIntegrationAutoReconnect 验证「窗口未关则持续自动重连」+「重试 5 次才显示断联」：
// 1) 建立会话并成功 List；
// 2) 停掉服务器（底层连接被 RST，客户端感知断链）；
// 3) 轮询状态：应在连续重连失败后进入 disconnected（证明「重试 5 次显示断联」）；
// 4) 在同一地址重新拉起服务器；
// 5) 不调用任何显式操作，状态应在限定时间内自行回到 connected（证明「窗口未关持续自动重连」）；
// 6) 最终 List 成功，链路功能恢复。
//
// 旧实现（keepAliveLoop 重连失败后 s.client==nil 直接 continue、再也不重试）会在本测试
// 第 5 步永久卡在 disconnected，从而失败；新实现会持续重试直至恢复。
func TestIntegrationAutoReconnect(t *testing.T) {
	srv, err := sshtest.StartServer()
	if err != nil {
		t.Fatalf("启动测试服务器失败: %v", err)
	}
	defer srv.Stop()

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	m := NewManager(khPath)
	ctx := context.Background()
	spec := ConnSpec{Host: srv.Host, Port: srv.Port, User: srv.User, Password: srv.Password}

	sess, err := m.Connect(ctx, spec)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer sess.Close()

	if _, err := sess.List("."); err != nil {
		t.Fatalf("初始 List 失败: %v", err)
	}

	// 停掉服务器：客户端连接被 RST，应感知断链并进入自动重连
	srv.Stop()

	// 轮询：应能观察到 reconnecting → 连续失败达阈值后 disconnected
	deadline := time.Now().Add(40 * time.Second)
	sawReconnecting, sawDisconnected := false, false
	for time.Now().Before(deadline) {
		switch sess.StateInfo()["state"] {
		case "reconnecting":
			sawReconnecting = true
		case "disconnected":
			sawDisconnected = true
		}
		if sawDisconnected {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !sawReconnecting {
		t.Errorf("未观察到 reconnecting 状态（自动重连逻辑可能未触发）")
	}
	if !sawDisconnected {
		t.Errorf("未在 5 次重连失败后观察到 disconnected 状态")
	}
	t.Logf("已观察到 reconnecting → disconnected（重试达阈值后显示断联）")

	// 在同一地址、同一主机密钥重新拉起服务器（端口可能短暂 TIME_WAIT，重试绑定）。
	// 必须复用同一把主机密钥：否则客户端 known_hosts 校验会因密钥变更拒绝重连（防 MITM 的正确行为）。
	var srv2 *sshtest.Server
	for i := 0; i < 20; i++ {
		srv2, err = srv.Restart()
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("重新拉起服务器失败: %v", err)
	}
	defer srv2.Stop()

	// 不调用任何显式操作，状态应自行回到 connected（持续自动重连）
	recovered := false
	deadline2 := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline2) {
		if sess.StateInfo()["state"] == "connected" {
			recovered = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("服务器恢复后，客户端在 40s 内未自动重连成功（窗口未关应持续自动重连）")
	}
	if _, err := sess.List("."); err != nil {
		t.Fatalf("自动重连后 List 失败: %v", err)
	}
	t.Logf("断链→显示断联→服务器恢复后自动重连成功，功能恢复")
}
