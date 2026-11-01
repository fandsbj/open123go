// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"open123go/internal/rdcli/relay"
	"github.com/gorilla/websocket"
)

// TestFileTransferPush 用真实 hbbr 中继验证「纯推送」文件接收模型（不再列目录）：
//
//	正向通道 sessionID+"-file"  : 操作员 push 文件 → 受助机落到 InboxDir(forward)
//	反向通道 sessionID+"-opfile": 受助机 push 文件 → 操作员落到 InboxDir(reverse)
//
// 两条通道令牌不同（-file / -opfile），必须落到不同 inbox、互不串台。
//
// 注：文件通道与屏幕/对话通道共用同一台 hbbr 中继（relay.Dial 走 RDRT2 + 同一 AuthFunc），
// 这里用真实 hbbr 起中继，确保端到端链路与线上部署一致（早期版本误用 WebSocket Hub，
// 而生产 relay 只提供 hbbr 原始 TCP，导致文件通道根本连不上）。
func TestFileTransferPush(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const sid = "RD-PUSH-SESSION"
	ft := sid + "-file"    // 等价于 app.fileToken(sid)，直接作中继通道名
	ftOp := sid + "-opfile" // 等价于 app.fileTokenOp(sid)

	// 清理上次运行残留，避免同名文件被去重成 hello(1).txt 干扰断言
	_ = os.RemoveAll(InboxDir(ft))
	_ = os.RemoveAll(InboxDir(ftOp))

	var mu sync.Mutex
	received := map[string][]string{} // token -> 落盘路径列表
	startHost := func(token string) {
		go func() {
			_ = HostFile(ctx, relaySrv.Addr(), token, auth, func(paths []string) {
				mu.Lock()
				received[token] = append(received[token], paths...)
				mu.Unlock()
			})
		}()
	}
	startHost(ft)
	startHost(ftOp)

	// —— 正向：操作员 push 一个文件到受助机 ——
	fwd, err := relay.Dial(ctx, relaySrv.Addr(), ft, auth)
	if err != nil {
		t.Fatalf("正向 viewer 连接失败: %v", err)
	}
	defer fwd.Close()
	viewerPush(t, fwd, "hello.txt", []byte("hello-from-operator"), 7)
	// 收尾（done）触发 onReceived
	mustWriteMsg(t, fwd, mustJSON(map[string]any{"t": "done"}))

	waitReceived(t, &mu, received, ft, 1)
	mu.Lock()
	paths := received[ft]
	mu.Unlock()
	if len(paths) != 1 {
		t.Fatalf("正向应收到 1 个文件，实际 %d: %v", len(paths), paths)
	}
	if !strings.HasSuffix(paths[0], "hello.txt") {
		t.Fatalf("落盘路径异常: %s", paths[0])
	}
	checkFile(t, paths[0], "hello-from-operator")
	// 反向 inbox 必须为空（互不串台）
	mu.Lock()
	if len(received[ftOp]) != 0 {
		t.Fatalf("反向 inbox 不应收到正向文件: %v", received[ftOp])
	}
	mu.Unlock()

	// —— 路径穿越防护：对端给绝对/.. 路径，只取其文件名 ——
	rev, err := relay.Dial(ctx, relaySrv.Addr(), ftOp, auth)
	if err != nil {
		t.Fatalf("反向 viewer 连接失败: %v", err)
	}
	defer rev.Close()
	viewerPush(t, rev, "../../evil.txt", []byte("pwnd"), 4)
	mustWriteMsg(t, rev, mustJSON(map[string]any{"t": "done"}))
	waitReceived(t, &mu, received, ftOp, 1)
	mu.Lock()
	evilPath := received[ftOp][0]
	mu.Unlock()
	if filepath.Base(evilPath) != "evil.txt" {
		t.Fatalf("穿越防护失效，落盘名=%s", evilPath)
	}
	if !strings.HasPrefix(evilPath, InboxDir(ftOp)) {
		t.Fatalf("文件逃出了 inbox：%s", evilPath)
	}
	checkFile(t, evilPath, "pwnd")
}

// TestFileTransferChunked 验证分片上传：单文件被拆成多帧，host 端拼回完整内容。
func TestFileTransferChunked(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const sid = "RD-CHUNK-SESSION"
	ft := sid + "-file"
	_ = os.RemoveAll(InboxDir(ft)) // 清理上次运行残留
	var mu sync.Mutex
	received := map[string][]string{}
	go func() {
		_ = HostFile(ctx, relaySrv.Addr(), ft, auth, func(paths []string) {
			mu.Lock()
			received[ft] = append(received[ft], paths...)
			mu.Unlock()
		})
	}()

	conn, err := relay.Dial(ctx, relaySrv.Addr(), ft, auth)
	if err != nil {
		t.Fatalf("viewer 连接失败: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte("ABCDEF0123456789"), 5000) // 80KB
	viewerPush(t, conn, "big.bin", payload, 1024)              // 1KB/片
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "done"}))

	waitReceived(t, &mu, received, ft, 1)
	mu.Lock()
	p := received[ft][0]
	mu.Unlock()
	checkFile(t, p, string(payload))
}

// TestFileTransferAuthRejected 生产部署 require_account 下，空凭据应被中继拒绝（不再静默连上后无反应）。
func TestFileTransferAuthRejected(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	// 用错误凭据拨文件子通道，必须失败（早期版本因不传凭据 + 误用 WebSocket Hub，
	// 既不报错也连不上，表现成“传不过去”且无从排查）。
	if _, err := relay.Dial(ctx, relaySrv.Addr(), "RD-AUTH-file", "wrong"); err == nil {
		t.Fatalf("错误凭据竟被中继接受，鉴权形同虚设")
	}
	// 正确凭据应可建立文件子通道。
	if c, err := relay.Dial(ctx, relaySrv.Addr(), "RD-AUTH-file", auth); err != nil {
		t.Fatalf("正确凭据被拒: %v", err)
	} else {
		_ = c.Close()
	}
}

// TestFileTransferStringSize 回归：put 的 size 字段即使被对端当成字符串下发（"11"），
// 接收端也必须正确解析并完成接收，且 begin/done 等无 size 字段的控制消息不得被误判为
// “非法协议帧”而丢弃（曾经的真实 bug：done 被吞掉导致整批文件永不触发 onReceived）。
func TestFileTransferStringSize(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const token = "RD-STR-SIZE-file"
	_ = os.RemoveAll(InboxDir(token))
	var mu sync.Mutex
	received := map[string][]string{}
	go func() {
		_ = HostFile(ctx, relaySrv.Addr(), token, auth, func(paths []string) {
			mu.Lock()
			received[token] = append(received[token], paths...)
			mu.Unlock()
		})
	}()

	conn, err := relay.Dial(ctx, relaySrv.Addr(), token, auth)
	if err != nil {
		t.Fatalf("viewer 连接失败: %v", err)
	}
	defer conn.Close()

	// 与 viewerPush 等价，但 size 以字符串下发，专打 size 解析分支。
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "begin"}))
	mustWriteMsg(t, conn, mustJSON(map[string]any{
		"t":    "put",
		"path": "hello.txt",
		"size": "11", // 字符串而非数字
	}))
	mustWriteMsg(t, conn, []byte("hello world"))
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "done"}))

	waitReceived(t, &mu, received, token, 1)
	mu.Lock()
	paths := received[token]
	mu.Unlock()
	if len(paths) != 1 {
		t.Fatalf("应收到 1 个文件，实际 %d: %v", len(paths), paths)
	}
	checkFile(t, paths[0], "hello world")
}

// TestFileTransferProgress 回归：接收端必须能上报进行中的接收进度（前端“收到的文件”
// 面板据此显示实时进度条，曾经的缺陷是接收全程黑箱无进度）；文件收完后进度必须归位
// （active=false 且 files_done 递增）。
func TestFileTransferProgress(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const token = "RD-PROG-file"
	_ = os.RemoveAll(InboxDir(token))
	var mu sync.Mutex
	received := map[string][]string{}
	go func() {
		_ = HostFile(ctx, relaySrv.Addr(), token, auth, func(paths []string) {
			mu.Lock()
			received[token] = append(received[token], paths...)
			mu.Unlock()
		})
	}()

	conn, err := relay.Dial(ctx, relaySrv.Addr(), token, auth)
	if err != nil {
		t.Fatalf("viewer 连接失败: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte{0x5A}, 64*1024)
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "begin"}))
	mustWriteMsg(t, conn, mustJSON(map[string]any{
		"t":    "put",
		"path": "prog.bin",
		"size": int64(len(payload)),
	}))
	// 先推一半，等接收端进度变为「进行中且已收到字节」
	half := len(payload) / 2
	mustWriteMsg(t, conn, payload[:half])
	waitProgress(t, token, int64(half))
	mustWriteMsg(t, conn, payload[half:])
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "done"}))

	waitReceived(t, &mu, received, token, 1)
	// 收完后进度应归位：active=false 且 files_done=1
	deadline := time.Now().Add(5 * time.Second)
	for {
		p := RecvSnapshot(token)
		if !p.Active && p.FilesDone >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("进度未归位: %+v", p)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	path := received[token][0]
	mu.Unlock()
	checkFile(t, path, string(payload))
}

// TestHostFileResilient 回归：受助机接收端必须在操作员文件通道断开后“复活”并重拨中继，
// 使下一次上传仍能配对成功。旧实现里 HostFile 在首轮对端断开后随中继 pump 一起退出，
// 不再重拨——于是第二次上传永远等不到 put-ack，前端表现为“一直正在上传、对方收不到”。
// 这正是用户报告的“文件上传不生效、两边都没有处理”的根因之一（另一根是前端令牌锚定到
// 了过期/空的 fSessionId 输入框，已由 web/remote.html 修正）。
func TestHostFileResilient(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const token = "RD-RESILIENT-file"
	_ = os.RemoveAll(InboxDir(token))
	var mu sync.Mutex
	received := map[string][]string{}
	go func() {
		_ = HostFile(ctx, relaySrv.Addr(), token, auth, func(paths []string) {
			mu.Lock()
			received[token] = append(received[token], paths...)
			mu.Unlock()
		})
	}()

	// 第一轮：操作员连接、传一个文件、断开。
	conn1, err := relay.Dial(ctx, relaySrv.Addr(), token, auth)
	if err != nil {
		t.Fatalf("第一轮 viewer 连接失败: %v", err)
	}
	viewerPush(t, conn1, "first.bin", []byte("first-payload"), 7)
	mustWriteMsg(t, conn1, mustJSON(map[string]any{"t": "done"}))
	waitReceived(t, &mu, received, token, 1)
	_ = conn1.Close() // 模拟操作员文件 WS 断开（旧实现会让接收端随之死亡）

	// 第二轮：同一个接收端必须仍能配对新的操作员连接并收到第二个文件。
	conn2, err := relay.Dial(ctx, relaySrv.Addr(), token, auth)
	if err != nil {
		t.Fatalf("第二轮 viewer 连接失败（接收端未复活）: %v", err)
	}
	defer conn2.Close()
	viewerPush(t, conn2, "second.bin", []byte("second-payload"), 7)
	mustWriteMsg(t, conn2, mustJSON(map[string]any{"t": "done"}))
	waitReceived(t, &mu, received, token, 2)

	mu.Lock()
	defer mu.Unlock()
	if len(received[token]) != 2 {
		t.Fatalf("应收到 2 个文件，实际 %d: %v", len(received[token]), received[token])
	}
	checkFile(t, received[token][0], "first-payload")
	checkFile(t, received[token][1], "second-payload")
}

// waitProgress 轮询等待某通道的接收进度达到「进行中且已收 ≥ minReceived 字节」。
func waitProgress(t *testing.T, token string, minReceived int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p := RecvSnapshot(token)
		if p.Active && p.FileReceived >= minReceived {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待接收进度超时: %+v", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestInboxDirIsolation 正向/反向 inbox 必须是两个独立目录。
func TestInboxDirIsolation(t *testing.T) {
	fwd := InboxDir("SID-file")
	rev := InboxDir("SID-opfile")
	if fwd == rev {
		t.Fatalf("正向/反向 inbox 不应相同: %s", fwd)
	}
	if !strings.HasPrefix(fwd, filepath.Join(os.TempDir(), "123go-inbox")) ||
		!strings.HasPrefix(rev, filepath.Join(os.TempDir(), "123go-inbox")) {
		t.Fatalf("inbox 应落在系统临时目录下: %s / %s", fwd, rev)
	}
}

// ---- viewer 侧协议辅助（与 web/remote.html 的 FileSender 等价，纯 Go 实现） ----

// viewerPush 模拟操作员：发 begin → put(分片) → （由调用方发 done）。
func viewerPush(t *testing.T, conn net.Conn, name string, data []byte, chunk int) {
	t.Helper()
	mustWriteMsg(t, conn, mustJSON(map[string]any{"t": "begin"}))
	mustWriteMsg(t, conn, mustJSON(map[string]any{
		"t":    "put",
		"path": name,
		"size": int64(len(data)),
	}))
	for off := 0; off < len(data); off += chunk {
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		mustWriteMsg(t, conn, data[off:end])
	}
}

func mustWriteMsg(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	if err := writeMsg(conn, payload); err != nil {
		t.Fatalf("写入消息失败: %v", err)
	}
}

func waitReceived(t *testing.T, mu *sync.Mutex, m map[string][]string, token string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		got := len(m[token])
		mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待接收超时：token=%s 收到 %d，期望 %d", token, got, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func checkFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取落盘文件失败 %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("落盘文件内容不符：期望 %q 实际 %q", want, string(got))
	}
}

// TestServeFileWSBridge 端到端复现「生产真实路径」：
//
//	浏览器(gorilla WS 客户端) --WS--> 桌面端 ServeFileWS 桥 --hbbr 中继--> HostFile 接收端
//
// 这是现有其它文件测试没覆盖的一条路径：其它测试直接用 relay.Dial 当发送端，
// 跳过了 ServeFileWS 这一层。本测试专门验证「WS 桥是否正确把浏览器帧透传到中继、
// 又把中继回执(pu-ack)透传回浏览器」，以及两端 token 是否一致。
func TestServeFileWSBridge(t *testing.T) {
	const auth = "test-secret"
	relaySrv, err := relay.NewAuth("127.0.0.1:0", auth)
	if err != nil {
		t.Fatalf("启动 hbbr 中继失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = relaySrv.Serve(ctx) }()

	const token = "RD-WSBRIDGE-file"
	_ = os.RemoveAll(InboxDir(token))
	var mu sync.Mutex
	received := map[string][]string{}
	go func() {
		_ = HostFile(ctx, relaySrv.Addr(), token, auth, func(paths []string) {
			mu.Lock()
			received[token] = append(received[token], paths...)
			mu.Unlock()
		})
	}()

	// 桌面端桥：把 WS 与中继文件子通道互转（与 app.serveFileViewer 完全一致）。
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, e := up.Upgrade(w, r, nil)
		if e != nil {
			return
		}
		_ = ServeFileWS(ctx, conn, relaySrv.Addr(), token, auth)
	}))
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("浏览器连桥失败: %v", err)
	}
	defer c.Close()
	c.SetWriteDeadline(time.Now().Add(10 * time.Second))

	// 与 web/remote.html FileSender.pack 完全等价：控制消息=JSON、文件数据=原始字节，
	// 每条消息 = u32 长度前缀 + 负载，且以 BinaryMessage 下发（桥只转发 BinaryMessage）。
	pack := func(o any) {
		t.Helper()
		var payload []byte
		switch v := o.(type) {
		case []byte:
			payload = v
		default:
			payload, _ = json.Marshal(v)
		}
		buf := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint32(buf[:4], uint32(len(payload)))
		copy(buf[4:], payload)
		if err := c.WriteMessage(websocket.BinaryMessage, buf); err != nil {
			t.Fatalf("浏览器发送帧失败: %v", err)
		}
	}
	payload := bytes.Repeat([]byte{0x5A}, 32*1024) // 32KB，多分片
	pack(map[string]any{"t": "begin"})
	pack(map[string]any{"t": "put", "path": "via-ws.bin", "size": int64(len(payload))})
	const chunk = 7 * 1024
	for off := 0; off < len(payload); off += chunk {
		end := off + chunk
		if end > len(payload) {
			end = len(payload)
		}
		pack(payload[off:end])
	}
	pack(map[string]any{"t": "done"})
	// 收尾回执：浏览器侧还要等 put-ack（验证桥把中继回执透传回浏览器）。
	ackCh := make(chan struct{}, 1)
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	go func() {
		for {
			_, data, e := c.ReadMessage()
			if e != nil {
				return
			}
			// 与 web/remote.html FileSender.unpack 完全等价：回程帧也必须带
			// u32 长度头（桥若剥头直传裸负载，前端会把负载首 4 字节当成长度，
			// RangeError 后 ack 帧被静默吞掉 → 发送端永远「等待接收方确认」）。
			if len(data) < 4 {
				continue
			}
			n := binary.BigEndian.Uint32(data[:4])
			if int(n) != len(data)-4 {
				continue // 帧头与负载长度不符：正是前端 unpack 会炸的形状
			}
			var m struct {
				T string `json:"t"`
			}
			if json.Unmarshal(data[4:4+n], &m) == nil && m.T == "put-ack" {
				select {
				case ackCh <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	// 接收端必须落盘
	waitReceived(t, &mu, received, token, 1)
	mu.Lock()
	path := received[token][0]
	mu.Unlock()
	checkFile(t, path, string(payload))

	// 桥必须把 host 的 put-ack 透传回浏览器（否则前端 _waitAck 会永久挂起 → “一直上传”）
	select {
	case <-ackCh:
	case <-time.After(5 * time.Second):
		t.Fatal("桥未把 put-ack 透传回浏览器（前端会卡在等待回执）")
	}
}
