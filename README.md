<div align="center">

<p>
  <strong>EN English</strong> &middot; <a href="README.ru.md">RU Русский</a>
</p>

<img src="assets/banner.png" alt="tw-hls-proxy" width="880">

<p>
  <a href="https://github.com/Larom4ik/tw-hls-proxy/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/Larom4ik/tw-hls-proxy/ci.yml?style=flat-square&label=CI" alt="CI"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.22%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.22+"></a>
  <img src="https://img.shields.io/badge/Proxy-Control%20Plane%20Only-9146FF?style=flat-square" alt="Control Plane Only">
  <img src="https://img.shields.io/badge/MITM-Zero%20Certs-22C55E?style=flat-square" alt="Zero MITM">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-2ea44f?style=flat-square" alt="MIT License"></a>
</p>

<p>
  <a href="#quick-start">Quick Start</a> &middot;
  <a href="#routing-profiles">Routing Profiles</a> &middot;
  <a href="#how-it-works">How It Works</a> &middot;
  <a href="#system-tray">System Tray</a> &middot;
  <a href="#troubleshooting">FAQ</a> &middot;
  <a href="#configuration">Configuration</a>
</p>

</div>

---

**tw-hls-proxy** unlocks native **`1080p60`**, **`1440p60` (2K)**, and **`4K`** quality on Twitch in regions where resolution is geo-capped — **without routing your video stream through a VPN**.

Instead of pushing gigabytes of video through a slow tunnel, it routes only tiny playlist requests (**~7–11 KB** when opening a stream). All actual video segments, chat, and every other website stay **100% `DIRECT`** at your full internet speed. No administrator rights, no kernel drivers, no root certificates.

---

## Quick Start

1. **Download & run** `tw-hls-proxy.exe` — no installation and no administrator rights needed.
2. **Press `[1]`** to enable — in the free `AutoPool` mode, `tw-hls-proxy` automatically finds a fast unrestricted node, applies the local PAC rule, and starts an icon in your **system tray** next to the clock.
3. **Close the console window `[X]`** (or press `[9]`) — the proxy keeps running quietly in the system tray with minimal RAM and `0%` idle CPU.
4. **Open any Twitch stream** and select **`1080p60`** (or switch to **`2K / 4K Full`** for `1440p60` / `4K`).
5. To stop completely, right-click the tray icon → **Full Exit** (or press **`[0]`** in the console). Your system proxy settings are automatically restored.

---

## Routing Profiles

`tw-hls-proxy` includes **two tested, purpose-built profiles**. Switch between them live in 1 click from the tray menu or console **`[3]`** — no browser restart required:

| Profile | Routed Domains | Traffic per Stream | What It Unlocks | Best For |
| :--- | :--- | :---: | :--- | :--- |
| **`1080p Turbo`** *(default)* | `usher.ttvnw.net` | `~6.8 KB` | Native **`1080p60`** | Everyday watching — Twitch website, chat, and sidebar stay **100% `DIRECT`** with zero UI delay |
| **`2K / 4K Full`** | `usher.ttvnw.net`, `gql.twitch.tv` | `~11.0 KB` | Native **`1080p60` + `1440p60` (2K) + `4K`** | Broadcasters streaming in Enhanced Broadcasting `1440p60` / `4K` |

### Which profile should I choose?
- **Use `1080p Turbo` (default)** for almost everything: only a single manifest request goes through the proxy when you open a stream. The rest of Twitch loads instantaneously at your raw ISP speed, and free `AutoPool` nodes last much longer because they are not hit by dozens of UI requests.
- **Switch to `2K / 4K Full`** when watching a channel that broadcasts in `1440p60` (2K) or `4K`. Twitch attaches a regional `AUTHZ_GEO` flag to `QUAD_HD` / `ULTRA_HD` inside the `gql.twitch.tv` playback token; routing both `gql.twitch.tv` and `usher.ttvnw.net` through a supported Tier-1 region clears that flag.

> [!NOTE]
> For **`1440p60` (2K) / `4K`** playback, Twitch also requires: (1) being **signed into your Twitch account** in the browser, (2) a browser with hardware **HEVC (H.265) or AV1** decoding enabled, and (3) a broadcaster streaming in 2K/4K.

---

## How It Works

```mermaid
flowchart LR
    Browser["Browser"] -->|"Reads /proxy.pac"| Local["tw-hls-proxy (127.0.0.1:1085)"]
    Browser -->|"Control Plane (~7–11 KB)"| Local
    Local -->|"Pre-Warmed Tunnel (Zero MITM)"| Pool["Free AutoPool / Custom Proxy"]
    Pool --> TwitchCP["usher.ttvnw.net (+ gql.twitch.tv in 2K/4K)"]
    Browser ==>|"Data Plane: video CDN + chat + all other sites (DIRECT)"| CDN["Twitch Video CDN (1080p60 / 2K / 4K)"]
```

1. **Targeted PAC Routing**: `tw-hls-proxy` serves a dynamic `http://127.0.0.1:1085/proxy.pac` script that routes **only** whitelisted Control Plane domains to `127.0.0.1:1085` and returns `DIRECT` for everything else.
2. **Zero MITM & Strict Whitelist**: All proxy traffic uses pure `HTTP CONNECT` TCP tunneling — TLS stays end-to-end encrypted between your browser and Twitch. Cookies and account tokens are never read, `0 bytes` of video are written to disk, and non-whitelisted hosts are rejected with `403 Forbidden`.
3. **Pre-Warmed Tunnel Pool + Tier-1 `AutoPool`**: Automatically discovers and verifies fast Tier-1 nodes (`EU` → `US/CA`), caches working nodes in `pool_configs/pool_cache.json` for fast startups, keeps a pre-warmed socket ready for `usher.ttvnw.net:443` to eliminate handshake lag, and quietly checks health once every 60 seconds. You can also connect your own `SOCKS5` / `HTTP` / `HTTPS` proxy anytime.
4. **Fail-Safe System Settings**: Before modifying system proxy settings, your original `AutoConfigURL` is backed up to `pool_configs/state.json`. Pausing, exiting, shutting down your PC, or restarting after a power loss always restores your original settings cleanly.

---

## System Tray

When you close the console window `[X]`, `tw-hls-proxy` stays active as a compact icon in the system tray next to the clock:
- **Violet/Green icon**: Proxy is **active** (`1080p Turbo` or `2K / 4K Full`).
- **Gray icon**: Proxy is **paused** (system proxy settings restored to normal).

**Right-click menu:**
- **Start / Pause** — toggle proxy and system PAC in 1 click
- **Profile: `1080p Turbo` / `2K / 4K Full`** — live profile switch
- **Switch Node (`AutoPool`)** — rotate to the next verified node immediately
- **Open Console** — reopen full interactive menu *(or double-click the tray icon)*
- **Open Logs** — view `pool_configs/tw-hls-proxy.log` (never contains raw proxy IPs)
- **Open `pool_configs`** — open settings folder
- **Full Exit** — stop proxy, restore system settings, and close tray

---

## Troubleshooting

<details>
<summary><strong>A stream still only shows 720p after enabling</strong></summary>

1. Refresh the Twitch tab (`Ctrl+F5`) so the browser fetches a fresh playlist.
2. Open console **`[5] Diagnostics`** — the built-in live manifest test will immediately show whether `Direct` vs `tw-hls-proxy` unlocks `1080p60` on a live stream.
3. If your current `AutoPool` node is slow or expired, right-click the tray icon → **Switch Node** (or refresh the pool in **`[4]`**).
4. Make sure another proxy/VPN extension in your browser isn't overriding the system PAC settings.

</details>

<details>
<summary><strong>1440p60 (2K) is greyed out with "Location restriction"</strong></summary>

Switch profile to **`2K / 4K Full`** (tray menu or console **`[3]`**), ensure you are **logged into Twitch**, and refresh the stream page. If the current node is outside a Tier-1 2K region, click **Switch Node** to pick an EU/US node.

</details>

<details>
<summary><strong>How can I be sure my video isn't going through a proxy?</strong></summary>

Open console **`[6] Traffic Stats & Logs`** while watching a `1080p60` stream for 10 minutes. A 1080p video stream uses ~500 MB per 10 minutes, while `tw-hls-proxy` will show only **`~7–30 KB`** total — proving that video chunks download directly from Twitch CDN.

</details>

<details>
<summary><strong>My PC crashed / lost power and browser says proxy error</strong></summary>

Simply launch `tw-hls-proxy.exe` again (it auto-recovers stale settings on startup), or run:
```powershell
tw-hls-proxy.exe --reset-proxy
```

</details>

---

## Configuration

All runtime files live inside the private `pool_configs/` folder next to the executable. Raw proxy IPs, ports, and credentials are **never** printed in the UI or logs.

| File | Purpose |
| :--- | :--- |
| `config.toml` | Local port (`127.0.0.1:1085`), mode (`auto` / `custom`), profile (`1080p` / `full`), whitelist policy, timeouts |
| `domains-user.txt` | Optional custom Control Plane domains (never overwritten) |
| `tw-hls-proxy.log` | Privacy-safe operational log (auto-rotated at 256 KB) |
| `pool_cache.json` | Cached verified `AutoPool` nodes (6-hour TTL) |
| `state.json` | Temporary backup of original system `AutoConfigURL` while active |

<details>
<summary>Sample <code>config.toml</code></summary>

```toml
[proxy]
listen_addr = "127.0.0.1:1085"
mode = "auto"
profile = "1080p"
upstream = ""
non_whitelist_mode = "reject"
pac_fail_open = true

[timeouts]
dial_seconds = 10
idle_seconds = 180
diag_seconds = 5
```

</details>

<details>
<summary>Build from source (Go 1.22+)</summary>

```bash
git clone https://github.com/Larom4ik/tw-hls-proxy.git
cd tw-hls-proxy

# Run unit tests
go test -v -count=1 ./...

# Build standalone binary
go build -trimpath -ldflags="-s -w" -o tw-hls-proxy.exe ./cmd/tw-hls-proxy
```

</details>

---

## Reference

### Console Menu

| Key | Action |
| :--- | :--- |
| `[1]` | Start / Resume proxy (launches Tray Daemon + applies system PAC) |
| `[2]` | Pause proxy (restores system settings, keeps tray icon active) |
| `[3]` | Switch routing profile (`1080p Turbo` ↔ `2K / 4K Full`) |
| `[4]` | Node source (`AutoPool` node picker / pool scan / Custom Proxy) |
| `[5]` | Diagnostics (live `Direct` vs `Proxy` manifest test + DNS/HTTP2/QUIC) |
| `[6]` | Traffic statistics (KB) & operational logs |
| `[7]` | Settings & open `pool_configs/` |
| `[8]` | Emergency reset of system proxy settings to `DIRECT` |
| `[9]` | Minimize to tray (close console while proxy keeps running) |
| `[0]` | Full exit (stop proxy, restore system settings, close tray) |

### CLI Flags

```bash
tw-hls-proxy --tray          # Launch directly into system tray and enable proxy
tw-hls-proxy --daemon        # Run background tray daemon without console window
tw-hls-proxy --reset-proxy   # Emergency reset of system proxy settings to DIRECT
tw-hls-proxy --version       # Print version and exit
```

---

## License

MIT — see [LICENSE](LICENSE).
