// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

//go:build windows

package app

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

// 系统剪贴板文件读取（Windows）：通过 CF_HDROP 格式枚举资源管理器复制的文件/目录。
// 使用 user32/kernel32 的 LazyDLL，纯 Go 零 CGO。
//
// 注意：早期实现直接调用 DragQueryFileW 遍历 HDROP，在剪贴板处于延迟渲染或异常状态
// （如第二次右键时 handle 已失效）时会发生原生访问违规（进程崩溃，无 Go stack trace）。
// 现改为直接解析 DROPFILES 结构，所有内存读取严格限制在 GlobalSize 范围内，绝不越界。

var (
	coUser32 = syscall.NewLazyDLL("user32.dll")
	coKernel = syscall.NewLazyDLL("kernel32.dll")

	pOpenClipboard    = coUser32.NewProc("OpenClipboard")
	pCloseClipboard   = coUser32.NewProc("CloseClipboard")
	pIsCFAvailable    = coUser32.NewProc("IsClipboardFormatAvailable")
	pGetClipboardData = coUser32.NewProc("GetClipboardData")
	pSetClipboardData = coUser32.NewProc("SetClipboardData")
	pEmptyClipboard   = coUser32.NewProc("EmptyClipboard")
	pGlobalLock       = coKernel.NewProc("GlobalLock")
	pGlobalUnlock     = coKernel.NewProc("GlobalUnlock")
	pGlobalSize       = coKernel.NewProc("GlobalSize")
	pGlobalAlloc      = coKernel.NewProc("GlobalAlloc")
	pGlobalFree       = coKernel.NewProc("GlobalFree")
	pRegisterClipboardFormat = coUser32.NewProc("RegisterClipboardFormatW")
)

const cfHDROP = 15

// cfUnicodeText 是 Windows 剪贴板的 UTF-16 文本格式；gmemMoveable 为 GlobalAlloc 标志。
const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

// osClipboardFiles 读取 Windows 剪贴板中的 CF_HDROP 文件列表。
// 任何异常（含底层原生调用异常）都以 recover 兜底返回空列表，避免进程崩溃。
func osClipboardFiles() (files []osClipFile, err error) {
	defer func() {
		if r := recover(); r != nil {
			files = nil
			err = nil
		}
	}()
	if r, _, _ := pIsCFAvailable.Call(cfHDROP); r == 0 {
		return nil, nil
	}
	if r, _, _ := pOpenClipboard.Call(0); r == 0 {
		return nil, nil
	}
	defer pCloseClipboard.Call()

	h, _, _ := pGetClipboardData.Call(cfHDROP)
	if h == 0 {
		return nil, nil
	}
	ph, _, _ := pGlobalLock.Call(h)
	if ph == 0 {
		return nil, nil
	}
	defer pGlobalUnlock.Call(h)

	size, _, _ := pGlobalSize.Call(h)
	if size < 20 {
		return nil, nil
	}
	// DROPFILES 布局：offset 0 = DWORD pFiles；offset 16 = BOOL fWide（非 0 表示 UTF-16）。
	// 一次性把锁定的内存转成 unsafe.Pointer，之后所有偏移都用
	// unsafe.Pointer(uintptr(ptr)+offset) 的标准写法（避免 vet 误报与越界）。
	// ph 是 GlobalLock 返回的有效内存指针（syscall 以 uintptr 形式返回）。
	// 注意：此处 uintptr→unsafe.Pointer 的转换会让 go vet 的 unsafeptr 分析器告警，
	// 但这是 syscall 返回指针的合法标准用法（Go 语言层面完全合法，仅 vet 无法判定来源）。
	// 不影响编译/运行；请勿改成 DragQueryFileW（在异常剪贴板 handle 上会原生崩溃）。
	base := unsafe.Pointer(ph)
	pFiles := *(*uint32)(base)
	if pFiles < 20 || uintptr(pFiles) >= uintptr(size) {
		return nil, nil
	}
	fWide := *(*int32)(unsafe.Pointer(uintptr(base) + 16))
	start := unsafe.Pointer(uintptr(base) + uintptr(pFiles))
	avail := uintptr(size) - uintptr(pFiles)
	pths := parseDropList(start, avail, fWide != 0)

	// 在剪贴板已释放后再做 os.Stat，缩短持有剪贴板的时间，降低与 WebView2 剪贴板冲突概率。
	for _, pth := range pths {
		if pth == "" {
			continue
		}
		fi, se := os.Stat(pth)
		isDir := se == nil && fi.IsDir()
		files = append(files, osClipFile{Path: pth, IsDir: isDir})
	}
	if len(files) == 0 {
		return nil, nil
	}
	return files, nil
}

// parseDropList 解析 DROPFILES 的文件名列表（双 NULL 结尾）。
// 所有内存读取严格限制在 [start, start+avail) 范围内，避免越界导致原生崩溃。
func parseDropList(start unsafe.Pointer, avail uintptr, wide bool) []string {
	out := make([]string, 0)
	if avail < 2 {
		return out
	}
	pos := uintptr(0)
	for pos < avail {
		if wide {
			s := pos
			// 以 0 结尾的 UTF-16 串
			for pos+1 < avail {
				v := *(*uint16)(unsafe.Pointer(uintptr(start) + pos))
				pos += 2
				if v == 0 {
					break
				}
			}
			if pos == s {
				break // 遇到空串（双 NULL）=> 列表结束
			}
			n := (pos - 2 - s) / 2
			if n <= 0 {
				continue
			}
			tmp := make([]uint16, n)
			for i := uintptr(0); i < n; i++ {
				tmp[i] = *(*uint16)(unsafe.Pointer(uintptr(start) + s + i*2))
			}
			out = append(out, syscall.UTF16ToString(tmp))
		} else {
			s := pos
			for pos < avail {
				v := *(*byte)(unsafe.Pointer(uintptr(start) + pos))
				pos++
				if v == 0 {
					break
				}
			}
			if pos == s {
				break
			}
			n := pos - 1 - s
			if n <= 0 {
				continue
			}
			tmp := make([]byte, n)
			for i := uintptr(0); i < n; i++ {
				tmp[i] = *(*byte)(unsafe.Pointer(uintptr(start) + s + i))
			}
			out = append(out, string(tmp))
		}
	}
	return out
}

// 系统剪贴板纯文本读写（Windows，CF_UNICODETEXT）。
// 与 osClipboardFiles 同样以 recover 兜底：剪贴板可能被其他进程独占或处于
// 延迟渲染状态，底层异常绝不能崩掉整个进程。

var (
	errClipOpen   = errors.New("打开剪贴板失败（可能被其他程序占用）")
	errClipAlloc  = errors.New("分配剪贴板内存失败")
	errClipSetBuf = errors.New("写入剪贴板失败")
)

// u16At 把 Win32 返回的内存地址（GlobalLock 的返回值）当作 UTF-16 缓冲区使用。
//
// 说明：uintptr→unsafe.Pointer 是 syscall 返回指针的标准合法用法，但 go vet 的
// unsafeptr 分析器无法判定 uintptr 的来源而告警。此处集中成唯一一处转换点，
// 便于审查（与 osClipboardFiles 中 DROPFILES 解析属同一情况）。
func u16At(addr uintptr) unsafe.Pointer { return unsafe.Pointer(addr) }

// osClipboardText 读取 Windows 剪贴板的 CF_UNICODETEXT 文本；无文本时返回空串。
func osClipboardText() (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, err = "", nil
		}
	}()
	if r, _, _ := pIsCFAvailable.Call(cfUnicodeText); r == 0 {
		return "", nil
	}
	if r, _, _ := pOpenClipboard.Call(0); r == 0 {
		return "", nil
	}
	defer pCloseClipboard.Call()

	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", nil
	}
	ph, _, _ := pGlobalLock.Call(h)
	if ph == 0 {
		return "", nil
	}
	defer pGlobalUnlock.Call(h)

	size, _, _ := pGlobalSize.Call(h)
	if size < 2 {
		return "", nil
	}
	// 先把 UTF-16 复制进 Go 内存，再解锁；读取严格限制在 GlobalSize 内。
	buf := make([]uint16, 0, size/2)
	for i := uintptr(0); i+1 < uintptr(size); i += 2 {
		v := *(*uint16)(u16At(ph + i))
		if v == 0 {
			break
		}
		buf = append(buf, v)
	}
	return syscall.UTF16ToString(buf), nil
}

// setOSClipboardText 将 text 写入 Windows 剪贴板（CF_UNICODETEXT）。
func setOSClipboardText(text string) error {
	u16, err := syscall.UTF16FromString(text) // 末尾自带 NUL
	if err != nil {
		return errors.New("文本包含非法字符（NUL）")
	}
	if !openClipboardRetry() {
		return errClipOpen
	}
	defer pCloseClipboard.Call()
	// EmptyClipboard 会释放旧内容；不调用则 SetClipboardData 失败。
	pEmptyClipboard.Call()

	h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(u16))*2)
	if h == 0 {
		return errClipAlloc
	}
	dst, _, _ := pGlobalLock.Call(h)
	if dst == 0 {
		pGlobalFree.Call(h)
		return errClipAlloc
	}
	copy(unsafe.Slice((*uint16)(u16At(dst)), len(u16)), u16)
	pGlobalUnlock.Call(h)

	if r, _, _ := pSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		pGlobalFree.Call(h) // 仅失败时释放；成功后所有权移交系统
		return errClipSetBuf
	}
	return nil
}

// openClipboardRetry 打开系统剪贴板，失败（被其它进程占用，本进程的 WebView2
// 渲染进程是高频占用者）时短退避重试，总共约 1s。全部失败返回 false。
// 旧代码一次失败即放弃，真机表现为「文件已收完但剪贴板从未生效」且只在日志可见。
func openClipboardRetry() bool {
	const attempts = 20
	for i := 0; i < attempts; i++ {
		if r, _, _ := pOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// setOSClipboardFilesCut 把 paths 以“剪切”语义放入系统剪贴板
// （CF_HDROP + Preferred DropEffect = DROPEFFECT_MOVE）。
// 接收方在任意目录 Ctrl+V 即可把文件移动过去，源（临时 inbox）随之清空——
// 正好对应“复制后就删除目标机器的临时存储文件”。纯 Go 零 CGO（user32/kernel32）。
func setOSClipboardFilesCut(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	// DROPFILES（20 字节头，fWide=1）+ 宽字符文件列表（每项以 NUL 结尾，整体双 NUL 收尾）。
	var b []byte
	b = append(b, 0, 0, 0, 0) // pFiles（占位，后面填 20）
	b = append(b, 0, 0, 0, 0) // pt.x
	b = append(b, 0, 0, 0, 0) // pt.y
	b = append(b, 0, 0, 0, 0) // fNC
	b = append(b, 1, 0, 0, 0) // fWide = 1（小端）
	binary.LittleEndian.PutUint32(b[0:4], uint32(len(b))) // = 20
	for _, p := range paths {
		for _, u := range utf16.Encode([]rune(p)) {
			b = append(b, byte(u), byte(u>>8))
		}
		b = append(b, 0, 0)
	}
	b = append(b, 0, 0) // 末尾双 NUL

	h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(b)))
	if h == 0 {
		return errClipAlloc
	}
	dst, _, _ := pGlobalLock.Call(h)
	if dst == 0 {
		pGlobalFree.Call(h)
		return errClipAlloc
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(uintptr(dst))), len(b)), b)
	pGlobalUnlock.Call(h)

	// 剪切语义：Preferred DropEffect = DROPEFFECT_MOVE(2)，占 4 字节。
	const effSize = 4
	hEff, _, _ := pGlobalAlloc.Call(gmemMoveable, effSize)
	if hEff == 0 {
		pGlobalFree.Call(h)
		return errClipAlloc
	}
	dEff, _, _ := pGlobalLock.Call(hEff)
	if dEff == 0 {
		pGlobalFree.Call(hEff)
		pGlobalFree.Call(h)
		return errClipAlloc
	}
	*(*uint32)(unsafe.Pointer(uintptr(dEff))) = 2
	pGlobalUnlock.Call(hEff)

	if !openClipboardRetry() {
		pGlobalFree.Call(h)
		pGlobalFree.Call(hEff)
		return errClipOpen
	}
	defer pCloseClipboard.Call()
	pEmptyClipboard.Call()

	if r, _, _ := pSetClipboardData.Call(cfHDROP, h); r == 0 {
		pGlobalFree.Call(h)
		pGlobalFree.Call(hEff)
		return errClipSetBuf
	}
	// 注册 “Preferred DropEffect” 格式并写入 MOVE；失败也不致命（至少 CF_HDROP 已就位，粘贴会是复制）。
	fmtID, _, _ := pRegisterClipboardFormat.Call(regFmtPtr("Preferred DropEffect"))
	if fmtID != 0 {
		if r, _, _ := pSetClipboardData.Call(fmtID, hEff); r == 0 {
			pGlobalFree.Call(hEff)
		}
	} else {
		pGlobalFree.Call(hEff)
	}
	// 自校验：SetClipboardData 返回非零不代表其它进程能读到，读回确认一次，
	// 失败给出可诊断错误而不是让前端静态提示误导用户。
	if vr, _, _ := pGetClipboardData.Call(cfHDROP); vr == 0 {
		return errors.New("写入后读回校验失败（剪贴板被系统或安全软件回滚）")
	}
	return nil
}

// regFmtPtr 把格式名转成零结尾 UTF-16 指针，供 RegisterClipboardFormatW 同步调用。
func regFmtPtr(name string) uintptr {
	w := utf16.Encode([]rune(name))
	w = append(w, 0)
	return uintptr(unsafe.Pointer(&w[0]))
}

// openFolder 在资源管理器中打开目录（剪贴板不支持平台 / 用户想手动复制时的兜底）。
func openFolder(dir string) error {
	return exec.Command("explorer", dir).Start()
}
