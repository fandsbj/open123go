//go:build !windows

package secret

import "errors"

// dpapiSupported 非 Windows 平台没有 DPAPI，主密钥改用 0600 密钥文件
// （设置 123GO_MASTER_PASSWORD 可改为口令派生、主密钥不落盘）。
func dpapiSupported() bool { return false }

// dpapiLoadOrCreate 非 Windows 平台不支持。
func dpapiLoadOrCreate(string) ([]byte, error) {
	return nil, errors.New("DPAPI 仅在 Windows 可用")
}
