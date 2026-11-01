//go:build windows

package update

import (
	"os"
	"os/exec"
	"syscall"
)

// applyAsset 在 Windows 上 detached 启动 InnoSetup 安装包（升级模式）。父进程随后
// 退出（调用方负责 doQuit）以释放被占用的旧 exe，安装包独立完成覆盖升级（相同 AppId）。
func applyAsset(path string) error {
	cmd := exec.Command(path)
	// DETACHED_PROCESS：使安装进程独立于父进程，父进程退出后安装包仍运行。
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Start()
}
