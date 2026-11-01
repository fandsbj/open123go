// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package rdcli 是 123go 内置屏幕采集的纯 Go 远程协助协议栈（RustDesk 线思路）。
//
// 直接复用 RustDesk 验证过的组合：自定义协议 + Protobuf + NaCl 端到端加密 +
// hbbs/hbbr 信令/中继分离。本包负责把各子层（采集/协议/加密/传输/信令/中转）
// 组合成可端到端联调的整体。详细设计与分期范围见同目录 ARCHITECTURE.md。
//
// 分层：
//   - capture  : 屏幕采集（Windows GDI / Linux X11 / headless）
//   - proto    : Protobuf 消息与编解码
//   - crypto   : NaCl 端到端加密会话
//   - transport: Link 传输抽象（TCP；QUIC/KCP 为下期）
//   - relay    : hbbr 风格中继
//   - signal   : hbbs 风格信令
package rdcli
