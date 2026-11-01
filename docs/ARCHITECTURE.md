# 123go 远程协助架构（rdcli）

> 纯 Go 零 CGO 远程协助协议栈。设计目标：受助机**无需本地 VNC/RDP**，端到端加密，
> 传输可选（中继/QUIC/KCP/P2P），信令与中继独立可部署，整体**流畅优先**。

## 分层

| 层 | 包 | 职责 |
|---|---|---|
| 采集 | `internal/rdcli/capture` | 平台屏幕采集 → RGBA 像素。Windows DXGI（D3D11）→ 失败回退 GDI；Linux DRM-KMS 哑缓冲 mmap → 失败回退 X11；另有 headless 内存实现供测试/无桌面环境 |
| 差分 | `internal/rdcli/codec` | `Differ`：按 64×64 瓦片比对上一帧（**私有副本**，防采集器原地复用缓冲），脏瓦片按列合并为竖矩形；脏面积 ≥75% 塌缩为整帧 |
| 编码 | `internal/rdcli/codec` | 可插拔 `Encoder`：`deflate`（无损 raw-deflate，`compress/flate` BestSpeed）与 `jpeg`（`image/jpeg`）。两者都能被浏览器**原生**解码（`DecompressionStream("deflate-raw")` / `createImageBitmap`），前端零 JS 库 |
| 加密 | `internal/rdcli/crypto` | NaCl `crypto_box`（XSalsa20Poly1305）密钥对、Seal/Open。端到端加密，中继只见密文 |
| 协议 | `internal/rdcli/proto` | `Frame`/`Input`/`Chat`/`Stats`/`Control` 用 `protowire` 手工编码（无 protoc）；`Frame` 的 1-4 字段保留旧「整屏 + 数据」语义，5-10 为脏矩形增量语义 |
| 传输 | `internal/rdcli/transport` | 统一 `Link`/`Listener`：TCP、QUIC(quic-go/TLS1.3)、KCP(xtaci/kcp-go/v5)。`WriteFrame/ReadFrame` 4 字节大端长度帧 |
| 信令 | `internal/rdcli/signal` | hbbs 风格：`Service`(HTTP 注册/配对/密钥/候选) + `Client`；两方 rendezvous 配对 |
| 中继 | `internal/rdcli/relay` | hbbr 风格：`RDRT2 <token> [<auth>]` 握手配对（服务端回 `RDRT-OK`/`RDRT-ERR <原因>`，老前缀 `RDRT` 仍接受且不应答）、双向密文中转；支持多传输同命名空间；可选共享口令认证 |
| 打洞 | `internal/rdcli/p2p` | STUN RFC5389 Binding + XOR-MAPPED-ADDRESS；UDP 候选交换后双向打洞，`Establish` 返回 `net.Conn` |
| 会话 | `internal/rdcli/session` | `HostSession`（采集→差分→编码→密封→发帧，收帧解密→`InputHandler`/`ChatHandler`）、`ViewerSession`（收帧解密→`FrameHandler`，发输入/对话/统计）；`rate.go` 为自适应码率控制器 |
| 注入 | `internal/rdcli/inject` | 操作员键鼠 → 本机 OS。Windows `user32!SendInput`（绝对坐标鼠标 + PS/2 扫描码键盘 + 扩展键前缀）；Linux `jezek/xgb` + XTEST（绝对坐标、滚轮 button4/5、scancode→keycode）；macOS 尚未实现（`platformBackend()` 返回 nil，`Supported()==false`） |
| 接入 | `internal/app/rdcli.go` | 本机 HTTP/WS 接口、二进制帧封装（24 字节头）、输入/对话装配、`wsSink` 单写锁 |
| 前端 | `web/remote.html` | 「屏幕协助」+「文件传输」两标签；脏矩形按整屏坐标落位；键鼠按 `KeyboardEvent.code → set-1 扫描码` 上报 |

## 数据流

```
host:   capture → Differ(脏矩形) → Encode(jpeg|deflate) → Seal(对端公钥) → WriteFrame → [中继 | QUIC | KCP | P2P]
viewer: 链路收帧 → ReadFrame → Open(己方私钥) → FrameHandler(该矩形解码后拉伸绘制到 (x,y))
viewer 输入/对话 → Seal → 链路(独立小消息，不排在帧队列后) → host InputHandler / ChatHandler
viewer 统计(Stats{AckSeq,Kbps,Drop}) → 链路 → host 自适应码率控制器
```

## 自适应码率（`session/rate.go`）

唯一反馈源是操作员回传的 `Stats`：

- **降档序**：`画质 90→20`（步长 10）→ `分辨率 1×→4×` → `帧率 30→6`（步长 2）。
- **恢复序**：反向 `帧率 → 分辨率 → 画质`，且需连续多次采样达标才升一档（迟滞窗口 700ms）。
- **严重拥塞**：延迟 >600ms 或积压 >8MB 时**一次跳多档**，宁可狠降也不让体感变成「卡住」。
- 无损编码器（deflate）下画质参数无意义，实际只调分辨率与帧率。

## 关键约定

- **端到端加密**：host/viewer 在信令服务 `ExchangeKey` 互取公钥；中继永不接触明文。
- **token 模型简化**：host `hostID` 即中继 token；viewer 用同一 `hostID` 配对。
- **文件通道独立**：文件传输走 rdcli 的独立中继子通道（`sid-file` 受助机共享 / `sid-opfile`
  反向共享，`internal/rdcli/channel`），与屏幕通道并行互不阻塞；前端端点 `/api/remote/file/*`、
  `/api/remote/opfile/*`。
- **零 CGO**：DXGI/COM 用 `syscall.Syscall*` vtable 直调；DRM 用 `golang.org/x/sys/unix`
  ioctl/mmap 手写 UAPI；`SendInput` 用 `NewLazyDLL + NewProc + SyscallN` 自封结构体；
  NaCl/STUN/QUIC/KCP 均为纯 Go。

## 部署

- 服务端：`cmd/123go-relay`（hbbs 信令 + hbbr 中继合体单进程，含 TLS/认证/频控）。`deploy/123go-relay.example.yaml`。
- 客户端：`internal/app/rdcli.go` 路由 + `web/remote.html`。

详见 `docs/远程协助使用说明.md`。
