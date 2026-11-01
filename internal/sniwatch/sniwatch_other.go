//go:build !linux

// Package sniwatch 的非 Linux 桩实现：Linux 之外无需 SNI watcher 兜底。
package sniwatch

// Start 在非 Linux 平台为空操作，始终返回 active=false。
func Start() (bool, error) { return false, nil }

// WatcherOnBus 在非 Linux 平台恒为 true（由平台原生托盘机制处理，不走 SNI 兜底判断）。
func WatcherOnBus() bool { return true }
