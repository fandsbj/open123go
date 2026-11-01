// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

// keyPending 判断 keyHub 中是否存在指定 token 的「等待配对」登记（测试断言用）。
func keyPending(h *keyHub, token string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.pending[token]
	return ok
}

// TestClientExchangeKeyCtxAbortsAndClears 客户端把 ctx 透传到 HTTP 请求（doCtx +
// NewRequestWithContext）：ctx 取消后在途的 /api/keyexchange 必须立即中止，且服务端
// 因该请求的 r.Context() 结束而清掉本轮「等待配对」登记。
//
// 这是「幽灵配对」根因链路的客户端侧收口：请求若不能被中止，受助机停止共享 / 操作员关
// 窗口后，服务端会残留一条等待登记，被后续新会话误配成对——表现为「受助端显示共享中，
// 但操作员怎么都连不上」「重新共享有时失灵」。
func TestClientExchangeKeyCtxAbortsAndClears(t *testing.T) {
	svc := NewService("relay.example.com:18443", nil, "", "relay.example.com:18443")
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()
	c := NewClient(ts.URL, "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.ExchangeKeyCtx(ctx, "tok-ctx", bytes.Repeat([]byte{1}, 32))
		done <- err
	}()

	// 等首个请求抵达服务端并登记（进入长轮询等待对端）。
	if !waitCond(2*time.Second, func() bool { return keyPending(svc.keys, "tok-ctx") }) {
		t.Fatal("请求未在超时内抵达服务端并登记（http 信令路径异常）")
	}

	cancel() // 客户端断开：请求应被中止
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ctx 取消后 ExchangeKeyCtx 应返回错误")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 取消后 ExchangeKeyCtx 未及时返回（请求未被 ctx 中止）")
	}

	// 服务端登记应被清场：不允许残留幽灵条目。
	if !waitCond(2*time.Second, func() bool { return !keyPending(svc.keys, "tok-ctx") }) {
		t.Fatal("ctx 取消后服务端仍残留等待配对登记（幽灵条目会误配后续会话）")
	}
}

// waitCond 轮询等待条件成立（signal 包内的轻量等待辅助）。
func waitCond(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
