//go:build !linux && !darwin && !windows

package main

// acquireInstanceLock 其它平台（理论上不可达）的占位实现：不施加单实例限制。
func acquireInstanceLock() (func(), bool) {
	return func() {}, false
}
