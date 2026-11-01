// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package main

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

const regRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// advapi32 懒加载：Go 1.26 的 syscall 未导出 RegSetValueEx/RegDeleteValue，这里直接声明。
var (
	advapi32         = syscall.NewLazyDLL("advapi32.dll")
	procRegSetValue  = advapi32.NewProc("RegSetValueExW")
	procRegDeleteVal = advapi32.NewProc("RegDeleteValueW")
)

// autoStartEnabled 返回是否已通过注册表 Run 键实现开机自启。
func autoStartEnabled() bool {
	var key syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER,
		syscall.StringToUTF16Ptr(regRunKey), 0, syscall.KEY_READ, &key); err != nil {
		return false
	}
	defer syscall.RegCloseKey(key)
	// 仅判断 123go 值是否存在（不关心内容）
	err := syscall.RegQueryValueEx(key, syscall.StringToUTF16Ptr("123go"), nil, nil, nil, nil)
	return err == nil
}

// setAutoStart 在 HKCU\...\Run 下写入/删除 123go 自启项（enable=true 写入当前 exe 路径）。
func setAutoStart(enable bool) error {
	var key syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER,
		syscall.StringToUTF16Ptr(regRunKey), 0, syscall.KEY_SET_VALUE, &key); err != nil {
		return err
	}
	defer syscall.RegCloseKey(key)

	if !enable {
		_ = regDeleteValue(key, "123go") // 删除自启项；不存在也视为成功
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 带空格的路径用引号包裹，避免命令行解析错误
	val := exe
	if strings.Contains(exe, " ") && !strings.HasPrefix(exe, `"`) {
		val = `"` + exe + `"`
	}
	return regSetStringValue(key, "123go", val)
}

// regSetStringValue 写入 REG_SZ 值（直接调用 advapi32.RegSetValueExW）。
func regSetStringValue(key syscall.Handle, name, value string) error {
	n, _ := syscall.UTF16PtrFromString(name)
	data, _ := syscall.UTF16FromString(value)
	_, _, errno := syscall.SyscallN(procRegSetValue.Addr(),
		uintptr(key),
		uintptr(unsafe.Pointer(n)),
		0,
		uintptr(syscall.REG_SZ),
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)*2),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// regDeleteValue 删除指定值（直接调用 advapi32.RegDeleteValueW）。
func regDeleteValue(key syscall.Handle, name string) error {
	n, _ := syscall.UTF16PtrFromString(name)
	_, _, errno := syscall.SyscallN(procRegDeleteVal.Addr(),
		uintptr(key),
		uintptr(unsafe.Pointer(n)),
	)
	if errno != 0 {
		return errno
	}
	return nil
}
