// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"

	"open123go/internal/config"
)

// 命令行信息类选项：这些值在磁盘上是加密的，需要明文时只能从这里取。
//
//	123go -security  打印凭据加密后端与数据落盘位置
//	123go -help      打印用法
//
// 不带这些参数时正常启动 GUI（托盘 + WebView 窗口）。
const usageText = `123go —— 纯 Go 跨平台运维助手（SSH/SFTP + 远程协助）

用法：
  123go                 启动主界面（托盘常驻，关闭窗口即最小化到托盘）
  123go -security       打印凭据加密方式与配置/数据文件位置
  123go -help           显示本帮助

说明：
  连接密码、私钥、代理密码等凭据以 AES-256-GCM 加密后保存在本地，
  启动时无需输入口令即可自动解密（主密钥由系统托管，见 -security 输出）。
  环境变量 123GO_MASTER_PASSWORD 可改为口令派生主密钥（主密钥不落盘）。
`

// runInfoCommand 处理信息类选项。返回 (是否已处理, 退出码)。
func runInfoCommand(cfg *config.Config) (bool, int) {
	for _, arg := range os.Args[1:] {
		switch arg {
		case "-help", "--help", "-h", "help":
			fmt.Print(usageText)
			return true, 0

		case "-security", "--security":
			sealer, info := config.Sealer()
			out := map[string]any{
				"secret":      info,
				"enabled":     sealer.Enabled(),
				"config_path": config.Path(),
				"db_path":     config.Dir() + string(os.PathSeparator) + "123go.db",
				"platform":    runtime.GOOS,
				"note":        "连接密码/私钥/代理密码均加密落盘",
			}
			b, err := json.MarshalIndent(out, "", "  ")
			if err != nil {
				fmt.Fprintln(os.Stderr, "输出失败:", err)
				return true, 1
			}
			printInfo("123go 加密与数据位置", string(b))
			return true, 0
		}
	}
	return false, 0
}

// printInfo 输出信息；无控制台时（典型是双击启动的 windowsgui 程序）改用弹窗，
// 否则用户看不到结果。
func printInfo(title, text string) {
	if hasConsole() {
		fmt.Println(text)
		return
	}
	showNotice(title, text)
}
