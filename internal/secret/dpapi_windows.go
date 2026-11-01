// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package secret

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// DPAPI：用当前 Windows 用户的登录凭据保护主密钥。密文（secret.dpapi）
// 复制到其他用户或其他机器后无法解密，因此比裸密钥文件强。
// 采用 CryptProtectData + CRYPTPROTECT_UI_FORBIDDEN：绝不弹窗，
// 满足「使用时自动解密」。
const cryptProtectUIForbidden = 0x1

// dataBlob 对应 Windows DATA_BLOB { DWORD cbData; BYTE *pbData; }。
type dataBlob struct {
	cbData uint32
	pbData *byte
}

var (
	crypt32DLL  = syscall.NewLazyDLL("crypt32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procCryptProtectData   = crypt32DLL.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32DLL.NewProc("CryptUnprotectData")
	procLocalFree          = kernel32DLL.NewProc("LocalFree")
)

// dpapiSupported 报告当前平台是否具备 DPAPI。
func dpapiSupported() bool { return true }

// dpapiLoadOrCreate 读取（必要时创建）DPAPI 保护的主密钥。
// 已有文件但解密失败时**不重建**：重建会让既有密文永久失配。
func dpapiLoadOrCreate(path string) ([]byte, error) {
	blob, err := os.ReadFile(path)
	if err == nil {
		if len(blob) == 0 {
			return nil, fmt.Errorf("DPAPI 密钥文件 %s 为空，为避免密文失配不做自动重建", path)
		}
		key, derr := dpapiUnprotect(blob)
		if derr != nil {
			return nil, fmt.Errorf("DPAPI 解密主密钥失败（%s 可能来自其他 Windows 用户或电脑）: %w", path, derr)
		}
		if len(key) != keyLen {
			return nil, fmt.Errorf("DPAPI 主密钥长度异常: %d", len(key))
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, gerr := randomBytes(keyLen)
	if gerr != nil {
		return nil, gerr
	}
	protected, perr := dpapiProtect(key)
	if perr != nil {
		return nil, perr
	}
	if werr := writeFilePrivate(path, protected); werr != nil {
		return nil, werr
	}
	return key, nil
}

// dpapiProtect 用 DPAPI 加密数据（绑定当前用户）。
func dpapiProtect(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("DPAPI: 待加密数据为空")
	}
	in := dataBlob{cbData: uint32(len(plain)), pbData: &plain[0]}
	var out dataBlob
	r, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // szDataDescr：不附加描述
		0, // pOptionalEntropy
		0, // pvReserved
		0, // pPromptStruct
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(plain) // 防止 plain 在系统调用期间被 GC 移动/回收
	if r == 0 {
		return nil, fmt.Errorf("CryptProtectData 失败: %w", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData))) //nolint:errcheck
	return copyAndFree(out), nil
}

// dpapiUnprotect 用 DPAPI 解密数据。
func dpapiUnprotect(sealed []byte) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, errors.New("DPAPI: 待解密数据为空")
	}
	in := dataBlob{cbData: uint32(len(sealed)), pbData: &sealed[0]}
	var out dataBlob
	r, _, err := procCryptUnprotectData.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // ppszDataDescr：不需要描述
		0, // pOptionalEntropy
		0, // pvReserved
		0, // pPromptStruct
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(sealed)
	if r == 0 {
		return nil, fmt.Errorf("CryptUnprotectData 失败: %w", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData))) //nolint:errcheck
	return copyAndFree(out), nil
}

// copyAndFree 把 DATA_BLOB 内容复制到 Go 堆内存（LocalFree 后原内存即失效，
// 必须先复制再释放）。
func copyAndFree(b dataBlob) []byte {
	if b.pbData == nil || b.cbData == 0 {
		return nil
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, int(b.cbData)))
	return out
}
