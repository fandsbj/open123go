# rdcli —— 内置屏幕采集的纯 Go 远程协助协议栈

> 目标：**受助机无需任何第三方服务**即可被远程查看与控制。屏幕采集、差分、编码、加密、
> 传输、信令、中继全部内置在 123go 内，纯 Go 零 CGO。
>
> 本包是**唯一**的屏幕协助实现。早先依赖「外部 VNC 服务 + 中继隧道 + noVNC 前端」与
> 「RDP(`nakagami/grdp`) 抓屏推流」的两条链路已整体删除。

## 约束（铁律）

- **纯 Go、零 CGO**。平台调用走 `golang.org/x/sys/windows`（Windows syscall）或
  `github.com/jezek/xgb`（Linux X11）/`golang.org/x/sys/unix`（Linux ioctl），**禁止 cgo**。
- 新增依赖必须纯 Go：`x/crypto/nacl`（crypto_box）、`google.golang.org/protobuf`
  （仅用 `encoding/protowire` 原语做手工编解码，免去 protoc）、`quic-go`、`kcp-go`。

## 架构（hbbs + hbbr 模式）

```
  受助机(host)                        信令 hbbs                      中继 hbbr                    操作员(viewer)
  ┌──────────┐   register(id,pubkey) ┌─────────┐   allocate(token) ┌──────────┐  relay(token)  ┌──────────┐
  │ Capturer │ ───────────────────▶ │ rendez- │ ◀──────────────── │  byte    │ ◀──────────── │  canvas  │
  │ Differ   │                       │ vous   │                   │  relay   │                │  +Link   │
  │ +Encoder │ ◀── relay token ──── │ server  │ ─── token ──────▶ │ (opt)    │ ────────────▶ │  +输入   │
  │ +NaClEnc │                       └─────────┘                   └──────────┘                └──────────┘
  └──────────┘                       ▲ 交换公钥 / P2P 候选
       传输层 Link 接口：QUIC / TCP / KCP（可插拔）。P2P 直连优先，失败走 hbbr 中继。
```

| 层 | 模块 | 职责 |
|---|---|---|
| 采集 | `capture.Capturer` | 统一接口；Windows GDI 虚拟桌面（默认，覆盖全部显示器、用 CreateDIBSection 免 GetDIBits）、Linux DRM/X11、headless 测试实现；DXGI 经 `RDCLI_CAPTURE=d3d` 可选启用 |
| 差分 | `codec.Differ` | 64×64 瓦片脏矩形检测 + 竖矩形合并；静止画面零输出 |
| 编码 | `codec.Encoder` | `deflate`（无损）/ `jpeg`（有损）；浏览器原生解码 |
| 协议 | `proto` | Protobuf 消息（Register/Relay/Frame/Input/Chat/Stats/Control）+ 手工 wire 编解码 |
| 加密 | `crypto.Session` | NaCl `crypto_box`（Curve25519 + XSalsa20 + Poly1305），握手交换公钥 |
| 传输 | `transport.Link` | Dial/Accept 抽象；QUIC / TCP / KCP 实现 |
| 信令 | `signal` (hbbs) | 设备注册、配对、分配中继 token、公钥与候选交换。鉴权由 `AuthPolicy{RequireAuth, SharedSecret, Creds}` 决定：`auth_mode` 为 `both`/`device` 时启用 `credential.go` 的设备凭据表（一次性注册码 `POST /api/enroll` 换 `c1.<id>.<secret>`，服务端只存 sha256，可单独吊销）；`RequireAuth=false` 时完全不校验（等价历史 `-auth` 为空）。`/api/health` **刻意不鉴权**（存活探测），`/api/verify` **需鉴权**（供客户端探活，能证明「凭证对」而不只是「服务在」） |
| 中继 | `relay` (hbbr) | 按 token 双向字节转发，加密在端到端（NaCl），中继不可见明文。`Server.AuthFunc` 由信令侧注入，与信令**共用同一 `AuthPolicy`**（不会出现「信令通过、中继被拒」）。握手 `RDRT2 <token> [<auth>]
` → 服务端回 `RDRT-OK` / `RDRT-ERR <原因>`；老前缀 `RDRT` 仍接受且**不应答**（不破坏未升级客户端）。握手行**逐字节读、不预读**——用 `bufio` 会把对端紧随其后的首个密文帧吞掉 |
| 打洞 | `p2p` | STUN RFC5389（兼容 `stun:host:port` 写法；未配置时用内置默认列表，STUN 阶段有总预算）+ UDP 打洞 + KCP ARQ（分片/重传/保序），双向探通才算通 |
| 通道选择 | `channel` | 中继优先建会话、两端上线后打洞、成功即热切换；不通则保持中继并说明原因 |
| 会话 | `session` | `HostSession` / `ViewerSession` + 自适应码率控制器（`rate.go`）+ 流畅度评分 |
| 编码 | `codec` | deflate / jpeg（纯 Go）+ h264 / h265 / vp9（浏览器 WebCodecs 桥，可硬件） |
| 注入 | `inject` | 操作员键鼠 → 本机 OS（Windows `SendInput` / Linux X11 `XTEST`；macOS 未实现）。探测结果含**原因**，供 UI 如实展示 |

## 消息流（端到端）

1. host 生成 NaCl 密钥对，向 hbbs `Register{id, pubkey}`。
2. viewer 输入 host 的 id，向 hbbs 请求配对 → hbbs 分配 `relay token`，把 host 的 pubkey 与 token 下发给 viewer。
3. 两端各自 `Link.Dial` 到 hbbr（或 P2P 直连），携带 token 完成配对。
4. 之后所有流量：`crypto.Session.Seal(proto.Marshal(Frame|Input|Chat|Stats|Control))` 经 Link 发送；中继只搬字节。

## 落地情况

- ✅ `crypto`：NaCl 握手 + 双向 Seal/Open，含往返测试。
- ✅ `proto`：`protowire` 实现各消息的合规编解码；`Frame` 保留 1-4 字段旧语义，5-10 为脏矩形增量，含往返与旧端兼容测试。
- ✅ `capture`：Capturer 接口 + 工厂；`headless`（测试/无桌面回退）、Windows GDI 虚拟桌面（默认，覆盖全部显示器，CreateDIBSection 直读像素，从根上消除「屏幕不全」与「GetDIBits 失败/getbit」）、Linux DRM-KMS（首选）+ X11（回退）；DXGI 桌面复制因 COM vtable 索引未真机校准且只复制首个输出（多显示器不全），默认关闭，可经 `RDCLI_CAPTURE=d3d` 启用；`HardwareAccelerated()` 如实上报。
- ✅ `codec`：瓦片差分（含缓冲复用、塌缩整帧、Reset 强制关键帧等边界用例）+ JPEG/deflate 编码器，含 13 个单测。
- ✅ `session`：`HostSession`/`ViewerSession` 端到端（含中继）、输入/对话双向、加入即请求关键帧、静态屏零发送、自适应码率控制器，含 20+ 单测。
- ✅ `inject`：Windows `SendInput`（绝对坐标鼠标 + set-1 扫描码键盘 + 扩展键前缀）；Linux X11 `XTEST FakeInput`（扫描码 → X11 keycode，主键区 +8、扩展键查 `extendedScans`）；macOS 未实现。不可用时返回**具体原因**（Wayland 会话 / DISPLAY 缺失 / X 连接失败 / 缺 XTEST），UI 原样展示。跨 windows+linux+darwin 六目标交叉编译通过。
- ✅ 坐标换算：采集与注入统一用**虚拟桌面**（含全部显示器）坐标系；`Injector.SetReference(实际发送帧尺寸)` + 后端 `screenSizer()` 返回虚拟桌面尺寸，二者相等则不做缩放；`MOUSEEVENTF_VIRTUALDESK` 让绝对坐标归一化覆盖整个虚拟桌面，鼠标才能落到正确的显示器上，避免「只在半屏游走/失灵」。发送尺寸随自适应分辨率变化时由 `HostSession.OnOutputSize` 实时同步，否则缩放后鼠标比例错位。
- ✅ `relay`(hbbr) / `signal`(hbbs) / `transport`(TCP/QUIC/KCP) / `p2p`(STUN+打洞)，均含单测。
- ✅ `cmd/123go-relay` 实跑 HTTP 信令（401/auth）+ TCP 配对字节流转发实测。
- ✅ 口令不匹配**可诊断**：信令侧 401 映射为可操作错误（指明改 `rdcli.auth`）；中继侧回 `RDRT-ERR <原因>` 并记 warn 日志，不再静默断开。

## 待真机验证（沙箱/无头环境无法覆盖）

- DXGI / DRM-KMS 的**真实像素**输出需在带图形会话的 Windows/Linux 上人工验证；
  沙箱内 headless 采集器只能验证协议链路。
- 键鼠注入的真实手感（需要真实桌面）；Linux 侧还需在 Xorg 会话真机验证 XTest 落点与键盘映射。
- P2P 打洞在对称 NAT 下的成功率（需真实网络）。
