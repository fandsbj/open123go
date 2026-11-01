// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package clientdb

import (
	"database/sql"
	"time"
)

// RemoteSession 远程协助会话（书签）。role=host 表示受助机（被控），viewer 表示操作员（控制端）。
//
// 连接定位从单一「会话码」升级为「机器码 + 会话 ID」：机器码是受助机稳定身份，
// 会话 ID 每次协助临时生成。Code 字段保留以兼容旧书签（旧书签只有 code，
// 新连接模型下操作员需重新填写会话 ID）。
//
// Mode 区分会话 ID 的有效期，用于「远程会话管理」列表的展示策略：
//   - temp    : 临时会话（默认），会话 ID 用后作废，列表中明文展示；
//   - longterm: 长期密码（固定会话），会话 ID 长期有效、可复用，
//               在「远程会话管理」列表中默认打码隐藏，避免凭据在屏幕上裸奔。
type RemoteSession struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RelayURL    string `json:"relay_url"`
	Role        string `json:"role"` // host | viewer
	Code        string `json:"code"`
	MachineCode string `json:"machine_code"`
	SessionID   string `json:"session_id"`
	Mode        string `json:"mode"` // temp | longterm
	Note        string `json:"note"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

const (
	// RemoteModeTemp 临时会话：会话 ID 用后作废，列表明文展示。
	RemoteModeTemp = "temp"
	// RemoteModeLongTerm 长期密码（固定会话）：会话 ID 长期有效、可复用，列表打码隐藏。
	RemoteModeLongTerm = "longterm"
)

// UpsertRemote 新增或更新（按 name 唯一）一条远程协助会话。
func (db *DB) UpsertRemote(s *RemoteSession) (*RemoteSession, error) {
	if s.Name == "" {
		return nil, sql.ErrNoRows
	}
	if s.Role == "" {
		s.Role = "host"
	}
	if s.Mode == "" {
		s.Mode = RemoteModeTemp
	}
	now := time.Now().UnixMilli()
	var existingID string
	err := db.sql.QueryRow("SELECT id FROM remote_sessions WHERE name = ?", s.Name).Scan(&existingID)
	if err == sql.ErrNoRows {
		s.ID = newID()
		s.CreatedAt = now
		s.UpdatedAt = now
		_, e := db.sql.Exec(
			`INSERT INTO remote_sessions (id,name,relay_url,role,code,machine_code,session_id,mode,note,created_at,updated_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			s.ID, s.Name, s.RelayURL, s.Role, s.Code, s.MachineCode, s.SessionID, s.Mode, s.Note, s.CreatedAt, s.UpdatedAt)
		return s, e
	}
	if err != nil {
		return nil, err
	}
	s.ID = existingID
	s.UpdatedAt = now
	if s.CreatedAt == 0 {
		_ = db.sql.QueryRow("SELECT created_at FROM remote_sessions WHERE id = ?", s.ID).Scan(&s.CreatedAt)
	}
	_, e := db.sql.Exec(
		`UPDATE remote_sessions SET relay_url=?,role=?,code=?,machine_code=?,session_id=?,mode=?,note=?,updated_at=? WHERE id=?`,
		s.RelayURL, s.Role, s.Code, s.MachineCode, s.SessionID, s.Mode, s.Note, s.UpdatedAt, s.ID)
	return s, e
}

// ListRemotes 列出全部远程协助会话（按名称排序）。
func (db *DB) ListRemotes() ([]RemoteSession, error) {
	rows, err := db.sql.Query("SELECT id,name,relay_url,role,code,machine_code,session_id,mode,note,created_at,updated_at FROM remote_sessions ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RemoteSession{}
	for rows.Next() {
		var s RemoteSession
		if err := rows.Scan(&s.ID, &s.Name, &s.RelayURL, &s.Role, &s.Code, &s.MachineCode, &s.SessionID, &s.Mode, &s.Note, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetRemote 按 ID 或名称查询一条远程协助会话。
func (db *DB) GetRemote(key string) (*RemoteSession, error) {
	s := &RemoteSession{}
	err := db.sql.QueryRow(
		"SELECT id,name,relay_url,role,code,machine_code,session_id,mode,note,created_at,updated_at FROM remote_sessions WHERE id=? OR name=?",
		key, key).Scan(&s.ID, &s.Name, &s.RelayURL, &s.Role, &s.Code, &s.MachineCode, &s.SessionID, &s.Mode, &s.Note, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// DeleteRemote 按 ID 或名称删除一条远程协助会话。
func (db *DB) DeleteRemote(key string) error {
	_, err := db.sql.Exec("DELETE FROM remote_sessions WHERE id=? OR name=?", key, key)
	return err
}
