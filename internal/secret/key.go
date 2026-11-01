// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package secret

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/crypto/scrypt"
)

// 加密后端标识。
const (
	BackendDPAPI      = "dpapi"      // Windows DPAPI，绑定当前 Windows 用户
	BackendKeyFile    = "keyfile"    // 本机 0600 密钥文件
	BackendPassphrase = "passphrase" // 环境变量口令派生（主密钥不落盘）
	BackendNone       = "none"       // 未启用（降级为明文）
)

// 主密钥/口令派生相关文件名（均位于 ~/.123go）。
const (
	dpapiFileName = "secret.dpapi" // DPAPI 保护后的主密钥
	keyFileName   = "secret.key"   // 非 Windows：裸 32 字节主密钥（0600）
	saltFileName  = "master.salt"  // 口令模式：scrypt 盐（16 字节，0600）
)

// 口令模式环境变量（两者等价，便于不同习惯）。
const (
	envPassphrase  = "123GO_MASTER_PASSWORD"
	envPassphrase2 = "123GO_MASTER_PASSPHRASE"
)

// scrypt 参数：N=2^15（约 32MB 内存、~100ms），足够抵抗本地暴力破解且启动无感。
const (
	scryptN = 1 << 15
	scryptR = 8
	scryptP = 1
)

// Info 描述当前主密钥的来源与保护强度，用于 UI/日志展示与故障排查。
type Info struct {
	Backend string `json:"backend"` // dpapi | keyfile | passphrase | none
	Label   string `json:"label"`   // 中文描述，直接展示
	Path    string `json:"path,omitempty"`
	KeyID   string `json:"key_id,omitempty"` // 主密钥短指纹（sha256 前 4 字节），用于多机比对，不泄露密钥
	Secure  bool   `json:"secure"`           // 主密钥是否与当前用户/机器绑定（不可随目录复制）
	Note    string `json:"note,omitempty"`
	Err     string `json:"error,omitempty"`
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheEntry{}
)

type cacheEntry struct {
	s    *Sealer
	info Info
}

// ForDir 返回指定配置目录（通常是 ~/.123go）对应的加密器，按目录缓存。
// 该函数不返回 error：取不到主密钥时降级为明文（返回 nil Sealer），
// 具体原因记录在 Info.Err / Info.Note 中，由调用方展示。
func ForDir(dir string) (*Sealer, Info) {
	if dir == "" {
		return nil, Info{Backend: BackendNone, Label: "未加密", Err: "配置目录为空"}
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if e, ok := cache[dir]; ok {
		return e.s, e.info
	}
	s, info := load(dir)
	cache[dir] = cacheEntry{s: s, info: info}
	return s, info
}

// Reset 清空缓存（仅供测试使用：模拟进程重启或更换加密后端）。
func Reset() {
	cacheMu.Lock()
	cache = map[string]cacheEntry{}
	cacheMu.Unlock()
}

// load 按优先级选择主密钥来源：口令 > DPAPI(Windows) > 密钥文件。
func load(dir string) (*Sealer, Info) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, degraded(fmt.Errorf("创建配置目录失败: %w", err))
	}
	if pass := passphraseFromEnv(); pass != "" {
		key, err := passphraseKey(dir, pass)
		if err != nil {
			return nil, degraded(fmt.Errorf("口令派生主密钥失败: %w", err))
		}
		return mustSealer(key, Info{
			Backend: BackendPassphrase,
			Label:   "主口令派生（环境变量）",
			Secure:  true,
			Note:    "主密钥由 " + envPassphrase + " 派生，不落盘；口令丢失则已保存的密码无法恢复",
		})
	}
	if dpapiSupported() {
		path := filepath.Join(dir, dpapiFileName)
		key, err := dpapiLoadOrCreate(path)
		if err != nil {
			return nil, degraded(err)
		}
		return mustSealer(key, Info{
			Backend: BackendDPAPI,
			Label:   "Windows 用户级 DPAPI",
			Path:    path,
			Secure:  true,
			Note:    "主密钥由 Windows 加密并与当前用户账户绑定，复制到其他用户/电脑无法解密",
		})
	}
	path := filepath.Join(dir, keyFileName)
	key, err := fileKeyLoadOrCreate(path)
	if err != nil {
		return nil, degraded(err)
	}
	return mustSealer(key, Info{
		Backend: BackendKeyFile,
		Label:   "本机密钥文件（0600）",
		Path:    path,
		Note:    "密钥文件与数据库同目录，仅防其他用户/备份误读；如需更强保护可设置 " + envPassphrase,
	})
}

func mustSealer(key []byte, info Info) (*Sealer, Info) {
	s, err := NewSealer(key, info)
	if err != nil {
		return nil, degraded(err)
	}
	sum := sha256.Sum256(key)
	info.KeyID = hex.EncodeToString(sum[:4])
	s.info = info
	return s, info
}

func degraded(err error) Info {
	return Info{
		Backend: BackendNone,
		Label:   "未加密（降级为明文）",
		Err:     err.Error(),
		Note:    "加密不可用，连接密码等将以明文保存；请检查配置目录权限后重启",
	}
}

// passphraseFromEnv 读取环境变量中的主口令（去除首尾空白）。
func passphraseFromEnv() string {
	for _, k := range []string{envPassphrase, envPassphrase2} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// passphraseKey 用 scrypt 从口令派生 32 字节主密钥。
// 盐为本机随机文件（首次使用生成，0600）——不写死在代码里，避免彩虹表。
func passphraseKey(dir, pass string) ([]byte, error) {
	saltPath := filepath.Join(dir, saltFileName)
	salt, err := readFileExact(saltPath, 16)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		salt, err = randomBytes(16)
		if err != nil {
			return nil, err
		}
		if err := writeFilePrivate(saltPath, salt); err != nil {
			return nil, err
		}
	}
	return scrypt.Key([]byte(pass), salt, scryptN, scryptR, scryptP, keyLen)
}

// fileKeyLoadOrCreate 读取或生成裸主密钥文件（非 Windows 平台）。
func fileKeyLoadOrCreate(path string) ([]byte, error) {
	key, err := readFileExact(path, keyLen)
	if err == nil {
		// 已有密钥：确认权限没有被放宽（例如从别处拷贝过来带上 0644）
		if fi, serr := os.Stat(path); serr == nil && fi.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(path, 0o600)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err = randomBytes(keyLen)
	if err != nil {
		return nil, err
	}
	if err := writeFilePrivate(path, key); err != nil {
		return nil, err
	}
	return key, nil
}

// readFileExact 读取长度必须为 n 的文件；长度不符（含被截断/损坏）时报错，
// 绝不静默重新生成——否则旧密文会与新密钥不匹配，导致密码全部不可读。
func readFileExact(path string, n int) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) != n {
		return nil, fmt.Errorf("密钥文件 %s 长度异常（期望 %d 字节，实际 %d），为避免密文失配不做自动重建", path, n, len(b))
	}
	return b, nil
}

// writeFilePrivate 以 0600 写入文件（先写临时文件再改名，避免半截文件）。
func writeFilePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // Windows 上仅映射只读位，忽略即可
		if runtime.GOOS != "windows" {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
