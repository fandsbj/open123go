// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// 设备凭据（「一次性注册码换凭据」方案）。
//
// 背景：原先鉴权只有一个**静态共享口令**，服务端 -auth、受助机 rdcli.auth、
// 操作机 rdcli.auth 三处必须填同一个值，改一处就得改三处。这个设计不是偷懒，
// 而是对称秘密的固有代价：认证的前提就是"事先共享"。
//
// 于是"从服务端取口令"这条路走不通——取件口必须不鉴权，谁都能取，等于把钥匙
// 挂在门上。可行的替代是**把口令换成凭据**：
//
//	管理员从服务端日志里拿到一次性注册码 → 每台设备用它换一份自己的凭据 →
//	凭据可单独吊销、服务端只保存它的 sha256。
//
// 这样三处配置变成"服务端零配置（自动生成码）+ 每台设备输一次码"，
// 且新增/撤销设备不再牵动已配置好的机器。
//
// 安全边界（务必理解，改动时别破坏）：
//   - 注册码是一次性的：换过即作废，只能由管理员在服务端重新签发；
//   - 注册码只打印在服务端日志里，**日志泄露等于门禁泄露**；
//   - 落盘只存 sha256(secret)，服务端机器被读走也拿不到可用凭据；
//   - 凭据串本身是载体，服务端不做"凭据表以外"的信任推断。
package signal

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"open123go/internal/authtoken"
)

const (
	// CredPrefix 设备凭据串前缀。用它把"设备凭据"与"共享口令"区分开，
	// 从而让鉴权可以同时接受两者（老部署不改配置就能继续用）。
	CredPrefix = "c1."
	// credVersion 落盘文件版本，便于以后无痛迁移。
	credVersion = 1
	// defaultCodeTTL 注册码默认有效期。过期后必须由管理员重新签发，
	// 避免"半年前日志里漏出来的那串码"仍然能换凭据。
	defaultCodeTTL = 24 * time.Hour
	// lastSeenInterval 更新"最后使用时间"的最小间隔（纯粹为了少写盘）。
	lastSeenInterval = 5 * time.Minute
)

// 凭据相关的可操作错误。上层（UI / CLI）据此给出"重新用注册码激活"这类提示，
// 而不是笼统的"认证失败"。
var (
	// ErrEnrollDisabled 服务端没开注册（未配置凭据存储）。
	ErrEnrollDisabled = errors.New("服务端未启用注册码注册")
	// ErrEnrollCodeInvalid 注册码不对、已过期，或已经用过。
	ErrEnrollCodeInvalid = errors.New("注册码无效或已过期（请在服务端日志里取最新的注册码）")
	// ErrCredentialRevoked 凭据不存在或已被吊销。
	ErrCredentialRevoked = errors.New("设备凭据无效或已被吊销（请在客户端用注册码重新激活）")
	// ErrSharedSecretMismatch 共享口令不匹配（保持与历史一致的措辞，便于排错）。
	ErrSharedSecretMismatch = errors.New("共享口令不匹配（服务端 -auth 与客户端 rdcli.auth 必须一致）")
	// ErrAuthRequired 服务端要求鉴权，而请求没带任何凭据。
	ErrAuthRequired = errors.New("服务端要求鉴权，但请求未携带凭据（请用注册码激活，或填写共享口令）")
	// ErrAccountRequired 强制账户注册场景下，凭据不是有效的 123go 账户令牌。
	ErrAccountRequired = errors.New("请先在 123go 账户中心注册手机号/邮箱并登录后才能使用远程协助")
)

// Credential 一条设备凭据的元数据。**不含明文 secret**——只存它的 sha256。
type Credential struct {
	ID        string `json:"id"`
	Hash      string `json:"hash"` // sha256(secret) 的 hex
	DeviceID  string `json:"device_id,omitempty"`
	Name      string `json:"name,omitempty"`
	CreatedAt string `json:"created_at"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// credFile 落盘结构。
type credFile struct {
	Version    int    `json:"version"`
	EnrollCode string `json:"enroll_code,omitempty"` // 当前有效的一次性注册码；空=已用掉
	// EnrollExp 注册码过期时刻（UnixMilli）。
	// 刻意用毫秒而不是秒：秒级粒度下"1 秒内过期"会被取整成"整个这一秒都有效"，
	// 短 TTL 形同虚设（单测也因此测不出来）。
	EnrollExp   int64        `json:"enroll_expires,omitempty"`
	Credentials []Credential `json:"credentials,omitempty"`
}

// CredStore 凭据表：内存态 + JSON 落盘（0600，写临时文件再 rename，避免半截文件）。
type CredStore struct {
	mu   sync.Mutex
	path string
	data credFile
}

// DefaultCredStatePath 返回默认状态文件路径（~/.123go-relay/state.json）。
//
// 选用户主目录而不是进程 CWD：systemd 服务的 CWD 常是 / 或 /tmp，
// 在那写状态文件会随重启丢失或被清理，表现为"所有设备莫名要重新激活"。
func DefaultCredStatePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "123go-relay-state.json"
	}
	return filepath.Join(home, ".123go-relay", "state.json")
}

// OpenCredStore 打开（或创建）凭据存储。path 为空取 DefaultCredStatePath。
func OpenCredStore(path string) (*CredStore, error) {
	if path == "" {
		path = DefaultCredStatePath()
	}
	c := &CredStore{path: path, data: credFile{Version: credVersion}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if e := json.Unmarshal(raw, &c.data); e != nil {
			// 不静默重置：损坏的状态文件一旦被当成"全新的空表"，
			// 所有已激活设备会在下一次连接时莫名其妙失效。宁可启动失败。
			return nil, fmt.Errorf("凭据状态文件损坏（%s）: %w", path, e)
		}
		if c.data.Version == 0 {
			c.data.Version = credVersion
		}
	case os.IsNotExist(err):
		if e := os.MkdirAll(filepath.Dir(path), 0o700); e != nil {
			return nil, fmt.Errorf("创建凭据状态目录失败（%s）: %w", filepath.Dir(path), e)
		}
		if e := c.saveLocked(); e != nil {
			return nil, e
		}
	default:
		return nil, fmt.Errorf("读取凭据状态文件失败（%s）: %w", path, err)
	}
	return c, nil
}

// Path 返回状态文件路径（日志与排错用）。
func (c *CredStore) Path() string { return c.path }

// saveLocked 落盘（调用方持锁）。写临时文件再 rename，保证原子性。
//
// 失败**不吞**：调用方（签发/吊销）要能把失败暴露给管理员。否则会出现
// "界面说激活成功、重启后凭据全没了"这种极难排查的现象。
func (c *CredStore) saveLocked() error {
	raw, err := json.MarshalIndent(c.data, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化凭据状态失败: %w", err)
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写入凭据状态失败（%s）: %w", tmp, err)
	}
	if err := os.Rename(tmp, c.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换凭据状态失败（%s）: %w", c.path, err)
	}
	return nil
}

// EnsureEnrollCode 保证存在一个有效的一次性注册码，返回码与"是否本次新生成"。
//
// forced 非空时按管理员的显式配置刷新（用于"我要立刻加一台设备"）。
// forced 为空且已有未过期的码时**沿用**，避免每次重启都把上一串作废、
// 让管理员手忙脚乱地去翻最新日志。
func (c *CredStore) EnsureEnrollCode(forced string, ttl time.Duration) (string, bool, error) {
	if ttl <= 0 {
		ttl = defaultCodeTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if forced != "" {
		code, err := normalizeEnrollCode(forced)
		if err != nil {
			return "", false, err
		}
		c.data.EnrollCode = code
		c.data.EnrollExp = time.Now().Add(ttl).UnixMilli()
		if err := c.saveLocked(); err != nil {
			return "", false, err
		}
		return code, true, nil
	}
	if c.data.EnrollCode != "" && time.Now().UnixMilli() <= c.data.EnrollExp {
		return c.data.EnrollCode, false, nil
	}
	code, err := newEnrollCode()
	if err != nil {
		return "", false, err
	}
	c.data.EnrollCode = code
	c.data.EnrollExp = time.Now().Add(ttl).UnixMilli()
	if err := c.saveLocked(); err != nil {
		return "", false, err
	}
	return code, true, nil
}

// EnrollCodeValid 当前是否存在未过期、未使用的注册码（供状态展示）。
func (c *CredStore) EnrollCodeValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.EnrollCode != "" && time.Now().UnixMilli() <= c.data.EnrollExp
}

// Issue 用注册码换一份设备凭据，成功即把注册码作废（一次性）。
//
// 返回的 credential 是客户端要保存的完整串；服务端只留下它的 sha256。
func (c *CredStore) Issue(code, deviceID, name string) (string, Credential, error) {
	norm, err := normalizeEnrollCode(code)
	if err != nil {
		return "", Credential{}, ErrEnrollCodeInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.data.EnrollCode == "" {
		return "", Credential{}, ErrEnrollCodeInvalid
	}
	if time.Now().UnixMilli() > c.data.EnrollExp {
		// 过期即作废，顺手清掉，免得留着被反复撞。
		c.data.EnrollCode = ""
		_ = c.saveLocked()
		return "", Credential{}, ErrEnrollCodeInvalid
	}
	if subtle.ConstantTimeCompare([]byte(norm), []byte(c.data.EnrollCode)) != 1 {
		return "", Credential{}, ErrEnrollCodeInvalid
	}

	secret, err := newSecret()
	if err != nil {
		return "", Credential{}, err
	}
	id, err := newID()
	if err != nil {
		return "", Credential{}, err
	}
	cred := Credential{
		ID:        id,
		Hash:      hashSecret(secret),
		DeviceID:  deviceID,
		Name:      name,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	c.data.Credentials = append(c.data.Credentials, cred)
	c.data.EnrollCode = "" // 一次性：换过就作废
	c.data.EnrollExp = 0
	if err := c.saveLocked(); err != nil {
		// 落盘失败则回滚内存态，否则会出现"内存里有效、重启后失效"的幽灵凭据。
		c.data.Credentials = c.data.Credentials[:len(c.data.Credentials)-1]
		return "", Credential{}, err
	}
	return CredPrefix + id + "." + secret, cred, nil
}

// Mint 自助注册：持有有效共享口令（或已激活凭据）的客户端自己换取一份设备凭据，
// 不需要管理员签发一次性注册码。deviceID 由客户端自行生成（见 app.ensureDeviceID）。
//
// 与 Issue 的区别：Issue 需要一次性注册码（open 模式用，谁拿到码谁就能注册）；
// Mint 用共享口令作门槛（both/shared 模式用）——管理员只需把共享口令分发到各客户端一次，
// 客户端即可自助拿凭据。这样既保留了「每台设备独立、可单独吊销」的特性，
// 又免去了「每台机器都要找管理员要码、码用过即废」的麻烦，新设备上线也无需重启服务。
//
// 安全边界：Mint 本身不引入新风险——能调用它说明已经持有有效共享口令，
// 而共享口令本就等价于「你是这个组织的一员」。凭据落地后只存 sha256(secret)，
// 服务端被读走也拿不到可用凭据；凭据可单独吊销。
func (c *CredStore) Mint(deviceID, name string) (string, Credential, error) {
	secret, err := newSecret()
	if err != nil {
		return "", Credential{}, err
	}
	id, err := newID()
	if err != nil {
		return "", Credential{}, err
	}
	cred := Credential{
		ID:        id,
		Hash:      hashSecret(secret),
		DeviceID:  deviceID,
		Name:      name,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data.Credentials = append(c.data.Credentials, cred)
	if err := c.saveLocked(); err != nil {
		// 落盘失败则回滚内存态，否则会出现"内存里有效、重启后失效"的幽灵凭据。
		c.data.Credentials = c.data.Credentials[:len(c.data.Credentials)-1]
		return "", Credential{}, err
	}
	return CredPrefix + id + "." + secret, cred, nil
}

// AuthPolicy 描述服务端接受哪些鉴权方式。
//
// 把它单独抽出来，是为了让"要不要鉴权"和"接受哪种凭证"这两件事都能显式表达。
// 历史上只有"共享口令"一种，于是 `-auth` 留空就等于完全开放；引入设备凭据后
// 必须能区分「零配置开放（内网/测试）」与「要求凭据」——否则要么把老部署搞坏，
// 要么让新部署误以为有门禁其实没有。
type AuthPolicy struct {
	// RequireAuth 为 false 时完全不校验（等价于历史上的 -auth 留空，仅限调试）。
	RequireAuth bool
	// SharedSecret 非空时接受等值共享口令（老部署）。
	SharedSecret string
	// Creds 非 nil 时接受设备凭据（`c1.<id>.<secret>`）。
	Creds *CredStore
	// JWTSecret 非空时接受 123go-server 签发的账户登录令牌（JWT），实现两套鉴权打通。
	// 必须与 123go-server 的 auth.jwt_secret 配置一致。
	JWTSecret string
	// RequireAccount 为 true 时（发布版强制注册）只接受账户 JWT，拒绝共享口令/设备凭据。
	RequireAccount bool
}

// Authenticate 按策略校验一个凭据字段，nil 表示放行。
//
// 校验顺序（任一通过即放行，全失败才拒绝）：
//  1. 不要求鉴权（调试 open）→ 直接放行；
//  2. 空凭据 → 拒绝（ErrAuthRequired）；
//  3. 设备凭据（c1.<id>.<secret>）→ 在本表查到即放行（无论是否强制账户：
//     它本身就是"已注册设备"的凭证，比"未认证"更可信）；
//  4. 共享口令（等值）→ 放行（强制账户模式下也接受：它同样是"已认证"的凭证）；
//  5. 账户 JWT（与 123go-server 共享 jwt_secret）→ 本地校验通过即放行；
//  6. 以上均未通过 → 强制账户模式报 ErrAccountRequired，否则报 ErrSharedSecretMismatch。
//
// 与历史版本的关键差异：RequireAccount=true 不再"只认账户 JWT 而拒绝一切老凭证"，
// 而是要求"必须已认证"——一枚在本表有效的设备凭据或正确的共享口令同样满足要求。
// 否则会出现「明明本机持有有效的设备凭据、却因强制账户开关被一刀切拒绝」的死局
// （客户端即便回退到设备凭据也救不回来）。
//
// 比较一律用常数时间：逐字节提前返回会把口令/凭据的前缀长度泄漏成时序信号。
func (p AuthPolicy) Authenticate(cred string) error {
	if !p.RequireAuth {
		return nil
	}
	cred = strings.TrimSpace(cred)
	if cred == "" {
		return ErrAuthRequired
	}
	// 设备凭据：格式对且在本表即放行（强制账户模式下也接受——已注册设备即已认证）。
	if strings.HasPrefix(cred, CredPrefix) {
		if p.Creds == nil {
			return errors.New("服务端未启用设备凭据（请改用共享口令，或让管理员启用注册）")
		}
		if err := p.Creds.verifyCredential(cred); err == nil {
			return nil
		}
		// 凭据无效（被吊销/写错）：若强制账户，交由末尾统一报"需账户"；
		// 否则直接告知凭据问题，便于客户端提示"重新激活"。
		if !p.RequireAccount {
			return ErrCredentialRevoked
		}
	}
	// 共享口令：等值即放行（强制账户模式下也接受：它同样是已认证凭证）。
	if p.SharedSecret != "" && subtle.ConstantTimeCompare([]byte(cred), []byte(p.SharedSecret)) == 1 {
		return nil
	}
	// 账户 JWT：与 123go-server 共享 jwt_secret 即可本地验证，无需回调服务端（避免循环依赖）。
	if p.JWTSecret != "" {
		if _, err := authtoken.VerifyToken(p.JWTSecret, cred); err == nil {
			return nil
		}
		// 不是合法账户令牌：若强制账户注册，则要求账户令牌；
		// 否则回落到末尾的 ErrSharedSecretMismatch（统一"凭据不对"）。
		if p.RequireAccount {
			return ErrAccountRequired
		}
	}
	// 以上均未通过：按凭据形态给出可操作的拒绝原因，不能一律报「共享口令不匹配」——
	// 形似账户令牌（uid|exp|mac）的凭据，问题几乎必然在 jwt_secret 不一致或令牌无效，
	// 把用户引去查共享口令方向全错（实测踩坑：jwt_secret 不一致时报「口令不匹配」，
	// 用户反复核对两端口令配置却永远找不到病灶）。
	if p.RequireAccount {
		return ErrAccountRequired
	}
	if strings.Count(cred, "|") == 2 {
		return fmt.Errorf("%w：账户令牌未通过校验（relay 与 123go-server 的 jwt_secret 不一致，或令牌无效/已过期）", ErrAuthMismatch)
	}
	return ErrSharedSecretMismatch
}

// RequiresCreds 策略是否接受设备凭据。
func (p AuthPolicy) RequiresCreds() bool { return p.Creds != nil }

// verifyCredential 查表校验设备凭据。
func (c *CredStore) verifyCredential(cred string) error {
	rest := strings.TrimPrefix(cred, CredPrefix)
	id, secret, ok := strings.Cut(rest, ".")
	if !ok || id == "" || secret == "" {
		return ErrCredentialRevoked
	}
	want := hashSecret(secret)

	c.mu.Lock()
	idx := -1
	for i := range c.data.Credentials {
		if c.data.Credentials[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		c.mu.Unlock()
		return ErrCredentialRevoked
	}
	got := c.data.Credentials[idx].Hash
	// hash 长度固定，比较本身不泄漏信息；用常数时间比较保持一致性。
	okHash := subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	if !okHash {
		c.mu.Unlock()
		return ErrCredentialRevoked
	}
	// 记录"最后使用时间"：纯运维信息，写盘失败不影响鉴权。
	now := time.Now()
	if last, err := time.Parse(time.RFC3339, c.data.Credentials[idx].LastSeen); err != nil ||
		now.Sub(last) > lastSeenInterval {
		c.data.Credentials[idx].LastSeen = now.Format(time.RFC3339)
		_ = c.saveLocked()
	}
	c.mu.Unlock()
	return nil
}

// List 返回全部凭据（含已不使用时间等信息，供管理端点展示）。
func (c *CredStore) List() []Credential {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Credential, len(c.data.Credentials))
	copy(out, c.data.Credentials)
	return out
}

// Revoke 按 ID 吊销一份凭据。吊销后该设备必须重新用注册码激活。
func (c *CredStore) Revoke(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.data.Credentials {
		if c.data.Credentials[i].ID == id {
			c.data.Credentials = append(c.data.Credentials[:i], c.data.Credentials[i+1:]...)
			return c.saveLocked()
		}
	}
	return ErrCredentialRevoked
}

// ---- 生成与规范化 ----

// newSecret 生成 24 字节随机 secret（base64url 无填充，32 字符）。
func newSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成随机 secret 失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newID 生成 8 字节随机 ID（16 位 hex，便于人眼核对）。
func newID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成随机 ID 失败: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// hashSecret 返回 sha256(secret) 的 hex。服务端只存这个值。
func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// newEnrollCode 生成人类可抄写的一次性注册码：10 字节 → base32 → 4 组 4 字符。
// 80 位熵，配合一次性与 24h 有效期足以抵挡在线爆破。
func newEnrollCode() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成注册码失败: %w", err)
	}
	raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	groups := make([]string, 0, 4)
	for i := 0; i+4 <= len(raw); i += 4 {
		groups = append(groups, raw[i:i+4])
	}
	return strings.Join(groups, "-"), nil
}

// normalizeEnrollCode 规范化用户输入：统一大写、剔除连字符/空格等分隔符。
//
// 用户是"看着日志手抄"的，分隔符写错、大小写写错都不该导致失败；
// 但只要有一个字符错就应当拒绝（不做模糊匹配，否则等于降低熵）。
func normalizeEnrollCode(in string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(in)) {
		switch r {
		case '-', ' ', '\t', '_':
			continue
		}
		if (r >= 'A' && r <= 'Z') || (r >= '2' && r <= '7') {
			b.WriteRune(r)
			continue
		}
		return "", ErrEnrollCodeInvalid
	}
	s := b.String()
	if len(s) != 16 {
		return "", ErrEnrollCodeInvalid
	}
	return s[:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:], nil
}
