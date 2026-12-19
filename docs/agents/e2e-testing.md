# E2E Testing Guidelines

How to attach and implement end-to-end tests for issues in `termcast-browser`.

## When to require E2E tests in an issue

Attach E2E acceptance criteria whenever a new issue changes or introduces any of:

- Cross-process flows (`attach` / `connect` / `serve` / `Host Daemon` autostart / session preemption)
- Terminal protocol behavior (Kitty Graphics `t=s`/`t=f`/`t=d,o=z`, synchronized output, TUI top bar, Kitty Keyboard / SGR Mouse, `TIOCGWINSZ`/`SIGWINCH`, raw-mode restoration)
- `Personal Browser` supervision, CDP screencast capture, `ffmpeg` encode/decode, or viewport/coordinate mapping
- Thin CDP proxy, `User Space` / `Agent Space` isolation, shared logins/cookies, or human takeover pause/resume
- Terminal multiplexer plugins (Rex / Herdr)

Skip E2E criteria for pure in-memory refactors, documentation-only updates, or isolated pure-function changes.

## Three-tier E2E strategy

### Tier 1 — Black-box process E2E over a real Linux PTY (default, CI-required)

Compile the real `termcast-browser` binary once in `TestMain` (under `e2e/`) and verify external behavior without reaching into internal structs:

- **Real Linux PTY**: Run `termcast-browser attach` attached to a real PTY master/slave. Drive real `TIOCSWINSZ` (`ws_col`, `ws_row`, `ws_xpixel`, `ws_ypixel`) and `SIGWINCH`, act as a virtual Kitty terminal replying to capability probes (`t=s` → `t=f` → `t=d,o=z`), read actual POSIX shared memory RGBA pixels referenced by `t=s`, feed Kitty Keyboard / SGR Mouse sequences, and verify full termios restoration on `Ctrl+\` exit while `Host Daemon` stays alive.
- **Local SSH shim**: Pass a minimal local wrapper via `--ssh-bin` that runs `termcast-browser connect --socket <tmpSock>` directly—no `sshd` needed, while still exercising real subprocess stdio pipes and detached `Host Daemon` autostart.
- **Deterministic local pages**: Serve test pages from `httptest.NewServer` (color blocks for pixel verification, click/input DOM counters, `window.innerWidth` viewport reporters, cookie read/write endpoints) driven by real headless Chromium and real `ffmpeg`.

### Tier 2 — Real third-party agent CLI smoke E2E (required for CDP proxy / Workspace issues)

When an issue touches the CDP proxy, `Workspace` isolation, or takeover pause/resume, include a build-tagged/opt-in smoke test that runs real `agent-browser --cdp 127.0.0.1:<port>` commands (`open`, `snapshot`, `click`, `eval`) against a real `Host Daemon` to catch third-party protocol quirks missed by minimal test clients.

### Tier 3 — Real terminal dogfooding check (required for visual / IME / plugin issues)

When an issue changes visual rendering smoothness, address-bar CJK IME editing, or Rex split ergonomics, include a concise Rex verification check (using `rex` CLI scripting / `rex capture` where possible, plus visual confirmation for flicker/tearing and IME).

## Issue authoring checklist

When creating a GitHub issue that warrants E2E coverage, include an explicit **E2E verification requirements** subsection under Acceptance Criteria specifying:

1. Which tier(s) apply (Tier 1 by default; add Tier 2 for CDP/Workspace changes; add Tier 3 for rendering/IME/plugin changes).
2. The concrete black-box end-to-end scenario(s) and observable assertions (DOM state, SHM RGBA pixels, PTY termios restore, CDP JSON-RPC error, etc.).
3. Reference `docs/agents/e2e-testing.md` and require `go test -race ./...` (plus E2E test target) to pass before closing the issue.
