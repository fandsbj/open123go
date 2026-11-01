// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Command testssh 启动一个真实可用的 SSH+SFTP 测试服务器，
// 用于 123go 图形界面的“真机联调”：
//   - 在 123go 中新建连接，主机填下方地址、账号密码见下方输出
//   - 首次连接会弹出“新主机密钥信任”提示（验证 M2 known_hosts）
//   - 断开本服务器（Ctrl+C）后再做 SFTP 操作，可观察自动重连
//   - 用 SFTP 面板的复制/剪切 + 粘贴（到另一会话或本机）验证剪贴板
//
// 该服务器仅用于本地联调，请勿暴露到公网。
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"open123go/internal/sshtest"
)

func main() {
	srv, err := sshtest.StartServer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动测试服务器失败: %v\n", err)
		os.Exit(1)
	}
	defer srv.Stop()

	fmt.Println("==================================================")
	fmt.Println("  123go 真机联调测试服务器已启动（SSH + SFTP）")
	fmt.Println("==================================================")
	fmt.Printf("  监听地址 : %s\n", srv.Addr)
	fmt.Printf("  账号     : %s\n", srv.User)
	fmt.Printf("  密码     : %s\n", srv.Password)
	fmt.Printf("  SFTP根目录: %s\n", srv.RootDir)
	fmt.Println("--------------------------------------------------")
	fmt.Println("  在 123go 中新建连接时填写上述地址/账号/密码即可。")
	fmt.Println("  首次连接会弹出新主机密钥信任提示（M2 known_hosts 验证）。")
	fmt.Printf("  known_hosts 参考行:\n    %s\n", srv.KnownHostsLine())
	fmt.Println("==================================================")
	fmt.Println("  ⚠ 安全提示：本服务器仅用于本地联调，切勿暴露到公网。")
	fmt.Println("  ⚠ 由于 pkg/sftp 的服务端工作目录仅对“相对路径”生效，")
	fmt.Println("  ⚠ 客户端若使用绝对路径（如浏览根目录 /）会映射到真实文件系统")
	fmt.Println("  ⚠ 根（Windows 上为 C:\\）。建议只在子目录内做读写验证。")
	fmt.Println("==================================================")
	fmt.Println("  按 Ctrl+C 停止服务器（可借此观察客户端断线重连）...")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Println("\n收到停止信号，正在关闭服务器...")
}
