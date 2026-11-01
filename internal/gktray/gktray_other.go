//go:build !linux

package gktray

import "fmt"

// Start 非 Linux 平台不支持 GtkStatusIcon 托盘（托盘由其它机制提供），直接返回错误，
// 由调用方忽略并走各自的原生托盘路径。
func Start(icon []byte, showMain, openHostSettings, openOperator, quit func(), getAutoStart func() bool, setAutoStart func(bool) error, gtkLoopRunning bool) error {
	return fmt.Errorf("非 Linux 平台不支持 GtkStatusIcon 托盘")
}
