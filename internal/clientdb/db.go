// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package clientdb 提供 123go 客户端的本地持久化（纯 Go SQLite，零 CGO）。
// 存储三类数据：
//   - conn_sessions：SSH/SFTP 连接会话（书签，支持增删改查）
//   - remote_sessions：远程协助会话（书签）
//   - audit_logs：运维审计日志（本地审计）
//
// 采用 modernc.org/sqlite（纯 Go 实现，无需 cgo，可跨平台交叉编译）。
//
// 凭据加密：password / private_key / proxy_pass 三列以 internal/secret 的
// AES-256-GCM 封套加密后落盘（UseSealer 注入），读出来自动解密回明文，
// 调用方（连接逻辑）拿到的始终是明文。
package clientdb

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"open123go/internal/config"
	"open123go/internal/secret"
)

// DB 本地数据库句柄。
type DB struct {
	sql    *sql.DB // 重命名为 sqlDB 以避免与包名冲突
	path   string
	sealer *secret.Sealer // 凭据加密器；nil 表示未启用（明文直通）

	legacyImported int // 本次启动从 config.json 迁入（并已从配置中清除）的书签数
}

// Open 打开（或创建）本地 SQLite 数据库。库文件默认位于 ~/.123go/123go.db。
func Open(path string) (*DB, error) {
	wasDefault := false
	if path == "" {
		path = filepath.Join(config.Dir(), "123go.db")
		wasDefault = true
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// modernc.org/sqlite 注册驱动名 "sqlite"
	conn, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1) // SQLite 单写者，串行化即可避免锁竞争
	if err := conn.Ping(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	db := &DB{sql: conn, path: path}
	if err := db.migrate(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// 仅默认库在首次运行时把旧 config.json 的 profiles 一次性迁入 conn_sessions；
	// 自定义路径（如测试）不触发迁移，避免污染。
	if wasDefault {
		if n, err := db.importLegacyProfiles(); err == nil {
			db.legacyImported = n
		}
		// 迁移失败不应阻塞启动，仅记录
	}
	return db, nil
}

// LegacyImported 返回本次启动从 config.json 迁入本地库的书签数量；
// 大于 0 时调用方应清除 config.json 中的旧 profiles 副本（避免明文/陈旧凭据残留）。
func (db *DB) LegacyImported() int { return db.legacyImported }

// Close 关闭数据库。
func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	return db.sql.Close()
}

// Path 返回数据库文件路径。
func (db *DB) Path() string { return db.path }

// UseSealer 注入凭据加密器，并把库里存量明文凭据一次性加密（幂等，可重复调用）。
// 在 app 启动时调用；未启用加密（s 为 nil 或不生效）时不做任何事。
func (db *DB) UseSealer(s *secret.Sealer) error {
	db.sealer = s
	if s == nil || !s.Enabled() {
		return nil
	}
	n, err := db.encryptExistingSecrets()
	if err != nil {
		return err
	}
	if n > 0 {
		log.Printf("[clientdb] 已将 %d 条存量连接凭据加密存储", n)
	}
	return nil
}

// Sealer 返回当前加密器（可能为 nil）。
func (db *DB) Sealer() *secret.Sealer { return db.sealer }

// encryptExistingSecrets 扫描 conn_sessions，把仍是明文的凭据列加密。
// 已加密的值原样跳过（Sealer.Seal 幂等），因此可安全重复执行。
func (db *DB) encryptExistingSecrets() (int, error) {
	rows, err := db.sql.Query("SELECT id, password, private_key, proxy_pass FROM conn_sessions")
	if err != nil {
		return 0, err
	}
	type row struct {
		id       string
		pw, pk   string
		proxyPwd string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.pw, &r.pk, &r.proxyPwd); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, r)
	}
	err = rows.Err()
	rows.Close() // SetMaxOpenConns(1)：必须先释放结果集，否则后续 UPDATE 会阻塞
	if err != nil {
		return 0, err
	}

	changed := 0
	for _, r := range all {
		pw, pk, pp := db.sealSecret(r.pw), db.sealSecret(r.pk), db.sealSecret(r.proxyPwd)
		if pw == r.pw && pk == r.pk && pp == r.proxyPwd {
			continue
		}
		if _, err := db.sql.Exec(
			"UPDATE conn_sessions SET password=?, private_key=?, proxy_pass=? WHERE id=?",
			pw, pk, pp, r.id); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// sealSecret 加密待写入的凭据（已加密/空值原样返回）。
// 加密失败时按原值保存：宁可明文可用，也不让保存动作失败丢数据（会记录日志）。
func (db *DB) sealSecret(v string) string {
	if v == "" || db.sealer == nil {
		return v
	}
	out, err := db.sealer.Seal(v)
	if err != nil {
		log.Printf("[clientdb] 凭据加密失败，将按原值保存: %v", err)
		return v
	}
	return out
}

// openSecret 解密读出的凭据。解密失败时保留密文并登记到 locked
// （不静默清空，避免用户看到空密码后误保存导致真丢数据），
// 由上层提示「密码存在但无法解密」。
func (db *DB) openSecret(v, field string, locked *[]string) string {
	if v == "" {
		return v
	}
	out, err := db.sealer.Open(v) // nil sealer：明文直通；密文则报错
	if err != nil {
		log.Printf("[clientdb] %s 解密失败: %v", field, err)
		if locked != nil {
			*locked = append(*locked, field)
		}
		return v
	}
	return out
}

// migrate 创建数据表（幂等）。
func (db *DB) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS conn_sessions (
  id          TEXT PRIMARY KEY,
  name        TEXT UNIQUE NOT NULL,
  host        TEXT NOT NULL DEFAULT '',
  port        INTEGER NOT NULL DEFAULT 22,
  user        TEXT NOT NULL DEFAULT 'root',
  auth_type   TEXT NOT NULL DEFAULT 'password',
  password    TEXT NOT NULL DEFAULT '',
  private_key TEXT NOT NULL DEFAULT '',
  proxy_type  TEXT NOT NULL DEFAULT 'none',
  proxy_addr  TEXT NOT NULL DEFAULT '',
  proxy_user  TEXT NOT NULL DEFAULT '',
  proxy_pass  TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS remote_sessions (
  id           TEXT PRIMARY KEY,
  name         TEXT UNIQUE NOT NULL,
  relay_url    TEXT NOT NULL DEFAULT '',
  role         TEXT NOT NULL DEFAULT 'host',
  code         TEXT NOT NULL DEFAULT '',
  machine_code TEXT NOT NULL DEFAULT '',
  session_id   TEXT NOT NULL DEFAULT '',
  mode         TEXT NOT NULL DEFAULT 'temp',
  note         TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS audit_logs (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  ts      INTEGER NOT NULL,
  type    TEXT NOT NULL,
  target  TEXT NOT NULL DEFAULT '',
  detail  TEXT NOT NULL DEFAULT '',
  result  TEXT NOT NULL DEFAULT 'ok',
  session TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit_logs(ts);
CREATE INDEX IF NOT EXISTS idx_audit_type ON audit_logs(type);
`
	if _, err := db.sql.Exec(schema); err != nil {
		return err
	}
	// 旧库没有 machine_code/session_id 列：PRAGMA 探测后再 ALTER 补列，
	// 否则既有书签在新连接模型下取不到这两个字段（连接定位已改为机器码 + 会话 ID）。
	if err := db.addRemoteSessionColumns(); err != nil {
		return err
	}
	return nil
}

// addRemoteSessionColumns 为新连接模型所需的列做向后兼容迁移。
func (db *DB) addRemoteSessionColumns() error {
	have := map[string]bool{}
	rows, err := db.sql.Query("PRAGMA table_info(remote_sessions)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt, pk interface{}
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	for _, c := range []string{"machine_code", "session_id", "mode"} {
		if have[c] {
			continue
		}
		if _, err := db.sql.Exec("ALTER TABLE remote_sessions ADD COLUMN " + c + " TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return nil
}

// importLegacyProfiles 把旧版 config.json 的 profiles 一次性导入 conn_sessions，
// 返回成功导入的条数。仅在 conn_sessions 为空时执行，避免重复导入（也避免
// 复活用户已删除的书签）；凭据经 UpsertConn 加密后落库。
func (db *DB) importLegacyProfiles() (int, error) {
	var cnt int
	if err := db.sql.QueryRow("SELECT COUNT(*) FROM conn_sessions").Scan(&cnt); err != nil || cnt > 0 {
		return 0, nil // 已存在数据或查询失败，跳过
	}
	raw, err := os.ReadFile(config.Path())
	if err != nil {
		return 0, nil // 没有旧配置文件，正常
	}
	var legacy struct {
		Profiles []config.Profile `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return 0, nil
	}
	now := time.Now().UnixMilli()
	imported := 0
	for _, p := range legacy.Profiles {
		if p.Name == "" {
			continue
		}
		// 旧配置里的凭据可能已是密文（config.Save 会加密）也可能还是明文；
		// UpsertConn 的加密是幂等的，两条路径都正确。
		if _, err := db.UpsertConn(&ConnSession{
			Name:       p.Name,
			Host:       p.Host,
			Port:       p.Port,
			User:       p.User,
			AuthType:   p.AuthType,
			Password:   p.Password,
			PrivateKey: p.PrivateKey,
			ProxyType:  p.ProxyType,
			ProxyAddr:  p.ProxyAddr,
			ProxyUser:  p.ProxyUser,
			ProxyPass:  p.ProxyPass,
			CreatedAt:  now,
			UpdatedAt:  now,
		}); err != nil {
			continue
		}
		imported++
	}
	return imported, nil
}

// newID 生成 16 字节十六进制随机 ID。
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
