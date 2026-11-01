// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

// blockingReader 在读到 cancelAfter 字节后取消 ctx，用于模拟传输中途被中止。
type blockingReader struct {
	cancelAfter int
	cancel      context.CancelFunc
	read        int
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if r.read >= r.cancelAfter {
		r.cancel() // 取消后返回 0,nil，让拷贝循环在下一轮开头检测到取消并退出
		return 0, nil
	}
	n := len(p)
	if n > r.cancelAfter-r.read {
		n = r.cancelAfter - r.read
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.read += n
	return n, nil
}

// TestCopyStreamAbort 验证中止信号能让拷贝循环停下（任务栏「中止」的后端依据）。
func TestCopyStreamAbort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1) 进入前已取消：立即返回 ctx.Err()
	cancel()
	if err := copyStream(ctx, io.Discard, bytes.NewReader([]byte("abc")), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消的 ctx 应返回 context.Canceled，实际 %v", err)
	}

	// 2) 传输中途取消：返回 ctx.Err()，且不会把全部数据写完
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	r := &blockingReader{cancelAfter: 32, cancel: cancel2}
	var dst bytes.Buffer
	err := copyStream(ctx2, &dst, r, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("中途取消应返回 context.Canceled，实际 %v", err)
	}
	if dst.Len() != 32 {
		t.Fatalf("中止后不应继续写入：已写 %d 字节", dst.Len())
	}
}

// TestTotalItemBytes 验证进度分母计算（未知大小按 0 计）。
func TestTotalItemBytes(t *testing.T) {
	got := totalItemBytes([]xferItem{{Size: 10}, {Size: -1}, {Size: 32}})
	if got != 42 {
		t.Fatalf("totalItemBytes = %d，期望 42", got)
	}
}

// TestXferProgressThrottle 验证进度行节流：force=true 必须输出，非 force 在窗口内被抑制。
func TestXferProgressThrottle(t *testing.T) {
	var buf bytes.Buffer
	p := newXferProgress(context.Background(), &buf, 100)
	p.emit("a", 0, 100, true)  // 强制输出
	p.emit("a", 1, 100, false) // 窗口内，被抑制
	if n := bytes.Count(buf.Bytes(), []byte("\n")); n != 1 {
		t.Fatalf("期望仅 1 行进度，实际 %d 行: %s", n, buf.String())
	}
	if !bytes.Contains(buf.Bytes(), []byte(`"total_size":100`)) {
		t.Fatalf("进度行缺少总量字段: %s", buf.String())
	}
}
