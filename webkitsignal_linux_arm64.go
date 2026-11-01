// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build linux && arm64

package main

import (
	"log"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const saOnStack = 0x08000000 // Linux SA_ONSTACK
const saSigInfo = 0x00000004 // Linux SA_SIGINFO

// uiTID 记录运行 glaze/WebKit 事件循环的 UI 线程内核 TID（gettid）。
//
// 为什么只需要这一个线程响应 JSC 的 GC 信号（SIGUSR1=10）：
//   - glaze 在 Linux 是纯 purego 实现，所有 WebKitGTK API（含会进入 JSC 的
//     webkit_web_view_run_javascript 等）都经主线程的 g_main_context_iteration
//     串行执行；辅助窗口在 Linux 也被 Dispatch 回同一个 UI 线程。因此只有这一个
//     线程真正进入 JSC，只有它需要处理 JSC 的 GC 信号。
//   - 其余 Go 线程（网络读写、定时器等）从不开 JSC，也不持有 JSC 指针
//     （glaze 把 WebView 当作 uintptr 透明句柄，不视为 GC 根）。
//
// JSC 做 stop-the-world GC 时会向进程内所有线程发 SIGUSR1 做 safepoint。若让
// JSC 的原生信号处理器在普通 Go 线程上运行，它会扫描/改写该线程上下文，导致 Go
// GC 随后解栈时撞坏帧、在 runtime.(*unwinder).next（traceback.go:463）解引用
// nil gp.m（addr=0x118）崩溃——这正是此前 c.log 的表现。
//
// 解决办法：接管 SIGUSR1，仅 UI 线程转发给 JSC 原处理器，其余线程直接忽略
// （立即返回，JSC 视为已 safepoint，既不污染上下文也不死锁）。
var uiTID atomic.Uint64

// jscHandlerPtr 保存 JSC 原始的 SIGUSR1 sa_sigaction 函数指针，由
// initWebKitSignalWorkaround 在 glaze.New 之后读取并写入。
var jscHandlerPtr uintptr

// SetUIThreadID 在 UI 线程（runtime.LockOSThread 之后）调用，记录该线程的
// 内核 TID，供信号拦截器判断「当前线程是不是 UI 线程」。
func SetUIThreadID() {
	tid, _, _ := unix.Syscall(unix.SYS_GETTID, 0, 0, 0)
	uiTID.Store(uint64(tid))
}

// jscForward 由 webkitsignal_linux_arm64.s 实现：直接 BLR 到 jscHandlerPtr 指向的
// C 函数（JSC 原 SIGUSR1 处理器），不经过 runtime.cgocall，避免信号上下文里操作
// Go 运行时状态。参数 signum/info/ctx 由 purego.NewCallback 以 C ABI（R0/R1/R2）
// 传入，与 JSC 的 sa_sigaction(int, siginfo_t*, ucontext_t*) 完全一致。
func jscForward(signum, info, ctx uintptr)

// kernelSigaction 是 linux/arm64 内核 rt_sigaction 使用的 struct sigaction 布局。
// 64 位内核：sa_handler(8) / sa_flags(8) / sa_restorer(8) / sa_mask(8) = 32 字节。
type kernelSigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64 // sigset_t，64 位内核为 8 字节
}

func rawSigaction(sig syscall.Signal, act, old *kernelSigaction) error {
	_, _, errno := syscall.Syscall6(unix.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)),
		unsafe.Sizeof(uint64(0)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// initWebKitSignalWorkaround 根治 glaze(purego) 在 arm64 Linux 嵌入 WebKitGTK 的 GC 崩溃：
// 接管 JSC 的 SIGUSR1（信号 10）处理器，仅 UI 线程转发给 JSC 原处理器，其余线程忽略。
//
// 注意：本函数必须在 glaze.New 之后调用（此时 JSC 的信号处理器已安装，可读取并保存），
// 由 createMainWindow 在 glaze.New 返回后调用。
func initWebKitSignalWorkaround() {
	// 1) 读出 JSC 当前为 SIGUSR1 安装的处理器（sa_sigaction）。
	var old kernelSigaction
	if err := rawSigaction(syscall.SIGUSR1, nil, &old); err != nil {
		log.Printf("[webkitsignal] 读取 SIGUSR1 原处理器失败: %v", err)
		return
	}
	// handler 字段是 union：0=SIG_DFL，1=SIG_IGN，其余为真实处理器地址。
	if old.handler == 0 || old.handler == 1 {
		log.Printf("[webkitsignal] SIGUSR1 处理器为默认(DPL/IGN)，JSC 未安装，无需拦截")
		return
	}
	jscHandlerPtr = old.handler

	// 2) 安装我们的拦截处理器：UI 线程转发给 JSC，其余线程直接返回（无操作）。
	//    转发路径用汇编 jscForward 直接 BLR，避开 runtime.cgocall。
	ourCb := purego.NewCallback(func(signum, info, ctx uintptr) uintptr {
		tid, _, _ := syscall.Syscall(unix.SYS_GETTID, 0, 0, 0)
		if uiTID.Load() == 0 || uint64(tid) == uiTID.Load() {
			jscForward(signum, info, ctx)
		}
		return 0
	})

	install := func() {
		sa := kernelSigaction{
			handler: ourCb,
			flags:   saSigInfo | saOnStack,
		}
		if err := rawSigaction(syscall.SIGUSR1, &sa, nil); err != nil {
			log.Printf("[webkitsignal] 安装拦截处理器失败: %v", err)
			return
		}
		log.Printf("[webkitsignal] 已安装 SIGUSR1 拦截处理器（仅 UI 线程转发 JSC 原处理器）")
	}
	install()

	// 3) JSC 偶尔会重装信号处理器（如新建 WebContext），周期兜底：若当前处理器已不是
	//    我们的拦截器，重新保存 JSC 当前处理器并覆盖安装我们的拦截器，杜绝窗口期被 JSC
	//    直接命中普通 Go 线程导致崩溃。
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			var cur kernelSigaction
			if rawSigaction(syscall.SIGUSR1, nil, &cur) != nil {
				continue
			}
			// 仍是我们安装的拦截器？比较函数指针即可（NewCallback 对同一闭包返回稳定地址）。
			if cur.handler != 0 && cur.handler != 1 && cur.handler != ourCb {
				if cur.flags&saSigInfo != 0 {
					jscHandlerPtr = cur.handler // 保存 JSC 新安装的处理器
				}
				install()
			}
		}
	}()
}
