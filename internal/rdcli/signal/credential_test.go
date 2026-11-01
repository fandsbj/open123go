// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package signal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"open123go/internal/authtoken"
)

// newTestStore 在临时目录打开一个凭据表（绝不碰真实的 ~/.123go-relay）。
func newTestStore(t *testing.T) *CredStore {
	t.Helper()
	c, err := OpenCredStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("打开凭据表失败: %v", err)
	}
	return c
}

// TestEnrollCodeIsSingleUse 注册码一次性：换过凭据就作废。
//
// 这是整个方案的安全基石。若这里退化成"可重复使用"，那么日志里泄漏出的
// 一串旧码就等于永久后门——比原来的静态口令更糟（口令至少还能改）。
func TestEnrollCodeIsSingleUse(t *testing.T) {
	c := newTestStore(t)
	code, fresh, err := c.EnsureEnrollCode("", 0)
	if err != nil || !fresh {
		t.Fatalf("首次应生成新码: code=%q fresh=%v err=%v", code, fresh, err)
	}
	cred, meta, err := c.Issue(code, "dev-1", "我的电脑")
	if err != nil {
		t.Fatalf("用正确注册码换取凭据失败: %v", err)
	}
	if !strings.HasPrefix(cred, CredPrefix) || meta.ID == "" {
		t.Fatalf("凭据形态不对: %q %+v", cred, meta)
	}
	// 同一串码再换一次必须失败
	if _, _, err := c.Issue(code, "dev-2", "另一台"); err == nil {
		t.Fatal("注册码被重复使用（安全缺陷）")
	}
	if c.EnrollCodeValid() {
		t.Fatal("换过凭据后不应再有有效注册码")
	}
	// 沿用语义：不带 forced 时不该凭空造出新码把旧状态搅乱
	next, fresh2, err := c.EnsureEnrollCode("", 0)
	if err != nil || !fresh2 || next == code {
		t.Fatalf("用尽后应生成新码: %q fresh=%v err=%v", next, fresh2, err)
	}
}

// TestEnrollCodeExpires 过期的注册码不能用（避免"半年前日志里的码"长期有效）。
func TestEnrollCodeExpires(t *testing.T) {
	c := newTestStore(t)
	code, _, err := c.EnsureEnrollCode("", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, _, err := c.Issue(code, "dev", "x"); err == nil {
		t.Fatal("过期注册码不应可用")
	}
}

// TestEnrollCodeNormalization 手抄容错：大小写/分隔符写错不算错，字符错则拒绝。
func TestEnrollCodeNormalization(t *testing.T) {
	c := newTestStore(t)
	code, _, err := c.EnsureEnrollCode("", 0)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := normalizeEnrollCode(code)
	if err != nil {
		t.Fatalf("自己生成的码应能规范化: %v", err)
	}
	for _, variant := range []string{
		strings.ToLower(code),
		strings.ReplaceAll(code, "-", ""),
		" " + code + " ",
		strings.ReplaceAll(code, "-", "_"),
	} {
		got, err := normalizeEnrollCode(variant)
		if err != nil || got != ok {
			t.Fatalf("变体 %q 应规范化成 %q，实际 %q err=%v", variant, ok, got, err)
		}
	}
	for _, bad := range []string{"", "ABC", ok[:len(ok)-1] + "8", "ABCD-EFGH-IJKL-MN0Q"} {
		if _, err := normalizeEnrollCode(bad); err == nil {
			t.Fatalf("%q 应被拒绝", bad)
		}
	}
}

// TestCredentialVerifyAndRevoke 凭据可校验、可吊销，吊销后立即失效。
func TestCredentialVerifyAndRevoke(t *testing.T) {
	c := newTestStore(t)
	code, _, _ := c.EnsureEnrollCode("", 0)
	cred, meta, err := c.Issue(code, "dev-1", "受助机")
	if err != nil {
		t.Fatal(err)
	}
	p := AuthPolicy{RequireAuth: true, Creds: c}
	if err := p.Authenticate(cred); err != nil {
		t.Fatalf("刚签发的凭据应可用: %v", err)
	}
	// 篡改 secret 必须失败（不能因为"ID 存在"就放行）
	if err := p.Authenticate(CredPrefix + meta.ID + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); err == nil {
		t.Fatal("secret 不对却能通过（严重缺陷）")
	}
	// 不存在的 ID
	if err := p.Authenticate(CredPrefix + "deadbeefdeadbeef." + strings.SplitN(cred, ".", 3)[2]); err == nil {
		t.Fatal("未知 ID 却能通过（严重缺陷）")
	}
	if err := c.Revoke(meta.ID); err != nil {
		t.Fatalf("吊销失败: %v", err)
	}
	if err := p.Authenticate(cred); err == nil {
		t.Fatal("吊销后的凭据仍然可用（严重缺陷）")
	}
	if err := c.Revoke(meta.ID); err == nil {
		t.Fatal("重复吊销应报错")
	}
}

// TestCredStoreNeverStoresPlainSecret 落盘不得出现明文 secret。
//
// 服务端机器被读走（备份、误传、运维抓包）时，凭据表本身不该是可用凭证。
func TestCredStoreNeverStoresPlainSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	c, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := c.EnsureEnrollCode("", 0)
	cred, _, err := c.Issue(code, "dev", "x")
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.SplitN(cred, ".", 3)[2]

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("状态文件里出现了明文 secret")
	}
	var f credFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Credentials) != 1 || f.Credentials[0].Hash != hashSecret(secret) {
		t.Fatalf("应只存 sha256: %+v", f.Credentials)
	}
	if f.EnrollCode != "" {
		t.Fatal("用掉的注册码不应留在文件里")
	}
}

// TestCredStorePersistsAcrossReopen 重启后凭据仍有效，且注册码的"已用"状态保留。
//
// 若这条坏了，现象是"重启服务端后所有设备莫名要重新激活"，而且旧码也用不了。
func TestCredStorePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	c1, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := c1.EnsureEnrollCode("", 0)
	cred, meta, err := c1.Issue(code, "dev", "x")
	if err != nil {
		t.Fatal(err)
	}

	c2, err := OpenCredStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := (AuthPolicy{RequireAuth: true, Creds: c2}).Authenticate(cred); err != nil {
		t.Fatalf("重启后凭据应仍有效: %v", err)
	}
	if _, _, err := c2.Issue(code, "dev2", "y"); err == nil {
		t.Fatal("重启后用过的注册码竟然复活了（安全缺陷）")
	}
	// 沿用而不是覆盖
	again, fresh, err := c2.EnsureEnrollCode("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh || again == "" {
		t.Fatal("应为新的一次性码")
	}
	if len(c2.List()) != 1 || c2.List()[0].ID != meta.ID {
		t.Fatalf("凭据列表不一致: %+v", c2.List())
	}
}

// TestCredStoreCorruptFileFailsLoudly 状态文件损坏时必须启动失败，而不是当成空表。
//
// "静默重置成空表"会让全部已激活设备在自己毫无改动的情况下逐一失效，
// 排查成本极高。宁可启动失败，让管理员立刻看到问题。
func TestCredStoreCorruptFileFailsLoudly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{这不是合法 JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredStore(path); err == nil {
		t.Fatal("损坏的状态文件应导致打开失败")
	}
}

// TestAuthPolicyModes 四种鉴权方式的行为，逐一定死。
func TestAuthPolicyModes(t *testing.T) {
	c := newTestStore(t)
	code, _, _ := c.EnsureEnrollCode("", 0)
	cred, _, err := c.Issue(code, "dev", "x")
	if err != nil {
		t.Fatal(err)
	}

	open := AuthPolicy{RequireAuth: false}
	if err := open.Authenticate(""); err != nil {
		t.Fatalf("open 模式应放行空凭据: %v", err)
	}
	if err := open.Authenticate("随便什么"); err != nil {
		t.Fatalf("open 模式应放行任何内容: %v", err)
	}

	deviceOnly := AuthPolicy{RequireAuth: true, Creds: c}
	if err := deviceOnly.Authenticate(cred); err != nil {
		t.Fatalf("device 模式应接受凭据: %v", err)
	}
	if err := deviceOnly.Authenticate(""); err == nil {
		t.Fatal("device 模式不应放行空凭据")
	}
	if err := deviceOnly.Authenticate("shared-secret"); err == nil {
		t.Fatal("device 模式不应接受共享口令")
	}

	sharedOnly := AuthPolicy{RequireAuth: true, SharedSecret: "s3cret"}
	if err := sharedOnly.Authenticate("s3cret"); err != nil {
		t.Fatalf("shared 模式应接受正确口令: %v", err)
	}
	if err := sharedOnly.Authenticate("wrong"); err == nil {
		t.Fatal("shared 模式不应接受错误口令")
	}
	if err := sharedOnly.Authenticate(cred); err == nil {
		t.Fatal("shared 模式不应接受设备凭据")
	}

	both := AuthPolicy{RequireAuth: true, SharedSecret: "s3cret", Creds: c}
	if err := both.Authenticate(cred); err != nil {
		t.Fatalf("both 模式应接受凭据: %v", err)
	}
	if err := both.Authenticate("s3cret"); err != nil {
		t.Fatalf("both 模式应接受口令: %v", err)
	}
	if err := both.Authenticate(""); err == nil {
		t.Fatal("both 模式不应放行空凭据")
	}

	// 零配置部署（RequireAuth=false）必须与历史行为完全一致
	legacy := AuthPolicy{}
	if err := legacy.Authenticate(""); err != nil {
		t.Fatalf("未要求鉴权时应放行: %v", err)
	}
}

// TestErrorMessagesAreActionable 错误信息必须指向"下一步怎么做"。
//
// 这几种失败的处置完全不同：码不对要去取新码；凭据被吊销要重新激活；
// 口令写错要去改配置。混成一句"认证失败"等于让用户自己猜。
func TestErrorMessagesAreActionable(t *testing.T) {
	if !strings.Contains(ErrEnrollCodeInvalid.Error(), "注册码") {
		t.Fatalf("注册码错误应点明注册码: %v", ErrEnrollCodeInvalid)
	}
	if !strings.Contains(ErrCredentialRevoked.Error(), "吊销") {
		t.Fatalf("凭据失效应点明吊销: %v", ErrCredentialRevoked)
	}
	if !strings.Contains(ErrAuthRequired.Error(), "鉴权") {
		t.Fatalf("未携带凭据应点明要求鉴权: %v", ErrAuthRequired)
	}
	// 这条被历史测试与文档引用，措辞不能漂移
	if !strings.Contains(ErrSharedSecretMismatch.Error(), "rdcli.auth") {
		t.Fatalf("共享口令不匹配必须点明 rdcli.auth: %v", ErrSharedSecretMismatch)
	}
}

// TestAuthPolicyAccountJWT 覆盖「两套鉴权打通」：配置 jwt_secret 后，账户令牌
// 可作为合法凭据；强制账户注册（RequireAccount）要求"必须已认证"——合法账户令牌、
// 本表有效的设备凭据、正确的共享口令均可放行，只有空/无效凭据才拒绝。
func TestAuthPolicyAccountJWT(t *testing.T) {
	const secret = "relay-and-server-share-this"
	goodJWT, err := authtoken.SignToken(secret, "user-1", time.Hour)
	if err != nil {
		t.Fatalf("签发账户令牌失败: %v", err)
	}
	badJWT, _ := authtoken.SignToken("different-secret", "user-2", time.Hour)

	// ① 仅配置 jwt_secret、不强制账户：账户令牌放行，且共享口令仍按老模型处理
	p := AuthPolicy{RequireAuth: true, JWTSecret: secret}
	if e := p.Authenticate(goodJWT); e != nil {
		t.Fatalf("合法账户令牌应放行: %v", e)
	}
	if e := p.Authenticate(badJWT); e == nil {
		t.Fatal("错误 jwt_secret 的令牌应被拒（回落到老模型也应失败）")
	} else if !errors.Is(e, ErrAuthMismatch) || !strings.Contains(e.Error(), "jwt_secret") {
		// 形似账户令牌的坏凭据必须点名 jwt_secret 方向，而不是误导用户去查共享口令。
		t.Fatalf("形似令牌的坏凭据应回 ErrAuthMismatch 并点名 jwt_secret，实际 %v", e)
	}
	if e := p.Authenticate("s3cret"); e == nil {
		t.Fatal("非令牌形态应回落到共享口令校验（此处无共享口令，应拒绝）")
	}

	// ② 强制账户注册：要求"必须已认证"。合法账户令牌放行；
	//    本表有效的设备凭据、正确的共享口令同样放行（它们也是已认证凭证）；
	//    只有空/无效凭据才拒绝并回 ErrAccountRequired。
	store, _ := OpenCredStore(filepath.Join(t.TempDir(), "state.json"))
	store.EnsureEnrollCode("ABCD-EFGH-IJKL-MNPQ", 0)               // 先签发一次性注册码
	cred, _, _ := store.Issue("ABCD-EFGH-IJKL-MNPQ", "dev-1", "t") // 用注册码换一份有效设备凭据
	pa := AuthPolicy{RequireAuth: true, JWTSecret: secret, RequireAccount: true,
		Creds: store, SharedSecret: "shared-pass"}
	if e := pa.Authenticate(goodJWT); e != nil {
		t.Fatalf("强制账户模式下合法令牌应放行: %v", e)
	}
	if e := pa.Authenticate(cred); e != nil {
		t.Fatalf("强制账户模式下本表有效设备凭据应放行（否则客户端回退也救不回）: %v", e)
	}
	if e := pa.Authenticate("shared-pass"); e != nil {
		t.Fatalf("强制账户模式下正确的共享口令应放行: %v", e)
	}
	if e := pa.Authenticate(""); e == nil {
		t.Fatal("强制账户模式下空凭据必须被拒")
	}
	e2 := pa.Authenticate("wrong-pass")
	if e2 == nil {
		t.Fatal("强制账户模式下错误共享口令必须被拒")
	}
	if !errors.Is(e2, ErrAccountRequired) {
		t.Fatalf("强制账户模式下无效凭据应返回 ErrAccountRequired，实际 %v", e2)
	}

	// ③ 未配置 jwt_secret：账户令牌不被识别（回落到老模型），强制账户模式此时等同于要求老凭据
	pn := AuthPolicy{RequireAuth: true, RequireAccount: true}
	if e := pn.Authenticate(goodJWT); e == nil {
		t.Fatal("未配置 jwt_secret 时账户令牌不应被当作合法凭据")
	}
}
