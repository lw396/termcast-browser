-- Rex thin adapter plugin for termcast-browser.
-- Intended responsibilities:
--   1. Bind a keymap to toggle/open a side browser pane for the active Agent pane.
--   2. Inspect the current pane's remote SSH host.
--   3. Split a side pane and invoke `termcast-browser attach <host>`.

local M = {}

function M.setup(_opts)
  -- TODO: wire Rex keybinding, SSH host inspection, and right-split pane launch.
end

return M
