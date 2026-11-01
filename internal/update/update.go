// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

// Package update 实现 123go 客户端在线升级：拉取远端 ver.txt 比较版本、下载对应平台
// 资产、校验 sha256、应用（Windows 启动 InnoSetup 安装包；其它平台解压后原地重启）。
//
// 约定（详见仓库 docs/auto-update.md）：
//   版本清单：<BaseURL>/ver.txt
//   资产目录：<BaseURL>/update/<平台资产名>
package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"open123go/internal/netx"
)

// DefaultBaseURL 线上版本清单默认地址。社区版默认留空＝**禁用**自动更新
//（商业官网的更新通道分发的是商业版安装包，社区版不得默认指向它）。
// 自托管社区想启用更新检查时，用环境变量 123GO_UPDATE_BASE 指向自己的
// 更新源（需提供 <base>/ver.txt 与 <base>/update/ 资产目录，格式见 docs/auto-update.md）。
const DefaultBaseURL = ""

// Info 描述一次升级检查结果。
type Info struct {
	Current   string `json:"current"`    // 本地版本（version.AppVersion）
	Latest    string `json:"latest"`     // 线上版本
	HasUpdate bool   `json:"has_update"` // 线上是否更新
	AssetURL  string `json:"asset_url"`  // 对应平台资产下载地址
	AssetName string `json:"asset_name"` // 资产文件名
	Notes     string `json:"notes"`      // 更新说明（可选）
	Checksum  string `json:"checksum"`   // 期望 sha256（可选，空表示不校验）
}

// PlatformKey 返回形如 "windows-amd64" / "linux-arm64" 的平台标识。
func PlatformKey() string { return runtime.GOOS + "-" + runtime.GOARCH }

func versionFile(base string) string { return strings.TrimRight(base, "/") + "/ver.txt" }
func assetBase(base string) string   { return strings.TrimRight(base, "/") + "/update/" }

// Check 拉取 base/ver.txt 并解析，比较本地版本 cur。
func Check(ctx context.Context, base, cur string) (*Info, error) {
	c := netx.NewClient(15 * time.Second)
	c.CheckRedirect = restrictRedirect
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, versionFile(base), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ver.txt 返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	return parseManifest(base, cur, string(body))
}

// restrictRedirect 拒绝跨主机重定向，防止更新包被劫持到任意主机。
func restrictRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("重定向次数过多")
	}
	if len(via) > 0 && req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("拒绝跨主机重定向（安全策略）")
	}
	return nil
}

func parseManifest(base, cur, text string) (*Info, error) {
	m := map[string]string{}
	notes := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "="); i > 0 {
			k := strings.TrimSpace(line[:i])
			v := strings.TrimSpace(line[i+1:])
			if k == "notes" {
				notes = v
				continue
			}
			m[k] = v
		} else if _, ok := m["version"]; !ok {
			// 裸版本号行：整行即版本
			m["version"] = line
		}
	}
	latest := m["version"]
	if latest == "" {
		return nil, fmt.Errorf("ver.txt 未包含版本号")
	}
	info := &Info{Current: cur, Latest: latest, Notes: notes}
	info.HasUpdate = CompareVersion(cur, latest) < 0
	if !info.HasUpdate {
		return info, nil
	}
	pk := PlatformKey()
	name := m[pk]
	if name == "" {
		name = defaultAssetName(pk)
	}
	info.AssetName = name
	info.AssetURL = assetBase(base) + name
	info.Checksum = m["sha256-"+pk]
	return info, nil
}

func defaultAssetName(pk string) string {
	switch {
	case strings.HasPrefix(pk, "windows"):
		return "123go-setup-" + pk + ".exe"
	case strings.HasPrefix(pk, "linux"):
		return "123go-" + pk + ".tar.gz"
	case strings.HasPrefix(pk, "darwin"):
		// macOS 资产统一打 tar.gz（免 zip CLI 依赖；运行时 Go 原生解压两种格式均可）。
		return "123go-" + pk + ".tar.gz"
	}
	return "123go-" + pk
}

// CompareVersion 比较语义化版本 a、b（缺省段补 0），返回 -1/0/1。
func CompareVersion(a, b string) int {
	pa, pb := splitVer(a), splitVer(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var xa, xb int
		if i < len(pa) {
			xa = pa[i]
		}
		if i < len(pb) {
			xb = pb[i]
		}
		if xa != xb {
			if xa < xb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func splitVer(s string) []int {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+ "); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		out = append(out, leadingInt(p))
	}
	return out
}

func leadingInt(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0
	}
	n, _ := strconv.Atoi(s[:i])
	return n
}

// Download 下载 url 到 dest（先写 .part 临时文件，完成后原子改名）。
// prog 为可选进度回调（已下载/总量，总量未知时为 -1）。
func Download(ctx context.Context, url, dest string, prog func(done, total int64)) error {
	c := netx.NewClient(0)
	c.CheckRedirect = restrictRedirect
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载返回 HTTP %d: %s", resp.StatusCode, url)
	}
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	total := resp.ContentLength
	var done int64
	buf := make([]byte, 32*1024)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		nr, er := resp.Body.Read(buf)
		if nr > 0 {
			nw, ew := f.Write(buf[:nr])
			if ew != nil {
				return ew
			}
			if nw != nr {
				return io.ErrShortWrite
			}
			done += int64(nw)
			if prog != nil {
				prog(done, total)
			}
		}
		if er == io.EOF {
			break
		}
		if er != nil {
			return er
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	return nil
}

// VerifyChecksum 校验 dest 的 sha256 是否等于 expect（expect 为空则跳过）。
func VerifyChecksum(dest, expect string) error {
	if expect == "" {
		return nil
	}
	f, err := os.Open(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, expect) {
		return fmt.Errorf("校验和不匹配：期望 %s 实际 %s", expect, got)
	}
	return nil
}

// Apply 应用已下载的资产：平台相关（见 update_windows.go / update_other.go）。
func Apply(path string) error {
	return applyAsset(path)
}

// ---- 解压（跨平台，供非 Windows 应用路径使用） ----

func extractTarGz(src, destDir string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	destDir = filepath.Clean(destDir)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Join(destDir, filepath.Clean(hdr.Name))
		if target != destDir && !strings.HasPrefix(target, destDir+string(os.PathSeparator)) {
			continue // 防目录穿越
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		}
	}
	return nil
}

func extractZip(src, destDir string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer r.Close()
	destDir = filepath.Clean(destDir)
	for _, zf := range r.File {
		target := filepath.Join(destDir, filepath.Clean(zf.Name))
		if target != destDir && !strings.HasPrefix(target, destDir+string(os.PathSeparator)) {
			continue
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, zf.Mode()); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, zf.Mode())
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}
