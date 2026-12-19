# Rex Plugin for `termcast-browser`

Thin Rex terminal multiplexer adapter that inspects the active Rex pane's SSH target and opens the remote **Personal Browser** (**Viewer**) in a right split (`termcast-browser attach <host>`).

## Prerequisites

- Local `termcast-browser` binary on `PATH` (or configured via `bin`)
- Remote `termcast-browser` binary available on the SSH host
- `rex` CLI (`>= 1.0`)

## Installation & Configuration

Add the following to your Rex config (`~/.config/rex/init.lua`, or `$REX_CONFIG`):

```lua
dofile("/path/to/termcast-browser/plugins/rex/init.lua").setup({
  -- Keybinding to open the Personal Browser in a right split (default: "shift+ctrl+b").
  -- Set to false to register the command palette action without binding a key.
  key = "shift+ctrl+b",

  -- Right-split width percentage for the browser pane (1..99, or 0.01..0.99; default: 50).
  ratio = 50,

  -- Path to local termcast-browser binary (string or argv table; default: "termcast-browser").
  bin = "termcast-browser",

  -- Optional path to the rex CLI binary (default: "rex").
  rex_bin = "rex",

  -- Optional extra flags forwarded to `termcast-browser attach`.
  attach_args = {},

  -- Optional custom pane label string or function(host) -> string (default: "browser:<host>").
  -- label = "browser",

  -- Focus the newly opened browser pane (default: true).
  focus = true,

  -- Optional: prompt in Rex's command palette if no SSH host is detected (default: false).
  prompt_on_missing = false,
})
```

Verify your Rex configuration syntax and reload:

```sh
rex config check
rex config reload
```

## Usage

### Keybinding & Command Palette

Inside any Rex pane connected to a remote host over SSH (e.g. `ssh devbox`, `ssh alice@devbox`, or `ssh -p 2222 -i ~/.ssh/id_ed25519 -J bastion alice@devbox`):

1. Press `Shift+Ctrl+B` (or your configured `key`), or open the Rex command palette and run **Termcast Browser: Open Personal Browser**.
2. The plugin resolves the active SSH destination and opens a right split running:

```sh
rex split --block <block_id> --split right --ratio 50 --label browser:<host> -- termcast-browser attach <host>
```

You can also pass an explicit host override from `rex do`:

```sh
rex do termcast_browser_open host=alice@devbox
```

### Standalone CLI Helper

When invoking from a shell script or outside a Lua action (inside a Rex pane where `REX_BLOCK` or `TERM_PROGRAM=rex` is set):

```sh
/path/to/termcast-browser/plugins/rex/termcast-browser-rex
/path/to/termcast-browser/plugins/rex/termcast-browser-rex --ratio 45 -- --codec vp8
/path/to/termcast-browser/plugins/rex/termcast-browser-rex --host alice@devbox
```

## How SSH Host Detection Works

Because `rex block call process` intentionally omits process `argv[1:]` to protect secrets, the plugin inspects the active pane's process tree (`foreground`, `ancestors`, `child`) to find the `ssh` process PID, then reads its full argument vector from `/proc/<pid>/cmdline` on Linux (falling back to `ps -o args= -p <pid>` on macOS/POSIX) and parses standard OpenSSH flags (`-p`, `-i`, `-l`, `-L`, `-R`, `-D`, `-J`, `-o`, bundled flags, and `--`).

If the pane is hosted on a remote Rex server rather than running a local `ssh` client, the plugin falls back to matching the pane's `host_id` / server label against `rex hosts --json` (`ssh://...` endpoints).

If no SSH host is detected, the plugin reports a clear error without modifying or closing the current pane.
