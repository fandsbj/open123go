// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package clientdb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"open123go/internal/secret"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestConnSessionCRUD(t *testing.T) {
	db := openTest(t)
	s, err := db.UpsertConn(&ConnSession{Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", AuthType: "password", Password: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID == "" {
		t.Fatal("未生成 ID")
	}
	// 列表
	list, err := db.ListConns()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "prod" {
		t.Fatalf("列表异常: %+v", list)
	}
	// 按名查询
	got, err := db.GetConn("prod")
	if err != nil || got.Host != "10.0.0.1" {
		t.Fatalf("查询异常: %v %+v", err, got)
	}
	// 更新（同名 upsert）
	_, err = db.UpsertConn(&ConnSession{Name: "prod", Host: "10.0.0.2", Port: 2222})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = db.GetConn("prod")
	if got.Host != "10.0.0.2" || got.Port != 2222 {
		t.Fatalf("更新未生效: %+v", got)
	}
	list, _ = db.ListConns()
	if len(list) != 1 {
		t.Fatalf("upsert 应只保留 1 条，实际 %d", len(list))
	}
	// 删除
	if err := db.DeleteConn("prod"); err != nil {
		t.Fatal(err)
	}
	list, _ = db.ListConns()
	if len(list) != 0 {
		t.Fatalf("删除未生效: %d", len(list))
	}
}

func TestRemoteSessionCRUD(t *testing.T) {
	db := openTest(t)
	if _, err := db.UpsertRemote(&RemoteSession{Name: "desk1", RelayURL: "https://relay.x", Role: "host", Code: "ABCD"}); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListRemotes()
	if err != nil || len(list) != 1 {
		t.Fatalf("列表异常: %v %+v", err, list)
	}
	if err := db.DeleteRemote("desk1"); err != nil {
		t.Fatal(err)
	}
	list, _ = db.ListRemotes()
	if len(list) != 0 {
		t.Fatalf("删除未生效: %d", len(list))
	}
}

func TestAudit(t *testing.T) {
	db := openTest(t)
	for i := 0; i < 3; i++ {
		if err := db.Audit("connect", "10.0.0.1", "user", "ok", "prod"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Audit("upload", "/a.txt", "a.txt", "ok", "prod"); err != nil {
		t.Fatal(err)
	}
	all, err := db.AuditList(0, "")
	if err != nil || len(all) != 4 {
		t.Fatalf("查询异常: %v len=%d", err, len(all))
	}
	conn, _ := db.AuditList(10, "connect")
	if len(conn) != 3 {
		t.Fatalf("类型过滤异常: %d", len(conn))
	}
	// 时间倒序
	if all[0].Type != "upload" {
		t.Fatalf("未倒序: %+v", all[0])
	}
	if err := db.AuditPurge(); err != nil {
		t.Fatal(err)
	}
	all, _ = db.AuditList(0, "")
	if len(all) != 0 {
		t.Fatalf("清空未生效: %d", len(all))
	}
}

// ===== 凭据落盘加密 =====

// testSealer 构造一把确定性的测试主密钥（b 不同则密钥不同）。
func testSealer(t *testing.T, b byte) *secret.Sealer {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = b + byte(i)
	}
	s, err := secret.NewSealer(key, secret.Info{Backend: secret.BackendKeyFile})
	if err != nil {
		t.Fatalf("构造加密器失败: %v", err)
	}
	return s
}

// rawSecret 直接查库读取凭据列的原始值（绕过解密），用于断言"磁盘上是密文"。
func rawSecret(t *testing.T, db *DB, name string) (pw, pk, proxy string) {
	t.Helper()
	if err := db.sql.QueryRow(
		"SELECT password, private_key, proxy_pass FROM conn_sessions WHERE name=?", name).
		Scan(&pw, &pk, &proxy); err != nil {
		t.Fatalf("读取原始列失败: %v", err)
	}
	return
}

// TestConnSecretsEncryptedAtRest 断言落盘为密文、读出为明文。
func TestConnSecretsEncryptedAtRest(t *testing.T) {
	db := openTest(t)
	if err := db.UseSealer(testSealer(t, 1)); err != nil {
		t.Fatalf("注入加密器失败: %v", err)
	}
	const pw, key, proxy = "s3cret-pass", "-----BEGIN OPENSSH PRIVATE KEY-----abc", "proxy-pass"
	if _, err := db.UpsertConn(&ConnSession{
		Name: "prod", Host: "10.0.0.1", Port: 22, User: "root", AuthType: "password",
		Password: pw, PrivateKey: key, ProxyPass: proxy,
	}); err != nil {
		t.Fatal(err)
	}

	// 磁盘上：三列均为密文，且不含明文片段
	rawPW, rawKey, rawProxy := rawSecret(t, db, "prod")
	for field, raw := range map[string]string{"password": rawPW, "private_key": rawKey, "proxy_pass": rawProxy} {
		if !secret.IsEncrypted(raw) {
			t.Fatalf("%s 列应为密文，实际 %q", field, raw)
		}
	}
	for _, plain := range []string{pw, key, proxy} {
		if strings.Contains(rawPW+rawKey+rawProxy, plain) {
			t.Fatalf("库中不应出现明文片段: %q", plain)
		}
	}
	// WAL 文件同样不应留明文（凭据列加密后 WAL 只会含密文）
	if wal, err := os.ReadFile(db.Path() + "-wal"); err == nil && len(wal) > 0 {
		if strings.Contains(string(wal), pw) {
			t.Fatal("WAL 中出现明文密码")
		}
	}

	// 读出来：明文可用
	got, err := db.GetConn("prod")
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != pw || got.PrivateKey != key || got.ProxyPass != proxy {
		t.Fatalf("读出应自动解密: %+v", got)
	}
	if len(got.LockedFields) != 0 {
		t.Fatalf("正常读取不应有锁定字段: %+v", got.LockedFields)
	}
	list, _ := db.ListConns()
	if len(list) != 1 || list[0].Password != pw {
		t.Fatalf("ListConn 应返回明文: %+v", list)
	}
}

// TestConnSecretsMigratedOnUseSealer 存量明文（旧版本写入）在注入加密器时一次性加密。
func TestConnSecretsMigratedOnUseSealer(t *testing.T) {
	db := openTest(t)
	// 模拟旧版：不经加密器直接写明文
	if _, err := db.sql.Exec(
		`INSERT INTO conn_sessions (id,name,host,port,user,auth_type,password,private_key,proxy_type,proxy_addr,proxy_user,proxy_pass,created_at,updated_at)
		 VALUES ('id1','legacy','10.0.0.9',22,'root','password','old-pass','old-key','none','','','old-proxy',1,1)`); err != nil {
		t.Fatal(err)
	}
	if pw, _, _ := rawSecret(t, db, "legacy"); pw != "old-pass" {
		t.Fatalf("前置条件应为明文，实际 %q", pw)
	}

	if err := db.UseSealer(testSealer(t, 2)); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	rawPW, rawKey, rawProxy := rawSecret(t, db, "legacy")
	if !secret.IsEncrypted(rawPW) || !secret.IsEncrypted(rawKey) || !secret.IsEncrypted(rawProxy) {
		t.Fatalf("存量明文应被加密: %q / %q / %q", rawPW, rawKey, rawProxy)
	}
	got, err := db.GetConn("legacy")
	if err != nil || got.Password != "old-pass" || got.ProxyPass != "old-proxy" {
		t.Fatalf("迁移后应能正确解密: %v %+v", err, got)
	}

	// 重复注入（幂等）：不得二次加密，值仍是可解密的单层密文
	before := rawPW
	if err := db.UseSealer(testSealer(t, 2)); err != nil {
		t.Fatal(err)
	}
	after, _, _ := rawSecret(t, db, "legacy")
	if after != before {
		t.Fatalf("重复加密迁移不应改变密文: %q -> %q", before, after)
	}
	if got, _ := db.GetConn("legacy"); got.Password != "old-pass" {
		t.Fatalf("幂等迁移后仍应解出明文: %+v", got)
	}

	// 再次 upsert 同一条：密文原样保留，不出现二次加密
	if _, err := db.UpsertConn(&ConnSession{Name: "legacy", Host: "10.0.0.9", Port: 22, Password: after}); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetConn("legacy"); got.Password != "old-pass" {
		t.Fatalf("回写密文应保持可解密: %+v", got)
	}
}

// TestConnSecretsLockedOnKeyMismatch 主密钥不匹配（库被拷到别的机器/用户）时：
// 保留密文不丢数据，并把字段登记为锁定，供上层提示"需重新输入密码"。
func TestConnSecretsLockedOnKeyMismatch(t *testing.T) {
	db := openTest(t)
	if err := db.UseSealer(testSealer(t, 3)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertConn(&ConnSession{Name: "prod", Host: "h", Port: 22, Password: "pw-a"}); err != nil {
		t.Fatal(err)
	}
	// 换一把密钥（模拟换了机器/密钥文件被替换）
	if err := db.UseSealer(testSealer(t, 9)); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetConn("prod")
	if err != nil {
		t.Fatalf("读取不应整体失败: %v", err)
	}
	if len(got.LockedFields) != 1 || got.LockedFields[0] != "连接密码" {
		t.Fatalf("应标记锁定字段，实际 %+v", got.LockedFields)
	}
	if !secret.IsEncrypted(got.Password) {
		t.Fatalf("锁定时应保留密文（不丢数据），实际 %q", got.Password)
	}
	// 用回原密钥仍可解出
	if err := db.UseSealer(testSealer(t, 3)); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetConn("prod"); got.Password != "pw-a" || len(got.LockedFields) != 0 {
		t.Fatalf("换回原密钥应恢复正常: %+v", got)
	}
}

// TestConnSecretsPlaintextWithoutSealer 未注入加密器（降级）时明文直通，
// 保证主密钥不可用时功能不中断。
func TestConnSecretsPlaintextWithoutSealer(t *testing.T) {
	db := openTest(t)
	if _, err := db.UpsertConn(&ConnSession{Name: "prod", Host: "h", Password: "plain"}); err != nil {
		t.Fatal(err)
	}
	if pw, _, _ := rawSecret(t, db, "prod"); pw != "plain" {
		t.Fatalf("未启用加密时应明文存储，实际 %q", pw)
	}
	if got, _ := db.GetConn("prod"); got.Password != "plain" || len(got.LockedFields) != 0 {
		t.Fatalf("明文直通读取异常: %+v", got)
	}
	// nil 加密器对密文报错 → 标记锁定（不会静默当成明文口令）
	if err := db.UseSealer(testSealer(t, 4)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertConn(&ConnSession{Name: "prod2", Host: "h", Password: "x"}); err != nil {
		t.Fatal(err)
	}
	db.sealer = nil
	if got, _ := db.GetConn("prod2"); len(got.LockedFields) != 1 {
		t.Fatalf("无主密钥读密文应标记锁定: %+v", got)
	}
}
