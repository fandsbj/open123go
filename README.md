# open123go

**A pure-Go, zero-CGO, single-binary cross-platform ops assistant — Community Edition.**

[简体中文文档](README.zh-CN.md) · [Commercial edition](https://www.123life.com.cn/123go/index.html) · [License](#license-and-contributing)

> **What this edition is:** the free, self-hosted, no-signup community build of 123go for individual
> developers and small teams. There are no accounts, no billing, and no paywalled features.
> If you need accounts, billing operations, persistent remote sessions, or AI ops diagnostics,
> see the [commercial edition](#community-vs-commercial).

open123go combines an SSH terminal, SFTP file manager, and remote assistance in one tray-resident
desktop app with an embedded web UI. It is written entirely in Go (no CGO), so every platform binary
can be cross-compiled from a single machine. Deployment is deliberately small: two peers each run
`open123go`, and one public server runs `123go-relay` (signaling + relay in a single process).

```
  +---------------+        signaling       +---------------------+
  |  open123go    | ---------------------> |     123go-relay     |
  |  (SSH / SFTP /| ---------------------> |  hbbs + hbbr in one  |
  |  remote UI)   |   relayed traffic     |  process (1 host)    |
  +---------------+ <----- P2P direct ---> +---------------------+
       peer A                  peer B
```

No account server is required: peers pair with a **shared secret** or a **one-time enrollment code**,
then receive an encrypted per-device credential.

## Features

| Area | What you get |
|------|--------------|
| SSH terminal | Multi-tab sessions, broken-link self-healing (5 s keepalive + auto-reconnect), `known_hosts` fingerprint checks, SOCKS5/HTTP proxies, locally encrypted bookmark credentials |
| SFTP transfer | Dual-pane browsing, drag-and-drop both ways, resumable transfers, batch delete/rename/chmod, in-app clipboard across sessions, right-click **Open as Text** (read-only, first 2 MiB, rejects binaries) |
| Remote assistance | Screen sharing + keyboard/mouse injection + bidirectional file transfer + chat; frame differencing and adaptive bitrate; **P2P first** (10 s timeout, then automatic relay fallback); end-to-end encryption; temporary sessions only (fresh random session ID, invalidated when sharing stops) |
| Security | AES-256-GCM credential encryption at rest (Windows DPAPI / 0600 key file / passphrase-derived key), ops audit log, relay endpoint rate limiting |
| Network compatibility | Multi-source DNS fallback (system → Go resolver → public DNS over TCP) for environments where UDP DNS is blocked; browser UI fallback on Linux/arm64 |

### Community vs commercial

| Capability | Commercial 123go | open123go (this repo) |
|------------|------------------|------------------------|
| SSH terminal / SFTP | Yes | Yes, fully retained |
| Remote assistance (temporary sessions, P2P + relay) | Yes | Yes, fully retained |
| SSH performance monitoring (paid `ssh_monitor` product) | Yes | No |
| Accounts / billing / WeChat Pay / admin console | Yes | No, removed entirely |
| Persistent remote password (fixed session, paid) | Yes | No — temporary sessions only |
| AI ops diagnostics | Yes | No, removed entirely |
| Server components | relay + account server | **relay only** |

## Repository layout

```
open123go/
├── main.go, *.go          # client: tray, WebView, local HTTP API
├── cmd/123go-relay/       # relay server (hbbs signaling + hbbr relay, one binary)
├── internal/
│   ├── app/               # local HTTP API (terminal, SFTP, remote assist, audit)
│   ├── sshx/              # SSH/SFTP sessions with auto-reconnect
│   ├── rdcli/             # remote assistance stack (capture/codec/crypto/p2p/relay/session/inject)
│   ├── config/, secret/   # config persistence and credential encryption
│   ├── netx/              # DNS fallback for restricted OS networks
│   └── ...
├── web/                   # embedded UI (index / remote / tray)
├── assets/, winres/       # icons and Windows version resource
├── deploy/                # sanitized relay config example
├── docs/                  # architecture and usage docs (Chinese)
└── tools/build_release.sh # one-shot cross-platform release build
```

## Build from source

Requires **Go 1.26+** (`go.mod` declares 1.26.3 / toolchain 1.26.8). Zero CGO — no C toolchain
and no target-platform SDK needed for cross-compilation.

One-shot release build into `dist/`:

```bash
./tools/build_release.sh                  # all platforms (clients + relay)
VERSION=v1.0.0 ./tools/build_release.sh   # set a version string
./tools/build_release.sh windows          # Windows client only (also: linux)
```

Manual builds:

```bash
# clients
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags "-s -w -H windowsgui" -o open123go.exe .
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -o open123go-linux .
CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -o open123go-arm64 .
CGO_ENABLED=0 GOOS=linux   GOARCH=loong64 go build -o open123go-loong64 .
CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -tags nofakecgo -o open123go-darwin-amd64 .
CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -tags nofakecgo -o open123go-darwin-arm64 .

# relay (build on the server or cross-compile)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o 123go-relay ./cmd/123go-relay

# tests (the integration suite starts a real SSH server)
go test ./...
go test -tags integration ./internal/app/
```

Notes:

- `-tags nofakecgo` is required for macOS cross-compilation; the release script adds it everywhere.
- `-H windowsgui` hides the console window on Windows. Plain `go build` binaries are fine too:
  the app switches console output to UTF-8 at startup, so Chinese logs are not garbled.
- On Windows the app uses the built-in WebView2; on Linux it uses GTK3/WebKitGTK and falls back to
  the system browser when those libraries are missing (Linux/arm64 uses the browser fallback by
  default for stability). Use `123GO_UI=embedded` to force the embedded view for debugging.

## Deploy the relay

`123go-relay` is the only server component. Open **443/TCP** (nginx-terminated signaling) and
**18443/TCP** (direct relay) on your public host.

### Quick start (no nginx)

```bash
scp 123go-relay relay.example.com:/opt/open123go/
ssh relay.example.com
cd /opt/open123go
./123go-relay \
  -listen tcp://0.0.0.0:18443 \
  -signal-addr :18080 \
  -auth "$(openssl rand -hex 24)" \
  -relay-url "relay.example.com:18443"
```

- `-auth` sets the **shared secret** (mode 1 below). Save it — clients need it.
- With no `-auth`, the server switches to enrollment-code mode (mode 2) and prints a one-time code
  in the log at first start, valid for 24 hours.

### Production (nginx terminates TLS)

```bash
cp deploy/123go-relay.example.yaml 123go-relay.yaml
vi 123go-relay.yaml       # set relay_url, auth, state_file
./123go-relay -config 123go-relay.yaml
```

```nginx
server {
    listen 443 ssl;
    server_name relay.example.com;
    ssl_certificate     /etc/letsencrypt/live/relay.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/relay.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:18080;   # hbbs signaling
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_read_timeout 300s;             # long-lived signaling: keep this high
    }
}
```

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

Keep `require_account: false` in the community edition — `true` requires JWTs from the commercial
account server, which is not included here.

### Authentication (no user accounts)

| Mode | Server | Client | Best for |
|------|--------|--------|----------|
| **Shared secret** (recommended) | `-auth <secret>` or `auth:` in YAML | Connection Settings → enter the same secret → Save → "Activate this device with shared secret" | Teams/individuals: clients self-issue device credentials that can be revoked individually |
| **One-time enrollment code** | no `auth`; printed in the log or issued via `POST /api/enroll/issue` | Connection Settings → enter code → "Activate with enrollment code" | Handing access to someone temporarily without distributing a shared secret |

After either activation, the device stores a unique credential (`c1.<id>.<secret>`, encrypted at
rest); later connections no longer need the original secret or code.

## Client usage

**First run / remote signaling**

1. Launch `open123go` and open the **Remote Assistance** tab.
2. Click the **Signaling: …** badge to open Connection Settings:
   - Signaling URL: `https://relay.example.com` (or `http://relay.example.com:18080` for the
     no-nginx quick start);
   - Relay address: `relay.example.com:18443`;
   - Shared secret: the same string as the relay's `-auth` (leave blank to use an enrollment code);
   - Save Settings, then activate the device using the shared secret or the enrollment code.
3. The badge turns green ("Signaling: connected · credential verified").

You can also edit `~/.123go/config.json` directly (`rdcli.signal_url`, `rdcli.relay_url`,
`rdcli.auth`).

**SSH / SFTP**

Create a bookmark (host/port/user/password or private key, proxy optional) or use the `+` button
for a one-off connection. Terminal tabs reconnect automatically (dot colors: green = connected,
yellow = reconnecting, red = disconnected; click "Reconnect session" to retry). In **File Transfer**,
drag files between panes (left→right = upload, right→left = download) with resume support; right-click
a remote file and choose **Open as Text** to view configs/logs without downloading (read-only, 2 MiB cap).

**Remote assistance**

- **Helper (host side):** Remote Assistance → "Helper · Share this machine's screen" → **Start sharing**
  → send the displayed **machine code + session ID** to the operator (a "Copy pairing info" button is
  available). The session ID is freshly generated every time and invalidated when sharing stops.
- **Operator (control side):** Remote Assistance → "Operator · Join a session" → enter the machine
  code and session ID → **Join**. Full-screen viewing, keyboard/mouse control (the host can disable
  either), two-way file transfer, and text chat are available.
- Both ends show a **Channel: P2P direct / Server relay** badge. UDP hole punching is attempted first;
  if it fails within 10 s, traffic falls back to the relay automatically.

**Local files**

| Content | Path |
|---------|------|
| Client config (bookmarks, rdcli, theme) | `~/.123go/config.json` (credential fields encrypted) |
| Local database (audit, sessions) | `~/.123go/123go.db` |
| `known_hosts` | `~/.123go/known_hosts` |
| Relay state (codes, activated devices) | server `state_file` (default `/var/lib/open123go/state.json`) |

## Troubleshooting

| Symptom | Check |
|---------|-------|
| Client cannot reach signaling | Click the Signaling badge and verify URLs; confirm the firewall/security group allows 443 (or 18080) and 18443 |
| "Secret mismatch" | The client's shared secret must exactly match the relay's `-auth`; after changing it, save and activate the device again |
| Video stalls but the session stays up | Check both **Channel** badges; P2P can be blocked by NAT. Set `rdcli.p2p` to `false` in `config.json` to force relay mode as a control test |
| Cannot connect on Chinese domestic OSes (Kylin/UOS) | Built-in multi-source DNS fallback handles blocked UDP DNS; arm64 defaults to the browser UI for stability |
| Console window / garbled Chinese logs after plain `go build` on Windows | Use `-H windowsgui` to hide the console; UTF-8 output is enabled by the app itself since v0.1.0 |
| Start at boot | Windows installer provides it; on Linux use a systemd user service or the desktop autostart entry (`123go.desktop` is included) |

## Verified at v0.1.0

| Check | Result |
|-------|--------|
| Build matrix: Windows amd64/arm64, Linux amd64/arm64/loong64, macOS amd64/arm64 clients; Linux amd64/arm64 relay | 9/9 passed |
| `go vet ./...` | clean |
| Unit + integration tests (real SSH/SFTP server: terminal, upload/download/resume, chmod, Open as Text, auto-reconnect) | passed |
| Relay smoke test (enrollment code, `/api/health` 200, `/api/verify` 200 vs 401, rate limiting) and full client pairing/remote-share flow | passed |

## Documentation

- [Remote assistance usage guide](docs/远程协助使用说明.md) (Chinese)
- [Remote assistance architecture](docs/ARCHITECTURE.md) (Chinese)
- [Client auto-update](docs/auto-update.md) (Chinese)

## License and contributing

open123go is **dual-licensed** under [GPLv3](LICENSE) or a [commercial license](COMMERCIAL_LICENSE.md):

| Path | When to use | Key obligation |
|------|-------------|----------------|
| GPLv3 | Internal use, open-source projects, derivatives you are willing to publish | Derived works you distribute must be released under GPLv3; internal-only modifications are exempt |
| Commercial license | Closed-source distribution, SaaS/hosting, OEM, white-labeling, or commercial support | Sign the commercial license agreement; no source-disclosure obligation |

For commercial licensing / OEM / SaaS: **fanmateds@163.com**.
Before contributing code, read and accept [CLA.md](CLA.md) — dual licensing requires a
relicensing grant. Third-party components retain their own licenses, see [THIRD_PARTY.md](THIRD_PARTY.md).
The names and logos "123go" / "open123go" are not covered by the license grant.

Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
