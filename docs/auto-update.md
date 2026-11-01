# open123go（社区版）客户端在线升级说明

> 适用版本：社区版客户端（版本号 `AppVersion` 由 `internal/version` 提供）。
> 配套实现：`internal/update` 包（检查/下载/校验/解压/应用）+ `update_flow.go`（主包编排）+ `web/tray.html`（浮窗入口）。
>
> **社区版默认无更新源**：`internal/update.DefaultBaseURL` 为空，托盘「检查更新」会提示
> 未配置。需要在线升级能力的自托管社区，请按本文 §1 部署自己的更新源并用
> 环境变量 `123GO_UPDATE_BASE` 指向它。（商业版的更新源不适用于社区版。）

---

## 1. 概述

客户端在以下时机检查线上版本：

- **启动静默检查**：进程启动后自动检查一次，受 **24 小时冷却** 限制（状态文件 `update-check.json`，避免每次启动都弹 UAC / 通知）。
- **用户主动检查**：托盘菜单「检查更新…」、WebUI 浮窗「检查更新」按钮。

检查逻辑：拉取线上 `ver.txt` 的版本号，与本地 `version.AppVersion` 比较（语义化版本比较）。**仅当线上版本大于本地版本时**，才到 `update/` 目录下载对应平台的软件并安装。

默认更新源：**空（禁用）**。设置环境变量 `123GO_UPDATE_BASE` 指向自有更新服务器后启用
（例如 `https://update.example.com/123go`）。更新源需提供：

- `<base>/ver.txt`：纯文本最新版本号（如 `v0.1.0`）
- `<base>/update/<平台资产>`：对应平台安装包（文件名见 §4 资产命名）

---

## 2. 版本号约定

| 概念 | 含义 | 示例 |
| --- | --- | --- |
| `AppVersion`（市场版本号） | 在线升级比较用的版本，**每次发版必须递增** | `2026.10.1` |
| `Build`（构建哈希） | `git describe` 注入的短哈希，仅用于页面显示 / 排障 | `d17e546` |

- `AppVersion` 由构建脚本经 `-ldflags "-X 123go/internal/version.AppVersion=$APPVER"` 注入（`APPVER` 取自最新 git tag，如 `stable-20261001` → `2026.10.1`）。
- 未注入时回退 `1.0.0`。
- **比较规则（语义化，缺段补 0，按整数逐段比较）**：
  - `2026.10.1 < 2026.10.2` ✅
  - `2026.10.2 < 2026.10.10`（10 > 2）✅
  - `1.0 < 1.0.1` ✅
  - `v1.2.3` 与 `1.2.3` 等价（忽略前缀 `v` 与构建后缀 `-xxx`）。

> 注意：不要把 `Build`（git 哈希）当作升级依据——哈希不具单调性，必须用 `AppVersion`。

---

## 3. 服务端目录布局

更新源根地址记为 `<BASE>`，约定：

```
<BASE>/ver.txt              # 版本清单（必须）
<BASE>/update/<资产名>       # 各平台安装包 / 压缩包
```

### 3.1 ver.txt 格式（KEY=VALUE，`#` 开头为注释）

| 键 | 必填 | 说明 |
| --- | --- | --- |
| `version` | 是 | 线上版本号，如 `2026.10.2` |
| `notes` | 否 | 更新说明，原样推送给用户 |
| `windows-amd64` | 否 | 该平台资产文件名 |
| `windows-386` | 否 | 同上 |
| `windows-arm64` | 否 | 同上 |
| `linux-amd64` | 否 | 同上 |
| `linux-arm64` | 否 | 同上 |
| `darwin-amd64` | 否 | 同上 |
| `sha256-windows-amd64` | 否 | 对应资产的 sha256（建议填写，开启完整性校验） |
| `sha256-<平台>` | 否 | 同上，逐平台 |

平台标识 = `操作系统-GOARCH`，即 `windows-amd64` / `windows-386` / `windows-arm64` / `linux-amd64` / `linux-arm64` / `linux-loong64` / `darwin-amd64` / `darwin-arm64`。

**缺失平台资产名时的默认命名**（客户端兜底，不依赖 ver.txt 写全）：

| 平台 | 默认资产名 |
| --- | --- |
| windows-* | `123go-setup-<平台>.exe` |
| linux-* | `123go-<平台>.tar.gz` |
| darwin-* | `123go-<平台>.tar.gz`（macOS 资产统一打 tar.gz，免 zip CLI 依赖；运行时 Go 原生解压两种格式均可） |

> 建议 ver.txt **显式写出每个平台的资产名 + sha256**，避免命名不一致导致下载 404。

### 3.2 示例 ver.txt

```
# 123go 在线升级版本清单
version=2026.10.2
notes=修复若干稳定性问题；新增在线升级入口
windows-amd64=123go-setup-windows-amd64.exe
sha256-windows-amd64=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
windows-386=123go-setup-windows-386.exe
sha256-windows-386=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae
windows-arm64=123go-setup-windows-arm64.exe
sha256-windows-arm64=fcde2b2edba56bf408601fb721fe9b5c338d10ee429ea04fae5511b68fbf8fb9
linux-amd64=123go-linux-amd64.tar.gz
sha256-linux-amd64=...
linux-arm64=123go-linux-arm64.tar.gz
sha256-linux-arm64=...
linux-loong64=123go-linux-loong64.tar.gz
sha256-linux-loong64=...
darwin-amd64=123go-darwin-amd64.tar.gz
sha256-darwin-amd64=...
darwin-arm64=123go-darwin-arm64.tar.gz
sha256-darwin-arm64=...
```

对应的文件树（`/var/www/123go/` 下）：

```
123go/
├── ver.txt
└── update/
    ├── 123go-setup-windows-amd64.exe
    ├── 123go-setup-windows-386.exe
    ├── 123go-setup-windows-arm64.exe
    ├── 123go-linux-amd64.tar.gz
    ├── 123go-linux-arm64.tar.gz
    ├── 123go-linux-loong64.tar.gz
    ├── 123go-darwin-amd64.tar.gz
    └── 123go-darwin-arm64.tar.gz
```

---

## 4. 客户端行为

```
启动 / 点击检查
      │
      ▼
GET <BASE>/ver.txt
      │
      ▼
解析 version / notes / 平台资产名 / sha256
      │
      ▼
CompareVersion(AppVersion, 线上版本)
      │
      ├── 不大于 → 已是最新（仅通知）
      │
      └── 大于   → GET <BASE>/update/<资产名>
                    │
                    ▼
                 下载到 临时目录（先写 .part，完成原子改名）
                    │
                    ▼
                 校验 sha256（若 ver.txt 提供）
                    │
                    ├── 失败 → 删除临时文件 + 报错
                    │
                    ▼
                 应用（按平台）
```

### 4.1 各平台「应用」差异

| 平台 | 应用方式 |
| --- | --- |
| **Windows** | `DETACHED_PROCESS` 启动 InnoSetup 安装包（升级模式），随后父进程退出释放被占用的旧 `123go.exe`；安装包以**相同 AppId** 覆盖升级并保留用户配置。最稳妥，首选路径。 |
| **Linux / macOS** | 把 `tar.gz` 解压到临时子目录，取出其中 `123go` 可执行文件**改名覆盖当前 `exe` 路径**（Linux 允许覆写运行中的可执行文件，内核在旧进程退出前仍持有原 inode），随后 `syscall.Exec(exe, …)` 用新文件**原地重启**自身。假定便携安装（二进制位于用户可写目录）。若安装到系统目录（如 `/usr/local/bin`），需以具备写权限的用户运行客户端，否则覆盖会失败并提示「覆盖可执行文件失败」。 |

### 4.2 安全设计

- **HTTPS**：默认走 `https://`；自签名证书需在服务器正确配置。
- **拒绝跨主机重定向**：下载客户端仅跟随同源重定向，防止更新包被劫持到任意主机。
- **sha256 校验**：ver.txt 提供 `sha256-<平台>` 时，下载完成后强制校验；不匹配直接丢弃并告警。
- **建议**：生产环境务必为 ver.txt 与 `update/` 开启 HTTPS，并填写各平台 sha256。

### 4.3 环境变量

| 变量 | 作用 |
| --- | --- |
| `123GO_UPDATE_BASE` | 更新源地址（如 `https://update.example.com/123go`）。**社区版留空则禁用更新检查**（托盘会提示未配置）。 |

---

## 5. 构建集成

在线升级清单 `dist/update/ver.txt` 由一个**共享脚本** `scripts/gen_update_manifest.sh` 统一生成。它扫描 `dist/update/` 下所有已知资产名（见 §3.1），为每个已存在资产写出 `<平台>=文件名` 与 `sha256-<平台>=校验和`，并在首部写出 `version=` / `notes=`。

> 设计要点：两个构建脚本都只往 `dist/update/` 放各自负责的资产（Windows 安装包 / Linux·macOS 的 tar.gz），最后都调用同一个 `gen_update_manifest.sh`。因此**无论先跑哪个、各跑一次还是都跑**，最后一次生成都能得到「当前 `dist/update/` 下所有资产」的完整清单，不会出现「Windows 脚本写的清单里丢了 linux/darwin」或「两份 ver.txt 互相覆盖」的问题。

### 5.1 Windows 客户端（`scripts/build_windows_dist.sh`）

- ldflags 注入 `AppVersion`（`-X 123go/internal/version.AppVersion=$APPVER`）。
- 安装包构建完成后，复制各架构安装包为稳定命名 `123go-setup-windows-<arch>.exe` 到 `dist/update/`，随后调用 `gen_update_manifest.sh` 生成 `dist/update/ver.txt`（含 `version=$APPVER` 与**真实 sha256**）。

### 5.2 Linux / macOS 资产（`scripts/build_all.sh`）

- ldflags 注入 `AppVersion`（同 §5.1）。
- 全平台交叉编译完成后，把 Linux / macOS 客户端二进制打成 `dist/update/123go-<平台>.tar.gz`（归档顶层固定为名为 `123go` 的可执行文件，供升级时覆盖 `exe`），随后调用同一个 `gen_update_manifest.sh` 生成 `dist/update/ver.txt`。
- 若此前已跑过 `build_windows_dist.sh`，`dist/update/` 里已有 Windows 安装包，`gen_update_manifest.sh` 会一并纳入，产出**全平台**完整清单。

```bash
# 仅编客户端：SKIP_SERVER=1（服务端/中继暂不打包）
./scripts/build_all.sh bin/release -r        # 产出全平台二进制 + dist/update/ 资产与清单
# 上传（把 dist/update/ 整目录上传到 <BASE>/，ver.txt 与 update/ 同级）：
rsync -az dist/update/ user@server:/var/www/123go/
```

### 5.3 一次完整发版

若同时发布 Windows 与 Linux/macOS，建议顺序：

```bash
./scripts/build_windows_dist.sh              # 产出 Windows 安装包 + dist/update/（仅 Windows 资产）
./scripts/build_all.sh bin/release -r        # 追加 Linux/macOS 资产，最后 gen_update_manifest.sh 产出全平台 ver.txt
# 此时 dist/update/ 含全部 8 个资产 + ver.txt
rsync -az dist/update/ user@server:/var/www/123go/
```

---

## 6. 入口 / 调试端点

| 入口 | 说明 |
| --- | --- |
| 托盘菜单「检查更新…」（SNI 托盘路径：Windows / macOS / 多数 Linux） | 手动检查并立即下载安装 |
| WebUI 浮窗「检查更新」按钮（`web/tray.html`，覆盖无 SNI 托盘平台：linux arm64 / 386 / 浮窗兜底） | 调用下方 HTTP 端点 |
| `GET /api/update/check` | 返回 `{current,latest,has_update,asset_url,asset_name,notes,checksum}` |
| `POST /api/update/apply` | 检查后异步下载安装，立即返回 `{has_update,started,latest,asset_url}` |

本地调试可临时指向测试服务器：

```powershell
# Windows
set 123GO_UPDATE_BASE=https://test.example.com/123go
# 启动 123go 后点「检查更新」
```

---

## 7. 故障排查

| 现象 | 可能原因 | 排查 |
| --- | --- | --- |
| 检查更新一直失败 | 网络 / DNS（国产 OS 已走 `netx` 兜底）/ `ver.txt` 404 | 看 `123go.log` 的 `[update]` 行；浏览器直访 `<BASE>/ver.txt` 是否 200 |
| 提示已是最新但线上已出新 | `AppVersion` 未递增 / 版本格式异常 | 确认发版时 `AppVersion` 已 bump；`ver.txt` 版本为纯语义化（勿混哈希） |
| 下载进度卡住 / 失败 | 跨主机重定向被拒、磁盘空间不足、TLS 证书问题 | 日志 `下载返回 HTTP xxx`；确认服务器未把 `/update/` 跳到别的域名 |
| 校验失败 | 资产被篡改 / ver.txt 的 sha256 写错 | 重新计算 `sha256sum` 并核对 |
| Windows 点了没反应 | UAC 被拒 / 杀软拦截 / 旧进程未释放 | 以管理员运行安装包手动验证；确认 `doQuit` 已退出旧进程 |
| 24h 内不自动弹更新 | 静默冷却生效 | 删除 `update-check.json` 或手动点「检查更新」 |

---

## 8. deb 安装用户的在线升级说明

通过 `tools/package_deb.sh` 打出的 deb 把二进制安装到 `/usr/bin/123go`（**root 所有**），
三架构真实二进制位于 `/opt/123go/bin/`。这与「便携解压式」的 tar.gz 升级包不同，存在已知限制：

- **内置在线升级在普通用户下会失败**：下载 tar.gz 后覆盖 `argv[0]`（即 `/usr/bin/123go`）
  时因无写权限，`os.Rename` 报 `permission denied`，升级中止。
- **deb 用户正确升级方式**：从你的社区版发布渠道（如 Gitee Releases 或自有更新源的
  `update/` 目录）下载新 `open123go_<版本>_all.deb`，执行
  `sudo apt install ./open123go_<新版本>_all.deb`；postinst 按 `uname -m` 重新选架构二进制
  覆盖 `/usr/bin/open123go`，用户配置与数据不丢。
- **版本一致性**：deb 的 `Version` 与二进制内 `AppVersion` 均取自 `stable-*` tag
  （如 `stable-20261001 → 2026.10.1`），与线上 `ver.txt` 同源，不会误判/漏判更新。
- **后续增强（本期未做）**：让升级流程在检测到 `/usr/bin` 不可写时自动 `pkexec`/`sudo`
  提权，或把二进制改装到用户可写目录，以实现 deb 用户的一键内置升级。

## 9. 示例 nginx 配置（参考）

```nginx
server {
    listen 443 ssl;
    server_name update.example.com;

    # 把 /123go/ 映射到站点根下的 123go/ 目录：
    #   文件: /var/www/123go/ver.txt
    #         /var/www/123go/update/*.exe|*.tar.gz
    location /123go/ {
        root /var/www;
        autoindex off;

        # ver.txt 禁止缓存，保证版本即时生效
        location = /123go/ver.txt {
            add_header Cache-Control "no-store";
        }
        # 资产可缓存
        location /123go/update/ {
            add_header Cache-Control "public, max-age=3600";
        }
    }
}
```

---

## 10. 发版清单（Checklist）

1. 在仓库打新 tag（如 `stable-20261002`）→ 构建脚本据此生成新 `AppVersion`（务必比上版大）。
2. 跑 `build_windows_dist.sh` 产出 Windows 安装包与 `dist/update/`（放入 Windows 资产，生成 ver.txt）。
3. 跑 `build_all.sh bin/release -r` 产出 Linux / macOS 资产并追加进 `dist/update/`，最后由 `gen_update_manifest.sh` 生成**全平台** ver.txt（含各平台真实 sha256）。
4. 核对 `dist/update/ver.txt`：`version` 已更新、8 个平台资产行齐全（windows×3 / linux×3 / darwin×2）。
5. 整体上传 `dist/update/` 到服务器 `<BASE>/`（ver.txt 与 update/ 同级）。
6. 验证：旧版本客户端启动后能否检测到新版本并成功升级（Windows 走安装包；Linux/macOS 解压覆盖后重启）。
