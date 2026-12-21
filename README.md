# termcast-browser

A single-binary (`CGO_ENABLED=0`) **Personal Browser** shared by a human user and AI coding agents, rendered and controlled directly inside a local terminal.

- **Local & Remote Modes**: Run `termcast-browser` locally with lossless `raw` frame passthrough (no SSH, no `ffmpeg`), or `termcast-browser attach <ssh-host>` to stream a remote browser over SSH `stdin`/`stdout` (H.264 / VP8) with automatic `quic-go` UDP fast-path upgrade and silent SSH fallback.
- **Human + AI Agent Isolation**: The **Personal Browser** supervised by the **Host Daemon** holds persistent logins and cookies and exposes a thin CDP proxy on `127.0.0.1:9222`. **User Space** and **Agent Space** tabs share logins while preventing agents from stealing your focus or closing your personal tabs.
- **Zero-`sudo` User-Space Onboarding**: Automatically reuses existing Chrome/Chromium/Playwright installations or downloads official Chrome for Testing, verified static `ffmpeg`, and matching remote GitHub Release binaries into user space with live pre-canvas progress.
- **Low-Latency Streaming & Hardware Acceleration**: Probes platform hardware encoders (`h264_videotoolbox`, `h264_nvenc`, `h264_vaapi` with automatic software fallback), adapts bitrate dynamically, and recovers rapidly from packet loss via `request_keyframe` (PLI).
- **Native Terminal Rendering & Daily-Driver UX**: 2-row native TUI top bar (tabs, address bar, CJK IME support, OSC 10/11 adaptive theme) + zero-copy Kitty Graphics Protocol (`t=s` POSIX shared memory → `t=f` → `t=d,o=z`) + HiDPI (`--dpr`) & zoom (`Ctrl+=`/`Ctrl+-`/`Ctrl+0`) + bidirectional clipboard sync (`Input.insertText` paste + OSC 52 copy) + automatic reconnect with preemption guard.
- **Self-Contained Multiplexer Plugins**: Built-in `rex` and `herdr` adapters embedded directly in the binary via `//go:embed` with automatic config backups, idempotent marker blocks, `--dry-run`, and `--uninstall`.

---

## Installation

### Quick Install (Linux & macOS, zero `sudo`)

Installs the matching four-platform release binary (`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`) with SHA256 verification into `~/.local/bin/termcast-browser`:

```sh
curl -fsSL https://raw.githubusercontent.com/lw396/termcast-browser/main/install.sh | sh
```

Optional environment overrides for `install.sh`:

- `TERMCAST_VERSION=v0.1.0` — pin a specific release tag (default: `latest`)
- `TERMCAST_INSTALL_DIR=/custom/bin` — override install directory (default: `~/.local/bin`)

### GitHub Releases

Download `termcast-browser-<os>-<arch>` and `checksums.txt` directly from [GitHub Releases](https://github.com/lw396/termcast-browser/releases), verify the SHA256 digest, `chmod +x`, and place it on your `PATH`.

Verify the installed version:

```sh
termcast-browser --version
```

### Build from Source

Requires Go 1.27+ (matching `go.mod`; built with `CGO_ENABLED=0`, zero C dependencies):

```sh
CGO_ENABLED=0 go build -o ~/.local/bin/termcast-browser .
```

---

## Quickstart

### 1. One-Command Setup (Optional)

Pre-install any missing user-space dependencies (Chrome for Testing, static `ffmpeg`) and configure detected terminal multiplexer plugins (`rex`, `herdr`):

```sh
termcast-browser setup
```

You can also run individual steps selectively:

```sh
termcast-browser setup --browser          # install Chrome for Testing if missing
termcast-browser setup --ffmpeg           # install static ffmpeg if missing
termcast-browser setup --plugin all       # configure detected multiplexers
```

### 2. Local Mode (No SSH, No `ffmpeg`)

Start the **Viewer** directly on your local machine—this lazily starts the local **Host Daemon** over a Unix Domain Socket and streams lossless `raw` frames:

```sh
termcast-browser
# equivalent to:
termcast-browser attach
```

### 3. Remote Mode (SSH + Automatic QUIC UDP Fast-Path)

Connect to any remote Linux/macOS host using your existing `~/.ssh/config`, `ProxyJump`, and `ssh-agent`:

```sh
termcast-browser attach devbox
termcast-browser attach alice@gpu-01
```

On the remote host, `attach` automatically ensures the remote binary is present (syncing the matching GitHub Release into `~/.local/bin/termcast-browser` with SHA256 verification when missing, and never silently killing a running **Host Daemon** on version mismatch) and invokes `termcast-browser connect`, which:

1. Downloads any missing remote user-space dependencies (Chrome / `ffmpeg`) in the foreground while streaming progress to your local terminal (unless `--no-auto-install` is set).
2. Lazily starts the persistent **Host Daemon** (`termcast-browser serve`) detached in the background so your **Personal Browser** and AI agents keep running after you disconnect.
3. Renders the first frame immediately over SSH `stdin`/`stdout`, while racing a 300ms `quic-go` UDP probe using the SPKI fingerprint and one-time token from the encrypted SSH handshake. When UDP is reachable (Tailscale, LAN, or a VPS with UDP port `9223` open), the **Viewing Session** atomically hot-upgrades to QUIC and closes SSH; when UDP is blocked, it silently stays on SSH.
4. Automatically reconnects with exponential backoff on transient network drops or laptop sleep/wake (while exiting cleanly without reconnecting if preempted by a newer **Viewer**).

---

## AI Agent CDP Integration

While the **Host Daemon** is running (locally or on your remote server), it exposes a standard Chrome DevTools Protocol proxy at **`http://127.0.0.1:9222`** (configurable via `serve --cdp-addr` or `TERMCAST_CDP_ADDR`).

- **Default Agent Space**: Connect to `http://127.0.0.1:9222` (maps to the default `agent` space).
- **Parallel Isolated Agent Spaces**: Connect separate agents to `http://127.0.0.1:9222/spaces/<name>` (for example, `/spaces/reviewer` and `/spaces/researcher`).
- **Shared Logins, Isolated Focus**: All **Workspaces** share the same persistent Chrome profile (`$XDG_DATA_HOME/termcast-browser/profile`), so logging into a site once in your **User Space** makes that session immediately available to agents—while `User Space` tabs are hidden from agents and `Page.bringToFront` / `Target.activateTarget` cannot steal your **Focused Page**.

### Examples

Using [`agent-browser`](https://github.com/vercel-labs/agent-browser):

```sh
agent-browser --cdp http://127.0.0.1:9222 open https://example.com
agent-browser --cdp http://127.0.0.1:9222/spaces/qa snapshot
```

Using Playwright (Node.js):

```js
import { chromium } from "playwright";

const browser = await chromium.connectOverCDP("http://127.0.0.1:9222/spaces/worker-1");
const page = await browser.contexts()[0].newPage();
await page.goto("https://example.com");
```

### Human Takeover

Click any **Agent Space** tab in the **Viewer** top bar to watch the agent live (rendered with aspect-fit scaling so the agent's viewport is never disturbed). Press **`Ctrl+Shift+P`** (or click the pause badge) to pause write operations for that **Agent Space** while you complete a login, 2FA, or CAPTCHA—agent write calls receive a clear CDP JSON-RPC error informing the agent that a human is currently taking over. Press **`Ctrl+Shift+P`** again to hand control back.

---

## Terminal Multiplexer Plugins (Rex & Herdr)

`termcast-browser` ships an extensible adapter registry (`internal/plugin`) with built-in **Rex** and **Herdr** adapters. Both inspect the active terminal pane for an active SSH session—opening the remote **Personal Browser** when connected via SSH, and **automatically falling back to local mode** (`termcast-browser attach`) in local shell panes.

All config edits automatically create a timestamped backup (`*.termcast-browser.bak.<timestamp>`), write idempotent start/end marker blocks, and support preview and lossless removal:

```sh
# Auto-detect installed supported multiplexers (rex, herdr)
termcast-browser setup --plugin all

# Configure a specific multiplexer
termcast-browser setup --plugin rex
termcast-browser setup --plugin herdr

# Optional: configure Herdr to open in a modal popup instead of a right split
termcast-browser setup --plugin herdr --mode popup

# Optional: override the default keybinding
termcast-browser setup --plugin rex --key "shift+ctrl+b"
termcast-browser setup --plugin herdr --key "ctrl+shift+b"

# Preview changes without modifying any files
termcast-browser setup --plugin all --dry-run

# Losslessly remove managed config blocks and embedded scripts
termcast-browser setup --plugin all --uninstall
```

### Rex

- `setup --plugin rex` extracts the embedded Lua plugin (`plugins/rex/init.lua`) to `~/.config/rex/termcast-browser.lua` and adds a managed `dofile(...).setup(...)` block to `~/.config/rex/init.lua` (respecting `$REX_CONFIG` and `$XDG_CONFIG_HOME`) without cloning this repository.
- Default shortcut: **`Shift+Ctrl+B`** opens a 50% right split (remote SSH host if active, otherwise local mode).
- Reload Rex config after setup: `rex config check && rex config reload`.

### Herdr

- `setup --plugin herdr` adds a managed `[[keys.command]]` entry to `~/.config/herdr/config.toml` (respecting `$HERDR_CONFIG_PATH` and `$XDG_CONFIG_HOME`) invoking `termcast-browser plugin open herdr`.
- Default shortcut: **`Ctrl+Shift+B`** opens a 50% right split (`--mode split`, default) or a 90% modal popup (`--mode popup`).
- Validate and reload Herdr config: `herdr config check && herdr server reload-config`.

### Extending to Other Multiplexers

The `internal/plugin` package defines a uniform `Adapter` interface (`Name`, `Detect`, `Install`, `Uninstall`, `Status`) and optional runtime `Opener` interface (`Open` via `termcast-browser plugin open <name>`), ready for future adapters such as `tmux`, `zellij`, `wezterm`, and `kitty`.

---

## Keyboard & Mouse Shortcuts

In canvas focus mode, almost all keys (including `Ctrl+C` and `Esc`) are forwarded directly to the webpage. Only the minimal viewer control chords below are handled locally:

| Shortcut / Action | Behavior |
|---|---|
| `Ctrl+Q` or `Ctrl+\` | Disconnect **Viewer** (leaves **Host Daemon** and **Personal Browser** running) |
| `Ctrl+,` or Top bar `⚙` | Open / close the **Settings Modal** (live runtime status & persisted Viewer preferences) |
| `Ctrl+Shift+L` or click address bar | Focus address bar (supports native terminal fonts & CJK IME; `Enter` navigates, `Esc` returns to canvas) |
| `Ctrl+Shift+T` or click `+` | Open a new tab in **User Space** |
| `Ctrl+Shift+W` or click `×` | Close the current **Focused Page** |
| `Ctrl+Tab` / `Ctrl+Shift+Tab` | Switch to next / previous tab across **User Space** and **Agent Space** |
| `Ctrl+Shift+P` | Pause / resume AI agent writes for the focused **Agent Space** (human takeover) |
| `Ctrl+=` / `Ctrl+-` / `Ctrl+0` | Zoom in / zoom out / reset page zoom (reflows **User Space** without disturbing **Agent Space** layout) |
| `r` (while reconnecting) | Retry reconnection immediately (or press `Ctrl+Q` to cancel and exit) |
| Top bar `◀` / `▶` / `↻` | Back / Forward / Reload |
| Terminal paste (Bracketed Paste) | Sent as a single `paste` message via CDP `Input.insertText` (or inserts into address bar when focused) |
| Webpage copy (`Ctrl+C` / Copy button) | Synced back to local clipboard via OSC 52 with a `Copied` toast |

---

## Settings Modal & Persistent Configuration

Press **`Ctrl+,`** or click the **`⚙`** button on the right side of the Top Bar to open the centered pure-ANSI **Settings Modal** without disturbing the **Personal Browser** or triggering a viewport resize. Navigate with `↑`/`↓` (or `j`/`k`), adjust with `←`/`→` (or `h`/`l`, `Enter`, `Space`, or mouse clicks), reset a row with `0`/`Backspace`, and close with `Esc`, `Ctrl+,`, `[×]`, or clicking outside the card.

### Live Runtime Status

The top section displays live, read-only session telemetry that refreshes automatically (including live `SSH` → `QUIC` transitions and encoder/bitrate changes):

- **Transport & Target**: `LOCAL`, `SSH (<host>)`, or `QUIC (<host>)`
- **Codec, Encoder & Bitrate**: Active codec (`raw`, `h264`, `vp8`), hardware/software encoder (e.g. `h264_videotoolbox`, `h264_nvenc`, `h264_vaapi`, `libx264`, `libvpx`), and live target bitrate (or `uncompressed` for `raw`)
- **Canvas, Viewport & DPR**: Physical canvas pixel size, CSS viewport dimensions, and effective DPR
- **Graphics, CDP Proxy, Data Dir & Workspace**: Active Kitty Graphics mode (`shm`/`file`/`inline`), Host Daemon CDP proxy address, Personal Browser profile directory, and active Workspace

### Interactive Controls

- **Hot controls (no reconnect)**:
  - **Page Zoom**: Step zoom in/out or reset to `100%` on **User Space** tabs (read-only on **Agent Space** tabs)
  - **DPR (`auto`, `1`, `1.5`, `2`, `3`)**: Immediately resizes the browser viewport and persists `dpr`
  - **Video Quality (`low`, `balanced`, `high`)**: Immediately updates Host Daemon bitrate targets on compressed streams and persists `quality`
  - **Kitty Graphics (`auto`, `shm`, `file`, `inline`)**: Immediately switches terminal image transfer mode (`auto` restores the startup-probed mode) and persists `graphics_mode`
- **Session-negotiated controls (immediate zero-backoff reconnect)**:
  - **Preferred Codec (`auto`, `raw`, `h264`, `vp8`)**: Persists `codec` and reconnects the **Viewing Session** immediately whenever the effective codec (`auto` → `raw` locally, `h264` over SSH) changes, keeping the **Host Daemon**, tabs, and **Focused Page** intact
  - **QUIC Acceleration (`on`, `off`)**: Persists `quic`; immediately reconnects remote SSH sessions with QUIC enabled or disabled (updating live status between `SSH` and `QUIC`), and saves without reconnecting in local mode
- **Reset to Defaults**: Atomically resets all persisted preferences to defaults, applies hot controls immediately, and reconnects only if the effective codec or remote QUIC state changed.

### Configuration File & Precedence

Viewer preferences are stored locally in a versioned JSON file (atomic writes, `0600` permissions):

- **Default path**: `$XDG_CONFIG_HOME/termcast-browser/config.json` (fallback: `~/.config/termcast-browser/config.json`)
- **Path override**: `--config <path>` flag or `TERMCAST_CONFIG` environment variable (`--config` > `TERMCAST_CONFIG` > XDG default)
- **Setting precedence**: Explicit CLI flags (`--dpr`, `--codec`) > config file > built-in defaults

```json
{
  "version": 1,
  "dpr": "auto",
  "codec": "auto",
  "quality": "balanced",
  "quic": true,
  "graphics_mode": "auto"
}
```

---

## Troubleshooting

Run the built-in environment diagnostic tool on either your local machine or remote host:

```sh
termcast-browser doctor
```

`doctor` checks and reports:

1. **Browser**: Detects system Chrome/Chromium, Playwright Chromium, or user-space Chrome for Testing (`$XDG_DATA_HOME/termcast-browser/browsers/`).
2. **Linux Shared Libraries**: Runs `ldd` against the detected Chrome binary and prints a copyable `apt-get` / `dnf` / `pacman` command if headless Linux libraries (such as `libnss3`, `libgbm1`, `libasound2`) are missing—`termcast-browser` never runs `sudo`.
3. **FFmpeg & Hardware Encoder**: Checks system or managed static `ffmpeg` (optional for local `raw` mode, required for remote H.264/VP8 streaming) and probes available hardware encoders (`h264_videotoolbox`, `h264_nvenc`, `h264_vaapi`).
4. **Terminal**: Probes Kitty Graphics Protocol capability (`t=s` shared memory, `t=f` temp file, or `t=d,o=z` inline zlib). Use a Kitty-Graphics-capable terminal (Ghostty, Kitty, WezTerm, Rex, Herdr with `kitty_graphics = true`).
5. **Plugins**: Reports detected terminal multiplexers (`rex`, `herdr`) and whether each plugin is installed.

### Common Tips

- **Disable automatic downloads**: Pass `--no-auto-install` to `attach`, `connect`, `serve`, or `setup` to forbid network downloads.
- **Custom codec & hardware acceleration**: Pass `--codec raw|h264|vp8` to `attach` or `serve` (defaults to `raw` locally and `h264` over SSH), and `--hwaccel auto|off` (or `TERMCAST_HWACCEL`) to `serve`.
- **Configure QUIC UDP port**: **Host Daemon** listens on UDP `:9223` by default (falling back to an ephemeral port if busy); pass `serve --quic-addr :9223` (or `TERMCAST_QUIC_ADDR`) to pin a firewall port, or `--quic-addr=off` to disable UDP.
- **HiDPI scaling**: Pass `--dpr auto|<float>` (e.g., `--dpr 2`) to `termcast-browser` or `attach` to control Retina/HiDPI rendering.
- **Attach to an existing Chrome**: Run `termcast-browser serve --cdp-url http://127.0.0.1:9229` to attach the **Host Daemon** to an external browser without managing its lifecycle.
- **Inspect Host Daemon flags**: Run `termcast-browser serve --help` or `termcast-browser attach --help`.

---

## Documentation

- [GLOSSARY.md](GLOSSARY.md) — Canonical domain language
- [docs/summary.md](docs/summary.md) — Architecture & requirements overview
- [docs/adr/](docs/adr/) — Architecture Decision Records
