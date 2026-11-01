// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package clientdb

import (
	"database/sql"
	"time"
)

// AuditEntry 一条运维审计日志。
type AuditEntry struct {
	ID      int64  `json:"id"`
	TS      int64  `json:"ts"`      // 毫秒时间戳
	Type    string `json:"type"`    // connect/disconnect/upload/download/delete/mkdir/remote_host/remote_join/...
	Target  string `json:"target"`  // 目标（主机/路径/会话名）
	Detail  string `json:"detail"`  // 详细描述
	Result  string `json:"result"`  // ok | error
	Session string `json:"session"` // 相关连接会话名/id
}

// Audit 写入一条审计日志（尽力而为，失败不致命）。
func (db *DB) Audit(atype, target, detail, result, session string) error {
	if result == "" {
		result = "ok"
	}
	_, err := db.sql.Exec(
		"INSERT INTO audit_logs (ts,type,target,detail,result,session) VALUES (?,?,?,?,?,?)",
		time.Now().UnixMilli(), atype, target, detail, result, session)
	return err
}

// AuditList 查询审计日志。limit<=0 时默认 200 条；type 非空时按类型过滤。
func (db *DB) AuditList(limit int, atype string) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if atype != "" {
		rows, err = db.sql.Query(
			"SELECT id,ts,type,target,detail,result,session FROM audit_logs WHERE type=? ORDER BY ts DESC LIMIT ?",
			atype, limit)
	} else {
		rows, err = db.sql.Query(
			"SELECT id,ts,type,target,detail,result,session FROM audit_logs ORDER BY ts DESC LIMIT ?",
			limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Type, &e.Target, &e.Detail, &e.Result, &e.Session); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AuditPurge 清空审计日志（用于本地维护）。
func (db *DB) AuditPurge() error {
	_, err := db.sql.Exec("DELETE FROM audit_logs")
	return err
}
