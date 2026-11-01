//go:build !windows

package netx

import "os/exec"

// hideConsole 非 Windows 平台无「GUI 进程 spawn 控制台程序弹黑窗」问题，
// 无需处理（macOS/Linux spawn 控制台工具不会显示窗口）。
func hideConsole(_ *exec.Cmd) {}
