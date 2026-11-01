// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package clientdb

import (
	"database/sql"
	"time"
)

// ConnSession SSH/SFTP 连接会话（书签，可增删改查）。
// Password/PrivateKey/ProxyPass 在数据库中为密文，经本包读出后即为明文。
type ConnSession struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	AuthType   string `json:"auth_type"` // password | key
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	ProxyType  string `json:"proxy_type"` // none | socks5 | http | https
	ProxyAddr  string `json:"proxy_addr"`
	ProxyUser  string `json:"proxy_user"`
	ProxyPass  string `json:"proxy_pass"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
	// LockedFields 记录本次读取时解密失败的字段（如数据库来自其他机器/用户），
	// 仅供展示提示，不写库。
	LockedFields []string `json:"locked_fields,omitempty"`
}

// UpsertConn 新增或更新（按 name 唯一）一条连接会话。返回最终记录（凭据为明文）。
func (db *DB) UpsertConn(s *ConnSession) (*ConnSession, error) {
	if s.Name == "" {
		return nil, sql.ErrNoRows
	}
	if s.Port == 0 {
		s.Port = 22
	}
	if s.AuthType == "" {
		s.AuthType = "password"
	}
	if s.ProxyType == "" {
		s.ProxyType = "none"
	}
	// 凭据列加密后入库（已加密值幂等跳过；空值保持空）
	pw, pk, pp := db.sealSecret(s.Password), db.sealSecret(s.PrivateKey), db.sealSecret(s.ProxyPass)
	now := time.Now().UnixMilli()
	var existingID string
	err := db.sql.QueryRow("SELECT id FROM conn_sessions WHERE name = ?", s.Name).Scan(&existingID)
	if err == sql.ErrNoRows {
		s.ID = newID()
		s.CreatedAt = now
		s.UpdatedAt = now
		_, e := db.sql.Exec(
			`INSERT INTO conn_sessions (id,name,host,port,user,auth_type,password,private_key,proxy_type,proxy_addr,proxy_user,proxy_pass,created_at,updated_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			s.ID, s.Name, s.Host, s.Port, s.User, s.AuthType, pw, pk, s.ProxyType, s.ProxyAddr, s.ProxyUser, pp, s.CreatedAt, s.UpdatedAt)
		return s, e
	}
	if err != nil {
		return nil, err
	}
	s.ID = existingID
	s.UpdatedAt = now
	if s.CreatedAt == 0 {
		_ = db.sql.QueryRow("SELECT created_at FROM conn_sessions WHERE id = ?", s.ID).Scan(&s.CreatedAt)
	}
	_, e := db.sql.Exec(
		`UPDATE conn_sessions SET host=?,port=?,user=?,auth_type=?,password=?,private_key=?,proxy_type=?,proxy_addr=?,proxy_user=?,proxy_pass=?,updated_at=? WHERE id=?`,
		s.Host, s.Port, s.User, s.AuthType, pw, pk, s.ProxyType, s.ProxyAddr, s.ProxyUser, pp, s.UpdatedAt, s.ID)
	return s, e
}

// scanConn 扫描一行并解密凭据。
func (db *DB) scanConn(scan func(...any) error) (ConnSession, error) {
	var s ConnSession
	var locked []string
	if err := scan(&s.ID, &s.Name, &s.Host, &s.Port, &s.User, &s.AuthType, &s.Password, &s.PrivateKey,
		&s.ProxyType, &s.ProxyAddr, &s.ProxyUser, &s.ProxyPass, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return s, err
	}
	s.Password = db.openSecret(s.Password, "连接密码", &locked)
	s.PrivateKey = db.openSecret(s.PrivateKey, "连接私钥", &locked)
	s.ProxyPass = db.openSecret(s.ProxyPass, "代理密码", &locked)
	s.LockedFields = locked
	return s, nil
}

// ListConns 列出全部连接会话（按名称排序），凭据已解密为明文。
func (db *DB) ListConns() ([]ConnSession, error) {
	rows, err := db.sql.Query("SELECT id,name,host,port,user,auth_type,password,private_key,proxy_type,proxy_addr,proxy_user,proxy_pass,created_at,updated_at FROM conn_sessions ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConnSession{}
	for rows.Next() {
		s, serr := db.scanConn(rows.Scan)
		if serr != nil {
			return nil, serr
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetConn 按 ID 或名称查询一条连接会话（凭据已解密为明文）。
func (db *DB) GetConn(key string) (*ConnSession, error) {
	row := db.sql.QueryRow(
		"SELECT id,name,host,port,user,auth_type,password,private_key,proxy_type,proxy_addr,proxy_user,proxy_pass,created_at,updated_at FROM conn_sessions WHERE id=? OR name=?",
		key, key)
	s, err := db.scanConn(row.Scan)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteConn 按 ID 或名称删除一条连接会话。
func (db *DB) DeleteConn(key string) error {
	_, err := db.sql.Exec("DELETE FROM conn_sessions WHERE id=? OR name=?", key, key)
	return err
}
