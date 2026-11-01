//go:build windows

package app

import "syscall"

// localDrives 枚举 Windows 本地盘符（kernel32.GetLogicalDrives，纯 syscall 零 CGO）。
// 返回形如 "C:\" 的列表。
func localDrives() []string {
	p := syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDrives")
	r, _, _ := p.Call()
	var out []string
	for i := 0; i < 26; i++ {
		if r&(1<<uint(i)) != 0 {
			out = append(out, string(rune('A'+i))+`:\`)
		}
	}
	return out
}
