# Rex Plugin for `termcast-browser`

Thin Rex terminal multiplexer adapter that inspects the active Rex pane's SSH target and opens the **Personal Browser** (**Viewer**) in a right split—connecting over SSH (`termcast-browser attach <host>`) when an SSH session is active, or falling back automatically to local mode (`termcast-browser attach`) in local shell panes.

## Quick Installation (Recommended)

`plugins/rex/init.lua` is embedded inside the `termcast-browser` binary via `//go:embed`. You do **not** need to clone this repository:

```sh
termcast-browser setup --plugin rex
rex config check && rex config reload
```

This writes `~/.config/rex/termcast-browser.lua`, backs up your existing `~/.config/rex/init.lua`, and adds an idempotent marker block. Preview with `--dry-run` or remove cleanly with `--uninstall`.

## Manual Configuration

If you prefer loading directly from a local checkout in `~/.config/rex/init.lua` (or `$REX_CONFIG`):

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

  -- Optional custom pane label string or function(host) -> string (default: "browser:<host>" or "browser:local").
  -- label = "browser",

  -- Focus the newly opened browser pane (default: true).
  focus = true,

  -- Optional: prompt in Rex's command palette instead of falling back to local mode when no SSH host is detected (default: false).
  prompt_on_missing = false,
})
```

## Usage

Inside any Rex pane:

1. Press `Shift+Ctrl+B` (or your configured `key`), or open the Rex command palette and run **Termcast Browser: Open Personal Browser**.
2. If an active SSH session (or remote Rex host) is detected, the plugin opens a right split running:

```sh
rex split --block <block_id> --split right --ratio 50 --label browser:<host> -- termcast-browser attach <host>
```

3. If no SSH session is active in the pane, the plugin automatically falls back to local mode:

```sh
rex split --block <block_id> --split right --ratio 50 --label browser:local -- termcast-browser attach
```

You can also pass an explicit host override from `rex do`:

```sh
rex do termcast_browser_open host=alice@devbox
```

## How SSH Host Detection Works

Because `rex block call process` intentionally omits process `argv[1:]` to protect secrets, the plugin inspects the active pane's process tree (`foreground`, `ancestors`, `child`) to find the `ssh` process PID, then reads its full argument vector from `/proc/<pid>/cmdline` on Linux (falling back to `ps -o args= -p <pid>` on macOS/POSIX) and parses standard OpenSSH flags (`-p`, `-i`, `-l`, `-L`, `-R`, `-D`, `-J`, `-o`, bundled flags, and `--`).

If the pane is hosted on a remote Rex server rather than running a local `ssh` client, the plugin falls back to matching the pane's `host_id` / server label against `rex hosts --json` (`ssh://...` endpoints).

If neither is found (and `prompt_on_missing` is `false`), the plugin opens the local **Personal Browser** in a right split.
