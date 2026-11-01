// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package session

// TestViewerStartMismatchReportsClearError 机器码/会话不匹配时，viewer.Start 必须
// 明确返回「机器码和会话不匹配」且 errors.Is 可识别——而不是笼统的「配对失败」。
// 否则前端只能显示「已断开」，全屏/独立窗口下用户根本看不到真因
// （fix：远程协助报错必须明示机器码和会话不匹配）。
import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"open123go/internal/rdcli/signal"
)

func TestViewerStartMismatchReportsClearError(t *testing.T) {
	srv := signal.NewService("relay.example:8443", nil, "", "relay.example:8443")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cli := signal.NewClient(ts.URL, "")
	// 受助机以机器码 mc-A 登记会话 sess-1。
	if err := cli.CreateSession("mc-A", "sess-1", make([]byte, 32)); err != nil {
		t.Fatalf("登记会话失败: %v", err)
	}
	// 操作员用错误的机器码 mc-B 配对 → 信令侧判定不匹配。
	sig := &httpSignal{c: cli}
	v, err := NewViewer(&Config{MachineCode: "mc-B", SessionID: "sess-1"}, sig)
	if err != nil {
		t.Fatal(err)
	}
	startErr := v.Start()
	if startErr == nil {
		t.Fatal("机器码不匹配时 Start 必须失败")
	}
	if !errors.Is(startErr, signal.ErrMismatch) {
		t.Fatalf("Start 错误应携带 ErrMismatch 根（供前端/上层识别），实际: %v", startErr)
	}
	if !strings.Contains(startErr.Error(), "机器码和会话不匹配") {
		t.Fatalf("Start 错误必须明示「机器码和会话不匹配」，实际: %v", startErr)
	}
}
