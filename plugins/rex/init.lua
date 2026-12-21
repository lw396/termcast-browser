-- Rex thin adapter plugin for termcast-browser.
-- Usage in ~/.config/rex/init.lua:
--   dofile("/path/to/termcast-browser/plugins/rex/init.lua").setup({
--     key = "shift+ctrl+b",
--     ratio = 50,
--     bin = "termcast-browser",
--   })

local M = {}

local TERMINAL = "com.superlogical.terminal"
local TERMINAL_SHELL = "com.superlogical.terminal.shell"
local DEFAULT_ACTION = "termcast_browser_open"
local DEFAULT_KEY = "shift+ctrl+b"
local DEFAULT_RATIO = 50
local DEFAULT_BIN = "termcast-browser"
local DEFAULT_REX_BIN = "rex"

local SSH_VALUE_OPTIONS = {
  B = true, b = true, c = true, D = true, E = true, e = true, F = true,
  I = true, i = true, J = true, L = true, l = true, m = true, O = true,
  o = true, P = true, p = true, Q = true, R = true, S = true, W = true,
  w = true,
}

local function trim(s)
  if type(s) ~= "string" then return "" end
  return (s:gsub("^%s+", ""):gsub("%s+$", ""))
end

local function is_ssh_binary(arg0)
  if type(arg0) ~= "string" or arg0 == "" then return false end
  local base = arg0:match("([^/\\]+)$") or arg0
  if base:sub(1, 1) == "-" then base = base:sub(2) end
  return base == "ssh" or base == "ssh.exe"
end

local function normalize_ssh_destination(dest, login_user)
  dest = trim(dest)
  if dest == "" then return nil end
  if dest:sub(1, 6) == "ssh://" then
    local rest = dest:sub(7):gsub("/+$", "")
    if rest ~= "" and not rest:find("[:/]") then
      return rest
    end
    return dest
  end
  if login_user ~= nil and login_user ~= "" and not dest:find("@", 1, true) then
    return login_user .. "@" .. dest
  end
  return dest
end

local function parse_ssh_flag_cluster(flags, argv, idx)
  for pos = 1, #flags do
    local ch = flags:sub(pos, pos)
    if SSH_VALUE_OPTIONS[ch] then
      local rest = flags:sub(pos + 1)
      if rest ~= "" then
        if ch == "l" then return rest, false end
        return nil, false
      end
      if idx + 1 > #argv then return nil, false end
      if ch == "l" then return argv[idx + 1], true end
      return nil, true
    end
  end
  return nil, false
end

function M.parse_ssh_argv(argv)
  if type(argv) ~= "table" or #argv < 2 or not is_ssh_binary(argv[1]) then
    return nil
  end

  local login_user = nil
  local dest = nil
  local i = 2
  while i <= #argv do
    local arg = argv[i]
    if arg == "--" then
      if i + 1 <= #argv then dest = argv[i + 1] end
      break
    elseif type(arg) ~= "string" or arg == "" then
      i = i + 1
    elseif arg:sub(1, 1) ~= "-" or arg == "-" then
      dest = arg
      break
    else
      local user, consumed_next = parse_ssh_flag_cluster(arg:sub(2), argv, i)
      if user ~= nil then login_user = user end
      if consumed_next then i = i + 1 end
      i = i + 1
    end
  end

  return normalize_ssh_destination(dest, login_user)
end

local function split_nul_args(raw)
  local argv = {}
  local start = 1
  local len = #raw
  while start <= len do
    local nul = raw:find("\0", start, true)
    local stop = nul and (nul - 1) or len
    if stop >= start then
      argv[#argv + 1] = raw:sub(start, stop)
    end
    if not nul then break end
    start = nul + 1
  end
  return argv
end

local function split_shell_args(line)
  local argv = {}
  local cur = {}
  local quote = nil
  local escaped = false

  for i = 1, #line do
    local ch = line:sub(i, i)
    if escaped then
      cur[#cur + 1] = ch
      escaped = false
    elseif quote == "'" then
      if ch == "'" then
        quote = nil
      else
        cur[#cur + 1] = ch
      end
    elseif ch == "\\" then
      escaped = true
    elseif quote == '"' then
      if ch == '"' then
        quote = nil
      else
        cur[#cur + 1] = ch
      end
    elseif ch == "'" or ch == '"' then
      quote = ch
    elseif ch == " " or ch == "\t" or ch == "\n" or ch == "\r" then
      if #cur > 0 then
        argv[#argv + 1] = table.concat(cur)
        cur = {}
      end
    else
      cur[#cur + 1] = ch
    end
  end
  if #cur > 0 then
    argv[#argv + 1] = table.concat(cur)
  end
  return argv
end

function M.parse_ssh_cmdline(raw)
  if type(raw) ~= "string" or raw == "" then return nil end
  if raw:find("\0", 1, true) then
    return M.parse_ssh_argv(split_nul_args(raw))
  end
  return M.parse_ssh_argv(split_shell_args(raw))
end

local function default_exec(argv, exec_opts)
  if type(rex) == "table" and rex.exec ~= nil then
    return rex.exec(argv, exec_opts or { timeout = 10 })
  end
  error("termcast-browser: rex.exec is unavailable in this Lua runtime", 0)
end

local function default_read_cmdline(pid, exec_fn)
  if type(pid) ~= "number" or pid <= 0 then return nil end
  local proc_path = "/proc/" .. tostring(math.floor(pid)) .. "/cmdline"
  local file = io.open(proc_path, "rb")
  if file ~= nil then
    local raw = file:read("*a")
    file:close()
    if type(raw) == "string" and raw ~= "" then
      return split_nul_args(raw)
    end
  end

  local res = exec_fn({ "ps", "-o", "args=", "-p", tostring(math.floor(pid)) }, { timeout = 5 })
  if type(res) == "table" and res.ok and type(res.stdout) == "string" and trim(res.stdout) ~= "" then
    return split_shell_args(res.stdout)
  end
  return nil
end

local function looks_like_ssh_process(proc)
  if type(proc) ~= "table" then return false end
  return is_ssh_binary(proc.name)
    or is_ssh_binary(proc.path)
    or is_ssh_binary(proc.invoked_path)
    or is_ssh_binary(proc.argv0)
end

function M.extract_ssh_destination(proc_info, read_cmdline_fn)
  if type(proc_info) ~= "table" then return nil end
  local candidates = {}
  if type(proc_info.foreground) == "table" then
    candidates[#candidates + 1] = proc_info.foreground
  end
  if type(proc_info.ancestors) == "table" then
    for _, anc in ipairs(proc_info.ancestors) do
      if type(anc) == "table" then candidates[#candidates + 1] = anc end
    end
  end
  if type(proc_info.child) == "table" then
    candidates[#candidates + 1] = proc_info.child
  end

  for _, proc in ipairs(candidates) do
    if looks_like_ssh_process(proc) and type(proc.pid) == "number" and proc.pid > 0 then
      local cmdline = read_cmdline_fn(proc.pid)
      local host = nil
      if type(cmdline) == "table" then
        host = M.parse_ssh_argv(cmdline)
      elseif type(cmdline) == "string" then
        host = M.parse_ssh_cmdline(cmdline)
      end
      if host ~= nil then return host end
    end
  end
  return nil
end

local function normalize_ratio(ratio)
  if ratio == nil then return DEFAULT_RATIO end
  if type(ratio) ~= "number" then
    error("termcast-browser: split ratio must be a number", 0)
  end
  if ratio > 0 and ratio < 1 then
    ratio = math.floor(ratio * 100 + 0.5)
  else
    ratio = math.floor(ratio + 0.5)
  end
  if ratio < 1 or ratio > 99 then
    error("termcast-browser: split ratio must be between 1 and 99 (got " .. tostring(ratio) .. ")", 0)
  end
  return ratio
end

local function normalize_bin(bin)
  if bin == nil then return { DEFAULT_BIN } end
  if type(bin) == "string" then
    if trim(bin) == "" then return { DEFAULT_BIN } end
    return { bin }
  end
  if type(bin) == "table" and #bin > 0 then
    local out = {}
    for _, part in ipairs(bin) do out[#out + 1] = tostring(part) end
    return out
  end
  error("termcast-browser: bin must be a non-empty string or argv table", 0)
end

local function resolve_split_label(label, host)
  local target = host ~= "" and host or "local"
  if type(label) == "function" then
    label = label(host ~= "" and host or nil)
  end
  if type(label) ~= "string" or trim(label) == "" then
    return "browser:" .. target
  end
  return label
end

local function append_attach_argv(argv, spec, host)
  for _, part in ipairs(normalize_bin(spec.bin)) do
    argv[#argv + 1] = part
  end
  argv[#argv + 1] = "attach"
  if type(spec.attach_args) == "table" then
    for _, extra in ipairs(spec.attach_args) do
      argv[#argv + 1] = tostring(extra)
    end
  end
  if host ~= "" then
    argv[#argv + 1] = host
  end
end

function M.build_split_command(spec)
  spec = spec or {}
  local block_id = trim(spec.block_id)
  if block_id == "" then
    error("termcast-browser: block_id is required to open a Rex split", 0)
  end
  local host = trim(spec.host)

  local rex_bin = trim(spec.rex_bin)
  if rex_bin == "" then rex_bin = DEFAULT_REX_BIN end
  local argv = { rex_bin, "split" }
  local session_id = trim(spec.session_id)
  if session_id ~= "" then
    argv[#argv + 1] = "--session"
    argv[#argv + 1] = session_id
  end
  argv[#argv + 1] = "--block"
  argv[#argv + 1] = block_id
  argv[#argv + 1] = "--split"
  argv[#argv + 1] = "right"
  argv[#argv + 1] = "--ratio"
  argv[#argv + 1] = tostring(normalize_ratio(spec.ratio))
  argv[#argv + 1] = "--label"
  argv[#argv + 1] = resolve_split_label(spec.label, host)
  if spec.focus == false then
    argv[#argv + 1] = "--focus=false"
  end
  argv[#argv + 1] = "--"
  append_attach_argv(argv, spec, host)
  return argv
end

function M.build_split_rpc_params(spec)
  spec = spec or {}
  local session_id = trim(spec.session_id)
  if session_id == "" then
    error("termcast-browser: session_id is required for session.new_split", 0)
  end
  local block_id = trim(spec.block_id)
  if block_id == "" then
    error("termcast-browser: block_id is required to open a Rex split", 0)
  end
  local host = trim(spec.host)
  local new_pct = normalize_ratio(spec.ratio)
  local command = {}
  append_attach_argv(command, spec, host)
  return {
    session_id = session_id,
    anchor_id = block_id,
    direction = "horizontal",
    side = "after",
    ratio = (100 - new_pct) / 100,
    focus = spec.focus ~= false,
    layout = {
      block = {
        flavor = TERMINAL_SHELL,
        label = resolve_split_label(spec.label, host),
        options = {
          command = command,
        },
      },
    },
  }
end

local function can_use_rpc(run)
  return not run.opts.use_cli and type(run.call_fn) == "function"
end

local function rex_cli_json(run, cli_args)
  local argv = { run.rex_bin }
  for _, part in ipairs(cli_args) do argv[#argv + 1] = part end
  local res = run.exec_fn(argv, { timeout = 10 })
  if type(res) ~= "table" or not res.ok then
    return nil
  end
  if type(rex) ~= "table" or type(rex.json) ~= "table" or type(rex.json.decode) ~= "function" then
    return nil
  end
  local ok, decoded = pcall(rex.json.decode, res.stdout or "")
  if not ok or type(decoded) ~= "table" then return nil end
  return decoded
end

local function list_blocks(run)
  if can_use_rpc(run) and run.session_id ~= "" then
    local ok, data = pcall(run.call_fn, "session.list_blocks", { session_id = run.session_id })
    if ok and type(data) == "table" and type(data.blocks) == "table" then
      return data.blocks
    end
  end
  local cli_args = { "block", "ls" }
  if run.session_id ~= "" then
    cli_args[#cli_args + 1] = "--session"
    cli_args[#cli_args + 1] = run.session_id
  end
  cli_args[#cli_args + 1] = "--json"
  local data = rex_cli_json(run, cli_args)
  if type(data) == "table" and type(data.blocks) == "table" then
    return data.blocks
  end
  return nil
end

local function resolve_session_id(ctx, args, opts)
  local getenv = opts.getenv or os.getenv
  local explicit = (type(args) == "table" and trim(args.session_id)) or ""
  if explicit ~= "" then return explicit end
  local ctx_id = (type(ctx) == "table" and trim(ctx.session_id)) or ""
  if ctx_id ~= "" then return ctx_id end
  if not opts.use_cli and type(rex) == "table" then
    local rex_id = trim(rex.session_id)
    if rex_id ~= "" then return rex_id end
  end
  return trim(getenv("REX_SESSION"))
end

local function resolve_block_id(run)
  local getenv = run.opts.getenv or os.getenv
  local explicit = (type(run.args) == "table" and trim(run.args.block_id)) or ""
  if explicit ~= "" then return explicit end

  local ctx_id = (type(run.ctx) == "table" and trim(run.ctx.block_id)) or ""
  if ctx_id ~= "" then return ctx_id end

  if not run.opts.use_cli and type(rex) == "table" then
    local rex_id = trim(rex.block_id)
    if rex_id ~= "" then return rex_id end
  end

  local env_id = trim(getenv("REX_BLOCK"))
  if env_id ~= "" then return env_id end

  if trim(getenv("TERM_PROGRAM")) ~= "rex" then
    error("termcast-browser: not running inside a Rex terminal (set REX_BLOCK or trigger from a Rex pane).", 0)
  end

  local blocks = list_blocks(run)
  if blocks ~= nil then
    for _, block in ipairs(blocks) do
      if block.creator_name == TERMINAL and block.placement == "placed" and trim(block.block_id) ~= "" then
        return block.block_id
      end
    end
  end
  error("termcast-browser: no active Rex terminal pane found.", 0)
end

local function resolve_session_for_block(run)
  if run.session_id ~= "" then return run.session_id end
  if not can_use_rpc(run) then return "" end
  local ok, listed = pcall(run.call_fn, "session.list")
  if not ok or type(listed) ~= "table" or type(listed.sessions) ~= "table" then
    return ""
  end
  for _, sess in ipairs(listed.sessions) do
    local sid = type(sess) == "table" and trim(sess.session_id) or ""
    if sid ~= "" then
      local bok, bdata = pcall(run.call_fn, "session.list_blocks", { session_id = sid })
      if bok and type(bdata) == "table" and type(bdata.blocks) == "table" then
        for _, block in ipairs(bdata.blocks) do
          if type(block) == "table" and block.block_id == run.block_id then
            return sid
          end
        end
      end
    end
  end
  return ""
end

local function fetch_process_info(run)
  if can_use_rpc(run) then
    local session_id = resolve_session_for_block(run)
    if session_id ~= "" then
      local ok, info = pcall(run.call_fn, "block.method", {
        session_id = session_id,
        block_id = run.block_id,
        method = TERMINAL .. ".process",
      })
      if ok and type(info) == "table" then return info end
    end
    if type(rex) == "table" and type(rex.block) == "table" and type(rex.block.call) == "function" then
      local call_args = { block_id = run.block_id }
      if session_id ~= "" then
        call_args.session_id = session_id
      end
      local ok, info = pcall(rex.block.call, TERMINAL, "process", call_args)
      if ok and type(info) == "table" then return info end
    end
    return nil
  end
  local cli_args = { "block", "call", "process" }
  if run.session_id ~= "" then
    cli_args[#cli_args + 1] = "--session"
    cli_args[#cli_args + 1] = run.session_id
  end
  cli_args[#cli_args + 1] = "--block"
  cli_args[#cli_args + 1] = run.block_id
  return rex_cli_json(run, cli_args)
end

local function endpoint_to_ssh_host(host_detail)
  if type(host_detail) ~= "table" then return nil end
  if type(host_detail.endpoints) == "table" then
    for _, ep in ipairs(host_detail.endpoints) do
      if type(ep) == "string" and ep:sub(1, 6) == "ssh://" then
        local normalized = normalize_ssh_destination(ep, nil)
        if normalized ~= nil then return normalized end
      end
    end
  end
  local label = trim(host_detail.label)
  if label ~= "" then return label end
  return nil
end

function M.resolve_remote_host(block_host_id, server_label, hosts_payload)
  if type(hosts_payload) ~= "table" or type(hosts_payload.hosts) ~= "table" then
    return nil
  end
  for _, entry in ipairs(hosts_payload.hosts) do
    local detail = type(entry) == "table" and (type(entry.host) == "table" and entry.host or entry) or nil
    if type(detail) == "table" then
      local id_match = block_host_id ~= nil and block_host_id ~= "" and detail.host_id == block_host_id
      local label_match = server_label ~= nil and server_label ~= "" and detail.label == server_label
      if id_match or label_match then
        local resolved = endpoint_to_ssh_host(detail)
        if resolved ~= nil then return resolved end
      end
    end
  end
  return nil
end

local function resolve_remote_rex_host(run)
  local server_label = (type(run.ctx) == "table" and trim(run.ctx.server)) or ""
  local block_host_id = ""
  local blocks = list_blocks(run)
  if blocks ~= nil then
    for _, block in ipairs(blocks) do
      if block.block_id == run.block_id then
        block_host_id = trim(block.host_id)
        break
      end
    end
  end
  if block_host_id == "" and server_label == "" then return nil end
  local hosts = nil
  if can_use_rpc(run) then
    local ok, data = pcall(run.call_fn, "hosts.list")
    if ok and type(data) == "table" then
      hosts = data
    end
  else
    hosts = rex_cli_json(run, { "hosts", "--json" })
  end
  return M.resolve_remote_host(block_host_id, server_label, hosts)
end

local function prompt_for_host()
  if type(rex) ~= "table" or type(rex.ui) ~= "table" or type(rex.ui.input) ~= "function" then
    return nil, false
  end
  local answer = rex.ui.input({
    title = "Termcast Browser",
    placeholder = "SSH host (e.g. user@devbox)",
    confirm = "Open Personal Browser",
  })
  if answer == nil then return nil, true end
  local text = trim(type(answer) == "table" and answer.text or answer)
  if text == "" then return nil, true end
  return text, true
end

local function build_run_context(ctx, args, opts)
  ctx = ctx or {}
  args = args or {}
  opts = opts or {}
  local rex_bin = trim(opts.rex_bin)
  if rex_bin == "" then rex_bin = DEFAULT_REX_BIN end
  local call_fn = opts.call
  if call_fn == nil and type(rex) == "table" and type(rex.call) == "function" then
    call_fn = rex.call
  end
  local run = {
    ctx = ctx,
    args = args,
    opts = opts,
    exec_fn = opts.exec or default_exec,
    call_fn = call_fn,
    rex_bin = rex_bin,
    session_id = resolve_session_id(ctx, args, opts),
  }
  run.block_id = resolve_block_id(run)
  return run
end

local function resolve_target_host(run)
  local host = trim(run.args.host)
  if host ~= "" then return host, false end

  local proc_info = fetch_process_info(run)
  local read_fn = run.opts.read_cmdline or function(pid) return default_read_cmdline(pid, run.exec_fn) end
  host = M.extract_ssh_destination(proc_info, read_fn) or ""
  if host ~= "" then return host, false end

  host = resolve_remote_rex_host(run) or ""
  if host ~= "" then return host, false end

  if run.opts.prompt_on_missing == true then
    local prompted, handled = prompt_for_host()
    if handled then
      return prompted or "", prompted == nil
    end
  end
  return "", false
end

local function open_split_via_rpc(run, split_spec, host)
  local session_id = resolve_session_for_block(run)
  if session_id == "" then
    return nil, false
  end
  split_spec.session_id = session_id
  local params = M.build_split_rpc_params(split_spec)
  local ok, res, rpc_err = pcall(run.call_fn, "session.new_split", params)
  if not ok then
    local target = host ~= "" and host or "local"
    error("termcast-browser: couldn't open right split for " .. target .. ": " .. trim(tostring(res)), 0)
  end
  if type(res) ~= "table" then
    local target = host ~= "" and host or "local"
    local why = trim(tostring(rpc_err or ""))
    if why == "" then why = "session.new_split failed" end
    error("termcast-browser: couldn't open right split for " .. target .. ": " .. why, 0)
  end
  return res, true
end

function M.open(ctx, args, opts)
  local run = build_run_context(ctx, args, opts)
  local host, canceled = resolve_target_host(run)
  if canceled then return nil end

  local split_spec = {
    rex_bin = run.rex_bin,
    session_id = run.session_id,
    block_id = run.block_id,
    host = host,
    ratio = run.opts.ratio,
    bin = run.opts.bin,
    attach_args = run.opts.attach_args,
    label = run.opts.label,
    focus = run.opts.focus,
  }
  local split_argv = M.build_split_command(split_spec)
  local mode = host ~= "" and "remote" or "local"

  if can_use_rpc(run) then
    local rpc_res, used = open_split_via_rpc(run, split_spec, host)
    if used then
      local new_block_id = type(rpc_res.block_ids) == "table" and rpc_res.block_ids[1] or nil
      return {
        block_id = run.block_id,
        new_block_id = new_block_id,
        host = host ~= "" and host or nil,
        mode = mode,
        argv = split_argv,
      }
    end
  end

  local res, exec_err = run.exec_fn(split_argv, { timeout = 15 })
  if type(res) ~= "table" or not res.ok then
    local target = host ~= "" and host or "local"
    local why = type(res) == "table" and trim(res.stderr) or trim(tostring(exec_err or ""))
    if why == "" then
      if type(res) == "table" and res.code ~= nil then
        why = "rex split exited with code " .. tostring(res.code)
      else
        why = "rex split failed"
      end
    end
    error("termcast-browser: couldn't open right split for " .. target .. ": " .. why, 0)
  end
  return {
    block_id = run.block_id,
    host = host ~= "" and host or nil,
    mode = mode,
    argv = split_argv,
  }
end

function M.setup(opts)
  opts = opts or {}
  local action_name = trim(opts.action_name)
  if action_name == "" then action_name = DEFAULT_ACTION end

  rex.action({
    name = action_name,
    title = "Termcast Browser: Open Personal Browser",
    description = "Inspect the active Rex pane's SSH host and open the Personal Browser (remote over SSH, or local mode if no SSH session is active) in a right split.",
    category = "Termcast Browser",
    keywords = "termcast browser ssh personal browser viewer split",
    args = {
      host = "string?",
      block_id = "string?",
    },
    run = function(ctx, args)
      return M.open(ctx, args, opts)
    end,
  })

  local key = opts.key
  if key == nil then key = DEFAULT_KEY end
  if key ~= false and type(key) == "string" and trim(key) ~= "" then
    rex.bind(key, action_name)
  end

  return M
end

return M
