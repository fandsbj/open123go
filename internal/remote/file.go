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
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"open123go/internal/rdcli/relay"
	"github.com/gorilla/websocket"
)

// 文件传输协议（host↔viewer 经中继的流）：每条消息 = u32 长度 + 负载。
// 控制消息为 JSON；文件数据为原始字节（按分片逐帧发送）。
//
// 设计原则（跨平台“万全之策”）：彻底移除“列远端目录”——列目录在跨网络、跨权限、
// 跨桌面环境下极不稳，是用户反复踩坑的根因。改为纯“推送”模型：
//   - 发送方在本地挑文件 → 经中继把字节流推到接收方；
//   - 接收方把文件落到本机临时目录 os.TempDir()/123go-inbox/<会话ID>（程序一定有权限读写）；
//   - 一批收完后把落盘路径写入系统剪贴板（剪切语义），接收方在任意有权限目录 Ctrl+V 即粘贴；
//   - 同时提供“打开接收目录 / 清理”，作为剪贴板不受支持平台（如 macOS）的兜底。

const (
	maxControlMsg = 16 * 1024 * 1024  // 控制消息上限，防滥用
	maxFileBytes  = 2 * 1024 * 1024 * 1024
)

// InboxDir 返回某条文件子通道（token 形如 <会话ID>-file 或 <会话ID>-opfile）的接收文件
// 落盘目录：os.TempDir()/123go-inbox/<token>。token 不含路径分隔符，可直接作子目录名，
// 且正向(-file)/反向(-opfile)天然分目录，互不串台。
// 目录落在系统临时目录下且带 123go-inbox 前缀，程序对该目录天然有读写权限，
// 也不可能因路径穿越波及用户其它目录。
func InboxDir(token string) string {
	return filepath.Join(os.TempDir(), "123go-inbox", token)
}

// ---- 接收进度跟踪（前端“收到的文件”面板轮询展示，进行中的传输不再黑箱） ----

// RecvProgress 某条文件子通道当前接收进度的快照。
type RecvProgress struct {
	Active       bool   `json:"active"`               // 是否正在接收（有未完成的 put）
	FileName     string `json:"file,omitempty"`       // 当前正在接收的文件名
	FileSize     int64  `json:"size,omitempty"`       // 当前文件总字节数
	FileReceived int64  `json:"received"`             // 当前文件已收字节数
	FilesDone    int    `json:"files_done"`           // 本批次已完成文件数
	LastErr      string `json:"last_error,omitempty"` // 最近一次接收失败原因（空=无）
	// 最近一批接收文件「写入系统剪贴板」的真实结果（由上层 onReceived 回填）。
	// 前端据此动态提示，取代早期写死的「已自动放入剪贴板」静态文案——
	// 剪贴板写入可能因被占用/无工具而失败，静态承诺会误导用户。
	ClipOK  bool   `json:"clip_ok"`           // true=已成功放入剪贴板
	ClipMsg string `json:"clip_msg,omitempty"` // 失败原因（空=成功或未尝试）
}

var (
	recvProgMu sync.Mutex
	recvProg   = map[string]*RecvProgress{}
)

func recvProgBegin(token, name string, size int64) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	p := recvProg[token]
	if p == nil {
		p = &RecvProgress{}
		recvProg[token] = p
	}
	p.Active = true
	p.FileName = name
	p.FileSize = size
	p.FileReceived = 0
}

func recvProgAdd(token string, n int64) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	if p := recvProg[token]; p != nil {
		p.FileReceived += n
	}
}

func recvProgFileDone(token string) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	if p := recvProg[token]; p != nil {
		p.Active = false
		p.FileName = ""
		p.FileSize = 0
		p.FileReceived = 0
		p.FilesDone++
	}
}

func recvProgFail(token, msg string) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	if p := recvProg[token]; p != nil {
		p.Active = false
		p.LastErr = msg
	}
}

func recvProgClear(token string) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	delete(recvProg, token)
}

// SetClipboardStatus 记录一批接收文件写入系统剪贴板的结果（上层 onReceived 回填），
// 经 RecvSnapshot → /api/remote/file/inbox 暴露给前端做真实提示。
func SetClipboardStatus(token string, ok bool, failMsg string) {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	p := recvProg[token]
	if p == nil {
		// 批次条目可能在会话空闲期被清理过：为回填剪贴板结果重建一个。
		p = &RecvProgress{}
		recvProg[token] = p
	}
	p.ClipOK = ok
	if ok {
		p.ClipMsg = ""
	} else {
		p.ClipMsg = failMsg
	}
}

// RecvSnapshot 返回某条文件子通道的接收进度快照（无记录时为零值）。
func RecvSnapshot(token string) RecvProgress {
	recvProgMu.Lock()
	defer recvProgMu.Unlock()
	if p := recvProg[token]; p != nil {
		return *p
	}
	return RecvProgress{}
}

// HostFile 接收端：在 fileToken 中继子通道上接收对端经中继推来的文件，写入本机临时 inbox。
// 不再提供任何远端目录列举。每收到一批（对端发 done 或连接断开）调用 onReceived
// 把落盘路径交给上层——上层据此写入系统剪贴板（剪切）并提示用户“在任意目录 Ctrl+V 粘贴”。
//
// 接收端是“常驻服务端”：只要 ctx 未取消就持续重拨中继并等待操作员文件通道（浏览器桥）
// 接入。之所以必须重拨——hbbr 中继的两端点任一方断开，pump 会立刻关掉另一端；若接收端
// 在操作员上一次上传结束（或临时断开）后随中继一起死掉且不复活，下一次上传就会因配对不上
// 而永远等不到 put-ack，前端表现为“一直正在上传、对方收不到”。重拨模型让接收端始终在线。
//
// relayAddr 为 hbbr 中继地址（host:port），与屏幕/对话通道共用同一台中继；
// auth 为鉴权凭据（账户 JWT / 设备凭据 / 共享口令），与屏幕通道一致地经同一 AuthFunc 校验，
// 为空时由中继端 AuthFunc 决定是否放行（零配置部署可空）。
func HostFile(ctx context.Context, relayAddr, fileToken, auth string, onReceived func(paths []string)) error {
	inbox := InboxDir(fileToken)
	if err := os.MkdirAll(inbox, 0o755); err != nil {
		return fmt.Errorf("创建接收目录失败: %w", err)
	}
	// 会话结束后清掉进度条目，避免前端面板残留“接收中”的假象。
	defer recvProgClear(fileToken)

	const backoff = 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		rc, err := relay.Dial(ctx, relayAddr, fileToken, auth)
		if err != nil {
			// 中继暂不可达：退避后重试（除非会话已结束）。
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
				continue
			}
		}
		// 单轮连接的生命周期：收到一批文件、或操作员断开。结束后关闭连接回到外层重拨。
		if err := hostFileConn(ctx, rc, fileToken, inbox, onReceived); err != nil && ctx.Err() == nil {
			log.Printf("[remote] 文件接收端 %s 本轮中断: %v（将重拨等待下一次上传）", fileToken, err)
		}
		rc.Close()
	}
}

// hostFileConn 处理一次配对成功的文件子通道连接：循环读控制/数据帧，直到对端断开或 ctx 取消。
func hostFileConn(ctx context.Context, rc net.Conn, fileToken, inbox string, onReceived func(paths []string)) error {
	var batch []string
	flush := func() {
		if len(batch) > 0 && onReceived != nil {
			onReceived(batch)
		}
		batch = nil
	}
	defer flush()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		buf, ok := readMsg(rc)
		if !ok {
			return nil
		}
		var cmd struct {
			T    string      `json:"t"`
			Path string      `json:"path"`
			Size json.Number `json:"size"`
		}
		dec := json.NewDecoder(bytes.NewReader(buf))
		dec.UseNumber()
		if err := dec.Decode(&cmd); err != nil {
			// 控制消息解析失败：多半是协议错位读到了文件数据分片，
			// 无法恢复，跳过本帧（连接关闭/EOF 由 readMsg 把关）。
			continue
		}
		// size 缺省为 0：begin/done 等控制消息本就没有 size 字段，必须当成合法（0）
		// 而非“非法协议帧”丢弃——否则 done 被吞掉，整批文件永远收不到 onReceived。
		// put 才需要正整数 size，在那里再校验。
		var size int64
		if cmd.Size != "" {
			if v, e := cmd.Size.Int64(); e == nil {
				size = v
			} else if v, e2 := strconv.ParseInt(cmd.Size.String(), 10, 64); e2 == nil {
				// 兜底：前端万一把 size 当字符串下发（"11"）也能收。
				size = v
			} else {
				size = 0
			}
		}
		switch cmd.T {
		case "begin":
			// 新的一批开始：清空上一批残留（若对端没发 done 就断了，flush 已在上轮处理）。
			batch = nil
		case "put":
			recvProgBegin(fileToken, cmd.Path, size)
			dst, err := recvFile(rc, inbox, cmd.Path, size, func(n int64) {
				recvProgAdd(fileToken, n)
			})
			if err != nil {
				recvProgFail(fileToken, err.Error())
				writeMsg(rc, mustJSON(map[string]string{"t": "error", "msg": err.Error()}))
				continue
			}
			batch = append(batch, dst)
			recvProgFileDone(fileToken)
			writeMsg(rc, mustJSON(map[string]string{"t": "put-ack", "path": dst}))
		case "done":
			// 先回权威完成回执再做收尾（写剪贴板可能被其它进程占用而拖慢），
			// 别让发送端对着已传完的文件干等 ack。
			writeMsg(rc, mustJSON(map[string]string{"t": "done-ack"}))
			// 整批落盘完成。done-ack 作为发送方判定“传输成功”的唯一依据。
			// 发送端旧逻辑仅凭单文件 put-ack 的 30s 硬超时判定成败，
			// 在接收端慢盘写盘超过 30s 时会误报“对方未确认超时”，而文件其实已传完。
			flush()
		case "verify":
			// 发送端 done-ack 回执超时后的补核实：链路抖动会丢回执，但文件可能
			// 已完整落盘。逐个核对 inbox 中文件是否存在且大小一致，回 missing
			// 列表；空列表 = 全部收到。避免让用户对着已传完的文件重传。
			var vf struct {
				Files []struct {
					Path string `json:"path"`
					Size int64  `json:"size"`
				} `json:"files"`
			}
			_ = json.Unmarshal(buf, &vf)
			missing := []string{}
			for _, f := range vf.Files {
				name := filepath.Base(f.Path)
				p := filepath.Join(inbox, name)
				st, err := os.Stat(p)
				if err != nil || st.Size() != f.Size {
					missing = append(missing, name)
				}
			}
			writeMsg(rc, mustJSON(map[string]any{"t": "verify-ack", "missing": missing}))
		}
	}
}

// recvFile 从 rc 按分片帧循环读取 size 字节，落到 inbox/<base(name)>。
// 仅取文件名（防 ../ 穿越），即使对端给绝对路径也只取其 basename。
// onProg 每 收到并写盘一个分片 回调一次（字节数），可为 nil。
func recvFile(rc net.Conn, inbox, name string, size int64, onProg func(int64)) (string, error) {
	if size < 0 || size > maxFileBytes {
		return "", fmt.Errorf("文件大小异常: %d", size)
	}
	base := filepath.Base(name)
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("非法文件名: %q", name)
	}
	// 同名文件追加序号，避免后发的把先发的覆盖掉。
	dst := filepath.Join(inbox, base)
	if _, err := os.Stat(dst); err == nil {
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		for i := 1; ; i++ {
			cand := filepath.Join(inbox, fmt.Sprintf("%s(%d)%s", stem, i, ext))
			if _, err := os.Stat(cand); err != nil {
				dst = cand
				break
			}
		}
	}
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := streamInto(f, rc, size, onProg); err != nil {
		_ = os.Remove(dst)
		return "", err
	}
	return dst, nil
}

// streamInto 从中继按 u32 长度帧循环读取，直到写满 size 字节（支持分片上传）。
// onProg 每写盘一个分片回调一次（本次写入字节数），可为 nil。
func streamInto(w io.Writer, r net.Conn, size int64, onProg func(int64)) error {
	var written int64
	for written < size {
		buf, ok := readMsg(r)
		if !ok {
			return io.ErrUnexpectedEOF
		}
		n := int64(len(buf))
		rem := size - written
		if n > rem {
			buf = buf[:rem]
			n = rem
		}
		if _, err := w.Write(buf); err != nil {
			return err
		}
		written += n
		if onProg != nil {
			onProg(n)
		}
	}
	return nil
}

// ServeFileWS 浏览器侧桥接：把操作员/受助机浏览器 WS 与 hbbr 中继文件子通道互转（透传，不解析业务帧）。
// relayAddr 为 hbbr 中继地址（host:port），fileToken 为本次文件子通道令牌（<会话ID>-file / -opfile），
// auth 为鉴权凭据（与屏幕/对话通道同一份），由桌面端代浏览器向中继完成握手（浏览器侧无需也不会持有凭据）。
func ServeFileWS(ctx context.Context, ws *websocket.Conn, relayAddr, fileToken, auth string) error {
	rc, err := relay.Dial(ctx, relayAddr, fileToken, auth)
	if err != nil {
		return err
	}
	defer rc.Close()

	errc := make(chan error, 2)
	// 浏览器 -> 中继：前端发 JSON 控制/put 数据帧，直接转发；get 数据从中继 -> 浏览器
	go func() {
		for {
			mt, data, e := ws.ReadMessage()
			if e != nil {
				errc <- nil
				return
			}
			if mt != websocket.BinaryMessage {
				continue
			}
			if _, e := rc.Write(data); e != nil {
				errc <- e
				return
			}
		}
	}()
	go func() {
		for {
			buf, ok := readMsg(rc)
			if !ok {
				errc <- nil
				return
			}
			// 中继回程帧必须带 4 字节长度头转发：前端 web/remote.html 的
			// unpack(ev.data) 会先读 u32 长度再取负载（与 pack 对称）。曾把
			// readMsg 剥掉长度头后的裸负载直接转发，前端把负载首 4 字节
			// （如 `{"t`）当成长度 → RangeError → ack 帧被 catch 静默吞掉，
			// 发送端永远等不到 put-ack/done-ack/verify-ack（真机 2026-10-01：
			// 文件已 100% 落盘，操作员端却一直「等待接收方确认」）。
			frame := make([]byte, 4+len(buf))
			binary.BigEndian.PutUint32(frame[:4], uint32(len(buf)))
			copy(frame[4:], buf)
			if e := ws.WriteMessage(websocket.BinaryMessage, frame); e != nil {
				errc <- e
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil
	case e := <-errc:
		return e
	}
}

// ---- 协议辅助 ----

func readMsg(r net.Conn) ([]byte, bool) {
	var ln [4]byte
	if _, err := io.ReadFull(r, ln[:]); err != nil {
		return nil, false
	}
	n := binary.BigEndian.Uint32(ln[:])
	if n > maxControlMsg {
		return nil, false // 控制/数据帧上限，防滥用
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, false
	}
	return buf, true
}

func writeMsg(w net.Conn, data []byte) error {
	var ln [4]byte
	binary.BigEndian.PutUint32(ln[:], uint32(len(data)))
	if _, err := w.Write(ln[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
