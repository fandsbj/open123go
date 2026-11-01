#!/usr/bin/env bash
# open123go 社区版 —— 纯 Go 跨平台运维助手
# Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
# Author: fanmateds@163.com
# SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

# open123go 一键构建发布脚本：产出所有平台二进制 + 压缩包到 dist/
#
# 用法：
#   ./tools/build_release.sh              # 构建全部平台
#   ./tools/build_release.sh windows      # 仅 Windows 客户端
#   ./tools/build_release.sh linux        # 仅 Linux（客户端 + relay）
#   VERSION=v1.0.0 ./tools/build_release.sh
#
# 说明：
#   - 零 CGO，纯交叉编译，无需任何目标平台工具链；
#   - Windows 客户端加 -H windowsgui（无控制台黑窗）；开发调试用普通 `go build` 即可
#     （已内置 SetConsoleOutputCP(65001)，控制台中文日志不乱码）；
#   - linux/arm64 与 loong64 面向国产 OS（麒麟/统信 UOS/龙芯）。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST="$ROOT/dist"
VERSION="${VERSION:-$(git -C "$ROOT" describe --tags --always 2>/dev/null || echo dev)}"
LDFLAGS_GUI="-s -w -H windowsgui"

mkdir -p "$DIST"

build() { # build <os> <arch> <output> <dir> [ldflags]
    local goos="$1" goarch="$2" out="$3" dir="$4" ld="${5:-}"
    echo "==> build $goos/$goarch -> $out"
    (cd "$ROOT" && CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
        go build -trimpath -tags nofakecgo ${ld:+-ldflags "$ld"} -o "$DIST/$out" "./$dir")
}

case "${1:-all}" in
    windows)
        build windows amd64 "open123go-${VERSION}-windows-amd64.exe" . "$LDFLAGS_GUI"
        build windows arm64 "open123go-${VERSION}-windows-arm64.exe" . "$LDFLAGS_GUI"
        ;;
    linux)
        build linux amd64 "open123go-${VERSION}-linux-amd64" . ""
        build linux arm64 "open123go-${VERSION}-linux-arm64" . ""
        build linux loong64 "open123go-${VERSION}-linux-loong64" . ""
        build linux amd64 "123go-relay-${VERSION}-linux-amd64" cmd/123go-relay
        build linux arm64 "123go-relay-${VERSION}-linux-arm64" cmd/123go-relay
        ;;
    all)
        "$0" windows
        "$0" linux
        build darwin amd64 "open123go-${VERSION}-darwin-amd64" . ""
        build darwin arm64 "open123go-${VERSION}-darwin-arm64" . ""
        ;;
    *) echo "未知目标: $1（可选 windows|linux|all）"; exit 1 ;;
esac

# 附带部署示例、README 与许可文件到 dist，方便分发（GPLv3 分发须附带许可文本）
cp "$ROOT/deploy/123go-relay.example.yaml" "$DIST/" 2>/dev/null || true
cp "$ROOT/README.md" "$DIST/" 2>/dev/null || true
cp "$ROOT/LICENSE" "$DIST/" 2>/dev/null || true
cp "$ROOT/COMMERCIAL_LICENSE.md" "$DIST/" 2>/dev/null || true
cp "$ROOT/CLA.md" "$DIST/" 2>/dev/null || true

echo "---- 产物清单 ----"
ls -lh "$DIST" | grep -v '^total' || true
echo "完成：dist/  (VERSION=${VERSION})"
