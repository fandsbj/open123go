# open123go 社区版 —— 纯 Go 跨平台运维助手
# Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
# Author: fanmateds@163.com
# SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

#include "textflag.h"

// jscForward 直接跳转到保存的 JSC SIGUSR1 处理器（C 函数指针 jscHandlerPtr），
// 不经 runtime.cgocall，避免在信号上下文里操作 Go 运行时状态。
//
// 参数由 purego.NewCallback 以 C ABI 传入并保持于寄存器：
//   R0 = signum, R1 = info (siginfo_t*), R2 = ctx (ucontext_t*)
// 与 JSC 的 sa_sigaction(int, siginfo_t*, ucontext_t*) 完全一致，故可直接 BLR。
TEXT ·jscForward(SB), NOSPLIT, $0-24
	MOVD ·jscHandlerPtr(SB), R3
	CMP  ZR, R3
	BEQ  ret
	BL   (R3)
ret:
	RET
