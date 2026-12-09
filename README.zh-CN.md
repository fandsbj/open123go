# open123go —— 纯 Go 跨平台运维助手（社区版）

[English](README.md)

> **版本定位**：本仓库是 123go 的**社区版（Community Edition）**——免费、无注册、无任何收费功能，
> 面向个人开发者与小型团队自托管使用。需要账户体系、计费运营、长期会话、AI 诊断等完整能力的，
> 请使用**商业版**（见文末「商业版与社区版对比」）。

> **商业版**：带账户体系、计费运营、远程协助长期密码（固定会话）、AI 运维诊断的完整商业版，
> 提供开箱即用的 Windows 安装包与官方托管服务，下载地址：
> **https://www.123life.com.cn/123go/index.html**

open123go 是 123go 运维助手的**社区版**：**纯 Go、零 CGO、单二进制**的跨平台远程运维工具，
带托盘常驻与内嵌 WebView 界面。部署形态极简：

```
┌─────────────┐         ┌──────────────────┐
│  123go 客户端 │──信令──▶│   123go-relay     │
│ （SSH/SFTP/  │──中继──▶│ hbbs 信令 + hbbr  │
│  远程协助 UI）│  P2P直连 │   （一台公网机）    │
└─────────────┘         └──────────────────┘
      两台各装一个 123go，中间只需一台公网机跑 123go-relay
```

- **不需要用户注册**：没有账户体系、没有计费、没有后台——远程协助用共享口令或一次性注册码配对即可。
- 服务端**只要 123go-relay** 一个进程（信令 + 中继），客户端 123go 自带全部前端界面。

## 功能总览

| 模块 | 能力 |
|------|------|
| 📡 SSH 终端 | 多会话标签、断线自愈（5s 保活 + 自动重连）、known_hosts 指纹校验、SOCKS5/HTTP 代理、书签凭据本地加密 |
| 📂 SFTP 文件传输 | 双栏浏览、拖拽互传、断点续传、批量删除/重命名/改权限、程序内剪贴板（跨会话复制/剪切）、右键「**文本打开**」（不落盘快速查看远端文本，最多前 2 MiB，二进制自动拒绝） |
| 🖥️ 远程协助 | 屏幕共享 + 键鼠注入 + 双向文件传输 + 对话；帧差分 + 自适应码率；**P2P 打洞优先**（超时 10s 自动回落中继）；端到端加密；仅临时会话（会话 ID 每次随机生成、用后作废） |
| 🔐 安全 | 凭据 AES-256-GCM 加密落盘（Windows DPAPI / 0600 密钥文件 / 口令派生）、运维审计日志、中继接口限流 |

### 与商业版（123go）的差异

| 能力 | 商业版 | 社区版（本仓库） |
|------|--------|------------------|
| SSH 终端 / SFTP 文件传输 | ✅ | ✅ 完整保留 |
| 远程协助（临时会话，P2P + 中继） | ✅ | ✅ 完整保留 |
| SSH 性能监测（付费产品 ssh_monitor） | ✅ | ❌ 商业版专属 |
| 账户注册登录 / 计费 / 微信支付 / 管理后台 | ✅ | ❌ 整体移除 |
| 远程协助长期密码（固定会话，付费） | ✅ | ❌ 不提供，仅临时会话 |
| AI 运维诊断 | ✅ | ❌ 整体移除 |
| 部署形态 | relay + 账户服务端 | **仅 relay** |

## 目录结构

```
open123go/
├── main.go / *.go          # 客户端主程序（托盘 + WebView + 本地 HTTP 服务）
├── cmd/123go-relay/        # 远程协助服务端（hbbs 信令 + hbbr 中继，单进程双角色）
├── internal/
│   ├── app/                # 客户端本地 HTTP API（终端/SFTP/远程协助/审计）
│   ├── sshx/               # SSH/SFTP 会话管理（断线自愈）
│   ├── rdcli/              # 远程协助协议栈（capture/codec/crypto/p2p/relay/session/inject）
│   ├── config/ secret/     # 配置持久化与凭据加密封套
│   ├── netx/               # 多源 DNS 解析兜底（国产 OS UDP DNS 被拦场景）
│   └── ...
├── web/                    # 前端（单页内嵌：index/remote/tray）
├── assets/ winres/         # 图标与 Windows 版本资源
├── deploy/                 # relay 脱敏示例配置
└── docs/                   # 架构与使用文档
```

## 一、构建

依赖：Go ≥ 1.26（零 CGO，无需 C 工具链，可任意交叉编译）。

**一键构建全平台产物**（推荐，输出到 `dist/`）：

```bash
./tools/build_release.sh                  # 全部平台（windows/linux/darwin 客户端 + relay）
VERSION=v1.0.0 ./tools/build_release.sh   # 指定版本号
./tools/build_release.sh windows          # 仅 Windows
```

**手动构建**：

```bash
# 客户端
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags "-s -w -H windowsgui" -o open123go.exe .
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -o open123go-linux .
CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -o open123go-arm64 .
CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -o open123go .
CGO_ENABLED=0 GOOS=linux   GOARCH=loong64 go build -o open123go-loong64 .

# 服务端（在公网服务器上构建或交叉编译）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o 123go-relay ./cmd/123go-relay

# 测试（integration 套件内置真实 SSH 服务器，全流程验证 SSH/SFTP）
go test ./...
go test -tags integration ./internal/app/
```

说明：

- `-tags nofakecgo` 对 darwin 交叉编译是必须的；发布脚本已统一带上。
- Windows 发布版用 `-H windowsgui` 隐藏控制台黑窗；**开发者直接 `go build` 的版本也无需
  担心**——程序启动时会自动把控制台输出切到 UTF-8（`SetConsoleOutputCP(65001)`），
  中文日志不会乱码。
- Windows 桌面用系统自带 WebView2；Linux 桌面依赖 GTK3/WebKitGTK（缺失时自动回退系统浏览器
  UI，arm64 Linux 默认走浏览器兜底以保证稳定）。

## 二、部署 123go-relay（唯一的服务端）

准备一台有公网 IP 的 Linux 服务器，放行防火墙/安全组：**443/TCP**（nginx 反代信令）、**18443/TCP**（中继直连）。

### 1. 最简部署（不用 nginx，先跑通）

```bash
scp 123go-relay relay.example.com:/opt/open123go/
ssh relay.example.com
cd /opt/open123go
# 直接用命令行参数启动（配置文件可省略）：
./123go-relay \
  -listen tcp://0.0.0.0:18443 \
  -signal-addr :18080 \
  -auth "$(openssl rand -hex 24)" \
  -relay-url "relay.example.com:18443"
```

- `-auth`：**共享口令**（方式一）。启动后记下它，客户端要用。
- 不传 `-auth` 时为注册码模式（方式二）：首次启动会在日志打印一次性注册码
  （形如 `ABCD-EFGH-IJKL-MNPQ`，24 小时内有效）。

### 2. 生产部署（nginx 终止 TLS，推荐）

```bash
cp deploy/123go-relay.example.yaml 123go-relay.yaml
vi 123go-relay.yaml   # 改 relay_url / auth / state_file
./123go-relay -config 123go-relay.yaml
```

nginx 参考配置（信令走 HTTPS 443，中继 18443 直连不过 nginx）：

```nginx
server {
    listen 443 ssl;
    server_name relay.example.com;
    ssl_certificate     /etc/letsencrypt/live/relay.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/relay.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:18080;   # hbbs 信令
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_read_timeout 300s;             # 信令长轮询，别设太短
    }
}
```

systemd 常驻示例：

```ini
# /etc/systemd/system/open123go-relay.service
[Unit]
Description=open123go relay (hbbs + hbbr)
After=network.target

[Service]
ExecStart=/opt/open123go/123go-relay -config /opt/open123go/123go-relay.yaml
Restart=always
RestartSec=3
User=relay
StateDirectory=open123go

[Install]
WantedBy=multi-user.target
```

### 3. 鉴权方式说明（免注册，两种任选）

| 方式 | 服务端 | 客户端 | 适用 |
|------|--------|--------|------|
| **共享口令**（推荐） | `-auth <口令>` 或 yaml `auth:` | 「连接设置」填同一串口令 → 保存 → 点「用共享口令激活本机」 | 团队/个人长期使用，客户端自助换发专属设备凭据，可单独吊销 |
| **一次性注册码** | 不配 auth；启动日志打印，或 `POST /api/enroll/issue` 签发 | 「连接设置」填注册码 → 点「用注册码激活」 | 不想分发口令、临时给某人用 |

> 两种方式激活后，本机都会拿到专属**设备凭据**（`c1.<id>.<secret>`，加密落盘），
> 之后的连接不再需要口令/注册码本身。

## 三、客户端使用

### 1. 首次启动与连接设置（远程协助）

1. 启动 `open123go`，进入「**远程协助**」标签页。
2. 点页首「**信令: …**」徽标，打开「**连接设置**」：
   - **信令地址**：`https://relay.example.com`（最简部署无 nginx 时填 `http://relay.example.com:18080`）；
   - **中继地址**：`relay.example.com:18443`（最简部署填 `relay.example.com:18443`）；
   - **共享口令**：填服务端 `-auth` 的同一串（或留空，改用注册码）；
   - 点「**保存设置**」，再点「**用共享口令激活本机**」（或填注册码点「用注册码激活」）。
3. 徽标变绿（「信令: 已连接 · 凭据已校验」）即配置完成。

也可直接改 `~/.123go/config.json`（`rdcli.signal_url` / `rdcli.relay_url` / `rdcli.auth`），效果相同。

### 2. SSH 终端 / SFTP

1. 「连接会话管理」新建书签（主机/端口/用户/密码或私钥，支持 SOCKS5/HTTP 代理），或点会话栏「＋」直连。
2. 终端多标签并行；断线自动重连（圆点：绿=已连接 / 黄=重连中 / 红=已断开，红色后点「重连会话」一键恢复）。
3. 切到「**文件传输**」：左右双栏拖拽互传（本机→远端=上传，远端→本机=下载），支持断点续传；
   右键远端文件可「**文本打开**」直接查看配置/日志（只读，最大 2 MiB）。

### 3. 远程协助（受助机 ⇄ 操作员）

**受助机（被控端）**：远程协助页「受助机 · 共享本机屏幕」→ 点「**开始共享**」→
把界面上显示的「**机器码 + 会话 ID**」发给操作员（可点「复制配对信息」）。会话 ID 每次随机生成、
共享结束即作废。

**操作员（控制端）**：远程协助页「操作员 · 接入协助」→ 填对方机器码 + 会话 ID → 「**接入**」。
连上后可全屏观看、键鼠操作（受助机可勾选关掉键盘/鼠标）、双向传文件、文字对话。

> P2P 说明：两端优先尝试 UDP 打洞直连（快、不占服务器带宽），10 秒打不通自动走服务器中继。
> 两端都显示「通道: P2P 直连 / 服务器中继」徽标，一眼分清当前链路。

### 4. 配置文件位置

| 内容 | 路径 |
|------|------|
| 客户端配置（书签/rdcli/主题） | `~/.123go/config.json`（凭据字段加密） |
| 本地数据库（审计/会话） | `~/.123go/123go.db` |
| known_hosts | `~/.123go/known_hosts` |
| relay 状态（注册码/已激活设备） | 服务端 `state_file`（默认 `/var/lib/open123go/state.json`） |

## 四、常见问题

- **客户端连不上信令？** 页首「信令」徽标点击打开「连接设置」核对地址；确认服务器安全组放行
  443（或 18080）与 18443。
- **提示「口令不匹配」？** 「连接设置」里的共享口令必须与 relay 的 `-auth` 完全一致；改完保存后
  重新「用共享口令激活本机」。
- **画面卡但没断？** 优先看两端「通道」徽标：P2P 直连受 NAT 影响时自动回落中继；也可在
  `config.json` 里把 `rdcli.p2p` 设为 `false` 强制走中继做对照。
- **国产 OS（麒麟/统信）连不上？** 内置多源 DNS 兜底（系统解析 → Go 解析 → 公共 DNS over TCP）
  应对 UDP DNS 被拦场景；arm64 上默认浏览器兜底 UI，稳定性优先。
- **Windows 直接 `go build` 后运行出现控制台黑窗/中文乱码？** 黑窗用 `-H windowsgui` 消除；
  中文日志乱码已由程序内置的 `SetConsoleOutputCP(65001)` 自动修复（v0.1.0 起）。
- **开机自启？** Windows 安装版自带；Linux 可用 systemd user service 或桌面自启目录
  （程序已内置 `123go.desktop` 支持）。

## 五、验证记录（v0.1.0 发布前实测）

| 验证项 | 结果 |
|--------|------|
| 编译矩阵：windows/amd64+arm64、linux/amd64+arm64+loong64、darwin/amd64+arm64 客户端；linux/amd64+arm64 relay | ✅ 9/9 通过 |
| `go vet ./...` | ✅ 干净（无警告） |
| 单元 + 集成测试（含真实 SSH/SFTP 服务器全流程：终端/SFTP 上传下载续传/删改权限/文本打开/断线自愈） | ✅ 全部通过 |
| relay 真实启动冒烟：一次性注册码打印、`/api/health` 200、`/api/verify` 正确口令 200 / 无凭据 401、频控生效 | ✅ 通过 |
| 客户端真实启动冒烟（隔离配置目录）：DPAPI 加密启用、WebUI 伺服、浏览器编码桥（h264/vp9）就绪 | ✅ 通过 |
| 远程协助链路冒烟：保存连接设置 → 共享口令自助激活 → 信令实测 verified → 开始共享（机器码/会话 ID 生成）→ 状态轮询 active → 停止共享 | ✅ 全链路通过 |
| 发布脚本 `tools/build_release.sh` 产物 + `-H windowsgui` 版本真实运行 | ✅ 通过 |

## 六、商业版与社区版对比

- **社区版**（本仓库）：SSH 终端 / SFTP / 远程协助核心能力，免注册、自托管，GPLv3 开源 + 商业双许可。
- **商业版 123go**：在开源能力之上提供账户体系、计费运营后台、远程协助长期密码（固定会话）、
  AI 运维诊断、Windows 安装包与官方托管服务，适合开箱即用与团队商业化运营。
  **下载地址：https://www.123life.com.cn/123go/index.html**
- **商务联系（商业许可 / OEM / SaaS 授权）**：fanmateds@163.com

## 七、开源协议与商用许可（双许可）

123go 采用**双许可（Dual Licensing）**模式（详见 [LICENSE](LICENSE)）：

| 路径 | 适用场景 | 核心义务 |
|------|----------|----------|
| **GPLv3 开源许可** | 内部使用、开源项目、愿意开源衍生作品 | 分发衍生作品时必须以 GPLv3 开放源代码；内部使用不触发 |
| **商业许可** | 闭源分发、SaaS/托管服务、OEM、去除品牌、需要商业保证 | 与许可方签署《123go 商业许可协议》（[COMMERCIAL_LICENSE.md](COMMERCIAL_LICENSE.md)），无开源义务 |

- 无法满足 GPLv3 开源义务又希望商用的，请先联系获取商业许可：**fanmateds@163.com**。
- 向本项目贡献代码前请阅读并同意 [CLA.md](CLA.md)（贡献者许可协议）——双许可模式要求
  贡献授予再许可权，否则贡献无法纳入商业许可版本。
- 随源码分发的第三方组件（终端库 xterm.js 等）保留各自原始许可，
  见 [THIRD_PARTY.md](THIRD_PARTY.md)。
- "123go" / "open123go" 名称、Logo 及商标不属于本许可授予范围。
