// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"

	"open123go/internal/sshx"
)

// wsUpgrader WebSocket 升级器（仅本机回环访问）。
var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	CheckOrigin: func(r *http.Request) bool {
		// UI 由本地 WebView 承载，放行本机来源
		return true
	},
}

// wsControlMsg 前端发送的文本帧控制消息（JSON）。
type wsControlMsg struct {
	Type string `json:"type"` // resize
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// handleTerm GET /api/term?session=<id>
// 协议约定：
//   - 二进制帧：键盘输入 / 终端输出（字节透传）
//   - 文本帧：JSON 控制消息（如 {"type":"resize","cols":120,"rows":32}）
//
// 读取侧唯一入口是 wsReader（避免并发读同一 WebSocket 的竞争）；
// 前端断开 → wsReader 返回错误 → Shell 退出 → 输出管道关闭 → 处理器返回。
func (a *App) handleTerm(w http.ResponseWriter, r *http.Request) {
	sessID := r.URL.Query().Get("session")
	sess, err := a.mgr.Get(sessID)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}

	ws, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	winCh := make(chan sshx.WindowSize, 8)
	defer safeClose(winCh)

	// stdin 适配器：WebSocket 二进制帧 → Shell stdin；文本帧 → 窗口尺寸控制
	stdin := newWSReader(ws, winCh)

	pr, pw := io.Pipe()
	defer pw.Close()

	// Shell 输出 → WebSocket 二进制帧
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Shell 结束即视为终端会话结束（wsReader 断开时必然触发）
	if err := sess.Shell(winCh, stdin, pw); err != nil {
		log.Printf("[term] 会话 %s 结束: %v", sessID, err)
	}
}

// safeClose 幂等关闭通道。
func safeClose[T any](ch chan T) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// wsReader 将 WebSocket 读侧适配为 io.Reader（供 Shell stdin 消费）。
type wsReader struct {
	ws    *websocket.Conn
	winCh chan<- sshx.WindowSize
	buf   []byte
}

// newWSReader 创建 stdin 适配器。
func newWSReader(ws *websocket.Conn, winCh chan<- sshx.WindowSize) *wsReader {
	return &wsReader{ws: ws, winCh: winCh}
}

func (r *wsReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		mt, data, err := r.ws.ReadMessage()
		if err != nil {
			return 0, err
		}
		switch mt {
		case websocket.BinaryMessage:
			r.buf = data
		case websocket.TextMessage:
			var msg wsControlMsg
			if json.Unmarshal(data, &msg) == nil && msg.Type == "resize" {
				select {
				case r.winCh <- sshx.WindowSize{Cols: msg.Cols, Rows: msg.Rows}:
				default:
				}
			}
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}
