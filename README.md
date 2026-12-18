<div align="center">

<p>
  <strong>EN English</strong> &middot; <a href="README.ru.md">RU Русский</a>
</p>

<img src="assets/banner.png" alt="tw-hls-proxy" width="880">

<p>
  <a href="https://github.com/Larom4ik/tw-hls-proxy/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/Larom4ik/tw-hls-proxy/ci.yml?style=flat-square&label=CI" alt="CI"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.22%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.22+"></a>
  <img src="https://img.shields.io/badge/Windows-10%20%2F%2011%20x64-0078D4?style=flat-square&logo=windows&logoColor=white" alt="Windows 10/11">
  <img src="https://img.shields.io/badge/Proxy-Control%20Plane%20Only-9146FF?style=flat-square" alt="Control Plane Only">
  <img src="https://img.shields.io/badge/MITM-Zero%20Certs-2563eb?style=flat-square" alt="Zero MITM">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-2ea44f?style=flat-square" alt="MIT License"></a>
</p>

<p>
  <a href="#features">Features</a> &middot;
  <a href="#quick-start">Quick Start</a> &middot;
  <a href="#how-it-works">How It Works</a> &middot;
  <a href="#configuration">Configuration</a> &middot;
  <a href="#reference">Reference</a>
</p>

</div>

---

**tw-hls-proxy** is a lightweight, standalone Windows console utility for targeted routing of **Twitch HLS manifests (Control Plane)** and streaming network diagnostics. Instead of tunneling gigabytes of video through a VPN or installing kernel drivers, it routes only tiny playlist and token requests (~3–15 KB) while keeping all video CDN segments (`Data Plane`, real native `1080p60` / `1440p`) and the rest of the internet `DIRECT`.

---

## Features

- **1-click start out of the box (`AutoPool`)**: Press **`[1]`** and `tw-hls-proxy` automatically pulls country-filtered European proxy lists, runs parallel verification (authentic `usher.ttvnw.net` HTTP response + clean `gql.twitch.tv` TLS + non-restricted exit country), persists healthy nodes to `pool_cache.json` for fast restarts (~2.4s), runs a background health watchdog, and switches nodes cleanly via a 2-strike circuit breaker.
- **Custom Proxy support (`SOCKS5` / `HTTP` / `HTTPS`)**: Prefer your own relay server? Switch in **`[3]`** and connect any `SOCKS5`, `HTTP`, or `HTTPS` proxy — or rotate/pick any verified `AutoPool` node live without restarting your browser.
- **Single standalone `.exe` (~7.5 MB)**: Compiled in Go with zero runtime dependencies, no kernel drivers, and **no administrator privileges** required.
- **Control Plane only — Video stays `DIRECT`**: Dynamic `proxy.pac` routes only whitelisted Control Plane hosts (`usher.ttvnw.net`, `gql.twitch.tv`), leaving all video CDN chunks (`video-edge-*.abs.hls.ttvnw.net`) and every other website `DIRECT`.
- **Zero MITM, zero disk cache**: Pure `HTTP CONNECT` TCP tunneling with no TLS decryption, no root certificates, no cookie interception, and `0 bytes` of video cached on disk.
- **Strict Whitelist-Only Proxy**: Listens strictly on `127.0.0.1:1085` and rejects non-whitelisted hosts with `403 Forbidden` by default.
- **Fail-Safe Windows Registry**: Backs up existing `AutoConfigURL` to `state.json` before touching `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`, notifies WinInet (`InternetSetOptionW`) so browsers pick up PAC immediately without restart, and hooks `SetConsoleCtrlHandler` so clicking `[X]`, `Ctrl+C`, or Windows shutdown always restores your registry.
- **Factual Network Diagnostics**: Measures local port status, System DNS vs DoH (Cloudflare `1.1.1.1` / Google `8.8.8.8`) with TCP/443 RTT, `TCP/443 (HTTP/2)` vs `UDP/443 (QUIC RFC 9000)`, and `usher.ttvnw.net` reachability.

---

## Connection Modes

Switch anytime via **`[3] Connection Mode`**:

| Mode | Description |
| :--- | :--- |
| **`AutoPool`** *(default)* | Automatically fetches, TLS-verifies, and rotates non-restricted proxy nodes against `usher.ttvnw.net:443` with a 6-node backup pool |
| **`Custom Proxy`** | Connects to your own `SOCKS5`, `HTTP`, or `HTTPS` proxy server (recommended regions: NL, DE, FI, SE, PL, UK, US) |

---

## Quick Start

1. Launch `tw-hls-proxy.exe` (no administrator rights required).
2. Press **`[1]`** — in default `AutoPool` mode, `tw-hls-proxy` checks cached nodes (~2.4s) or discovers and verifies live non-restricted nodes, starts `127.0.0.1:1085`, and applies Windows PAC immediately without restarting your browser.
3. Open a Twitch stream and check **`[5] Traffic Statistics (KB)`** — you will see only kilobytes of Control Plane traffic passing through the proxy while real `1080p60` video streams directly from Twitch CDN.
4. Press **`[2]`** or **`[0]`** (or close `[X]`) to cleanly stop and restore Windows settings.

<details>
<summary>Build from source (Go 1.22+)</summary>

```powershell
git clone https://github.com/Larom4ik/tw-hls-proxy.git
cd tw-hls-proxy

# Run unit tests
go test -v -count=1 ./...

# Build standalone Windows x64 binary (<= 10 MB)
go build -ldflags="-s -w" -o tw-hls-proxy.exe ./cmd/tw-hls-proxy
```

Cross-compile from Linux/macOS:

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o tw-hls-proxy.exe ./cmd/tw-hls-proxy
```

</details>

---

## How It Works

```mermaid
flowchart LR
    Browser["Browser"] -->|Reads proxy.pac| Local["tw-hls-proxy (127.0.0.1:1085)"]
    Browser -->|"Control Plane: usher / gql (~3-15 KB)"| Local
    Local -->|"HTTP CONNECT / SOCKS5 (Zero MITM)"| Pool["AutoPool / Custom Proxy"]
    Pool --> TwitchCP["usher.ttvnw.net & gql.twitch.tv"]
    Browser -->|"Data Plane: video-edge-*.hls.ttvnw.net (DIRECT)"| CDN["Twitch Video CDN (1080p60)"]
```

- **Why it unlocks native 1080p60**: Twitch enforces regional 720p caps (e.g., Russia since June 2025, Portugal, parts of Romania, and previously South Korea) on Control Plane playlist requests by IP geolocation. Routing only `usher.ttvnw.net` / `gql.twitch.tv` through an unrestricted node restores the full native `1080p60` / `1440p` playlist while video chunks stay `DIRECT`.
- **Single local port (`127.0.0.1:1085`)**: Serves both `GET /proxy.pac` (`Cache-Control: no-store`) and the whitelist-only `HTTP CONNECT` proxy.
- **No MITM**: TLS is terminated directly between your browser and Twitch; `tw-hls-proxy` never decrypts traffic or reads cookies.
- **Fail-safe teardown**: Original `AutoConfigURL` is backed up to `state.json` before activation and automatically restored on exit, window close (`CTRL_CLOSE_EVENT`), or next startup after a crash.

---

## Configuration

All files live next to `tw-hls-proxy.exe` (open via **`[7] Config Folder`**):

| File | Purpose |
| :--- | :--- |
| `config.toml` | Local port, connection mode (`auto` / `custom`), upstream URL, strict whitelist mode, timeouts |
| `domains.txt` | Universal Twitch Control Plane domains (`usher.ttvnw.net`, `*.usher.ttvnw.net`, `usher.twitch.tv`, `gql.twitch.tv`) |
| `domains-user.txt` | Optional custom domain additions (never overwritten by updates) |
| `state.json` | Temporary backup of original Windows `AutoConfigURL` while active (deleted on stop) |
| `pool_cache.json` | Local cache of verified `AutoPool` nodes (6-hour TTL) for fast restarts |

<details>
<summary>Sample <code>config.toml</code></summary>

```toml
[proxy]
listen_addr = "127.0.0.1:1085"
mode = "auto"
upstream = ""
non_whitelist_mode = "reject"
pac_fail_open = true

[timeouts]
dial_seconds = 10
idle_seconds = 180
diag_seconds = 5
```

</details>

---

## Reference

### Interactive Menu

| Key | Action |
| :--- | :--- |
| `[1]` | Enable proxy + apply Windows PAC |
| `[2]` | Disable proxy + restore Windows registry |
| `[3]` | Switch connection mode (`AutoPool` / `Custom Proxy`) |
| `[4]` | Network diagnostics (Port, DNS vs DoH, TCP/443 HTTP/2 vs UDP/443 QUIC, `usher`) |
| `[5]` | Live session traffic statistics (PAC fetches, manifest requests, TX/RX in KB) |
| `[6]` | Settings (`Strict whitelist 403`, `Fail-open PAC`, local port) |
| `[7]` | Open config folder in Windows Explorer |
| `[8]` | Emergency reset of Windows proxy settings to `DIRECT` |
| `[0]` | Exit with automatic PAC rollback |

### CLI Flags

```powershell
tw-hls-proxy.exe --version       # Print version and exit
tw-hls-proxy.exe --reset-proxy   # Emergency reset of Windows AutoConfigURL & ProxyEnable to DIRECT
```

---

## License

MIT — see [LICENSE](LICENSE).
