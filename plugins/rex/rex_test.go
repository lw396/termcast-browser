package rex_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type configCheckReport struct {
	Exists      bool  `json:"exists"`
	Bindings    int   `json:"bindings"`
	Actions     []any `json:"actions"`
	Diagnostics []any `json:"diagnostics"`
}

func pluginPath() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "init.lua"
	}
	return filepath.Join(filepath.Dir(file), "init.lua")
}

func checkConfig(ctx context.Context, rexBin, configPath string) (configCheckReport, error) {
	out, err := exec.CommandContext(ctx, rexBin, "config", "check", "--json", configPath).CombinedOutput()
	if err != nil {
		return configCheckReport{}, fmt.Errorf("rex config check: %w\n%s", err, string(out))
	}
	var report configCheckReport
	if err := json.Unmarshal(out, &report); err != nil {
		return configCheckReport{}, fmt.Errorf("decode rex config check: %w", err)
	}
	return report, nil
}

func runLua(ctx context.Context, rexBin, script string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, rexBin, "do", "-e", script, "--json").CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("rex do: %w\n%s", err, string(out))
	}
	return out, nil
}

type mockRexFixture struct {
	blockListJSON string
	processJSON   string
	hostsJSON     string
}

type mockRexCLI struct {
	binPath string
	logPath string
}

func newMockRexCLI(t *testing.T, fixture mockRexFixture) *mockRexCLI {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	binPath := filepath.Join(dir, "mock-rex")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
case "${1:-}" in
  block)
    if [ "${2:-}" = "ls" ]; then
      printf '%%s\n' %q
      exit 0
    fi
    if [ "${2:-}" = "call" ] && [ "${3:-}" = "process" ]; then
      printf '%%s\n' %q
      exit 0
    fi
    ;;
  hosts)
    printf '%%s\n' %q
    exit 0
    ;;
  split)
    exit 0
    ;;
esac
printf 'unexpected mock rex args: %%s\n' "$*" >&2
exit 1
`, logPath, fixture.blockListJSON, fixture.processJSON, fixture.hostsJSON)

	if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write mock rex: %v", err)
	}
	return &mockRexCLI{binPath: binPath, logPath: logPath}
}

func (m *mockRexCLI) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func requireRexCLI(t *testing.T) string {
	t.Helper()
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex CLI not installed")
	}
	return rexBin
}

func TestLuaPluginConfigCheck(t *testing.T) {
	rexBin := requireRexCLI(t)
	pluginPath := pluginPath()

	t.Run("default setup registers action and keybind without diagnostics", func(t *testing.T) {
		cfg := fmt.Sprintf(`dofile(%q).setup({
  key = "shift+ctrl+b",
  ratio = 45,
  bin = "/usr/local/bin/termcast-browser",
  attach_args = { "--codec", "vp8" },
})
`, pluginPath)
		report := checkTempRexConfig(t, rexBin, cfg)
		if !report.Exists || report.Bindings != 1 || len(report.Actions) != 1 || len(report.Diagnostics) != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
	})

	t.Run("setup with key=false registers action without binding", func(t *testing.T) {
		cfg := fmt.Sprintf("dofile(%q).setup({ key = false })\n", pluginPath)
		report := checkTempRexConfig(t, rexBin, cfg)
		if report.Bindings != 0 || len(report.Actions) != 1 || len(report.Diagnostics) != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
	})
}

func checkTempRexConfig(t *testing.T, rexBin, cfg string) configCheckReport {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "init.lua")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	report, err := checkConfig(t.Context(), rexBin, cfgPath)
	if err != nil {
		t.Fatalf("checkConfig() error = %v", err)
	}
	return report
}

func TestLuaPluginParsesSSHAndBuildsSplitCommand(t *testing.T) {
	rexBin := requireRexCLI(t)
	script := fmt.Sprintf(`
local plugin = dofile(%q)
local function assert_eq(got, want, label)
  if got ~= want then error(label .. ": got " .. tostring(got) .. ", want " .. tostring(want), 0) end
end
assert_eq(plugin.parse_ssh_argv({ "ssh", "devbox" }), "devbox", "plain host")
assert_eq(plugin.parse_ssh_argv({ "ssh", "alice@devbox" }), "alice@devbox", "user@host")
assert_eq(
  plugin.parse_ssh_argv({ "/usr/bin/ssh", "-p", "2222", "-i", "/key", "-L", "8080:localhost:80", "-J", "jump", "-o", "StrictHostKeyChecking=no", "-tv", "alice@devbox", "tmux" }),
  "alice@devbox", "complex flags"
)
assert_eq(plugin.parse_ssh_argv({ "ssh", "-tlalice", "-p2222", "devbox" }), "alice@devbox", "bundled -tl")
assert_eq(plugin.parse_ssh_argv({ "ssh", "-v", "--", "devbox", "bash" }), "devbox", "double dash")
assert_eq(plugin.parse_ssh_argv({ "ssh", "ssh://valian@43.153.145.231" }), "valian@43.153.145.231", "ssh uri")
assert_eq(plugin.parse_ssh_argv({ "fish" }), nil, "non-ssh")
assert_eq(plugin.parse_ssh_argv({ "ssh", "-V" }), nil, "ssh -V")
assert_eq(plugin.parse_ssh_cmdline("/usr/bin/ssh\0-o\0ProxyCommand ssh -W %%h:%%p bastion\0alice@gpu-01\0"), "alice@gpu-01", "nul cmdline")
assert_eq(plugin.parse_ssh_cmdline('ssh -i "/tmp/my key" -p 2200 bob@devbox tmux'), "bob@devbox", "ps cmdline")

local argv = plugin.build_split_command({
  rex_bin = "/mock/rex", session_id = "session:work", block_id = "block:42",
  host = "alice@devbox", ratio = 0.45, bin = "/opt/bin/termcast-browser",
  attach_args = { "--codec", "vp8" }, focus = false,
})
assert_eq(
  table.concat(argv, " "),
  "/mock/rex split --session session:work --block block:42 --split right --ratio 45 --label browser:alice@devbox --focus=false -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox",
  "build_split_command"
)
local local_argv = plugin.build_split_command({
  rex_bin = "/mock/rex", block_id = "block:42",
  ratio = 50, bin = "/opt/bin/termcast-browser",
})
assert_eq(
  table.concat(local_argv, " "),
  "/mock/rex split --block block:42 --split right --ratio 50 --label browser:local -- /opt/bin/termcast-browser attach",
  "build_split_command local"
)
return { ok = true }
`, pluginPath())

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua() error = %v", err)
	}
}

func TestLuaPluginOpenWithMockRexCLI(t *testing.T) {
	rexBin := requireRexCLI(t)
	mock := newMockRexCLI(t, mockRexFixture{
		processJSON: `{"foreground":{"pid":4242,"name":"ssh","path":"/usr/bin/ssh","argv0":"ssh"}}`,
	})

	script := fmt.Sprintf(`
local plugin = dofile(%q)
local res = plugin.open({ block_id = "block:agent-7" }, {}, {
  rex_bin = %q, bin = "/opt/bin/termcast-browser", ratio = 45,
  attach_args = { "--codec", "vp8" }, use_cli = true,
  read_cmdline = function(pid)
    if pid == 4242 then return { "/usr/bin/ssh", "-p", "2222", "alice@devbox" } end
    return nil
  end,
})
if res.host ~= "alice@devbox" or res.block_id ~= "block:agent-7" then error("unexpected result", 0) end
return res
`, pluginPath(), mock.binPath)

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(open) error = %v", err)
	}
	wantSplit := "split --block block:agent-7 --split right --ratio 45 --label browser:alice@devbox -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox"
	if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
		t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
	}
}

func TestLuaPluginOpenFallsBackToLocalWithoutSSH(t *testing.T) {
	rexBin := requireRexCLI(t)
	mock := newMockRexCLI(t, mockRexFixture{
		blockListJSON: `{"blocks":[{"block_id":"block:local-2","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"local"}]}`,
		processJSON:   `{"foreground":{"pid":99,"name":"fish"}}`,
		hostsJSON:     `{"hosts":[]}`,
	})

	script := fmt.Sprintf(`
local plugin = dofile(%q)
local res = plugin.open({ block_id = "block:local-2" }, {}, {
  rex_bin = %q, use_cli = true,
  read_cmdline = function() return { "fish" } end,
})
if res.block_id ~= "block:local-2" or res.host ~= nil or res.mode ~= "local" then
  error("expected local fallback result, got mode=" .. tostring(res.mode) .. " host=" .. tostring(res.host), 0)
end
return res
`, pluginPath(), mock.binPath)

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(local-fallback) error = %v", err)
	}
	wantSplit := "split --block block:local-2 --split right --ratio 50 --label browser:local -- termcast-browser attach"
	if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
		t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
	}
}

func TestLuaPluginEnvDetectionAndRemoteHostFallback(t *testing.T) {
	rexBin := requireRexCLI(t)
	mock := newMockRexCLI(t, mockRexFixture{
		blockListJSON: `{"blocks":[{"block_id":"block:remote-4","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"remote-host-4"}]}`,
		processJSON:   `{"foreground":{"pid":555,"name":"fish"}}`,
		hostsJSON:     `{"hosts":[{"host":{"label":"gpu","host_id":"remote-host-4","endpoints":["ssh://valian@43.153.145.231"]}}]}`,
	})

	script := fmt.Sprintf(`
local plugin = dofile(%q)
local res = plugin.open({}, {}, {
  rex_bin = %q, use_cli = true,
  getenv = function(k) if k == "TERM_PROGRAM" then return "rex" end return nil end,
  read_cmdline = function() return { "fish" } end,
})
if res.block_id ~= "block:remote-4" or res.host ~= "valian@43.153.145.231" then
  error("unexpected remote host fallback result", 0)
end
local ok, err = pcall(plugin.open, {}, {}, {
  rex_bin = %q, use_cli = true,
  getenv = function(k) if k == "TERM_PROGRAM" then return "xterm" end return nil end,
})
if ok or not tostring(err):lower():find("rex", 1, true) then
  error("expected clear Rex env error, got: " .. tostring(err), 0)
end
return res
`, pluginPath(), mock.binPath, mock.binPath)

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(remote/env) error = %v", err)
	}
	wantSplit := "split --block block:remote-4 --split right --ratio 50 --label browser:valian@43.153.145.231 -- termcast-browser attach valian@43.153.145.231"
	if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
		t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
	}
}

func TestLuaPluginOpenViaNativeRexRPC(t *testing.T) {
	rexBin := requireRexCLI(t)
	script := fmt.Sprintf(`
local plugin = dofile(%q)
local split_call = nil
local res = plugin.open(
  { session_id = "session:s1", block_id = "block:b1" },
  {},
  {
    ratio = 45,
    bin = "/opt/bin/termcast-browser",
    attach_args = { "--codec", "vp8" },
    exec = function() error("CLI exec should not be called when native rex.call succeeds", 0) end,
    call = function(method, params)
      if method == "block.method" and params.method == "com.superlogical.terminal.process" then
        return { foreground = { pid = 99, name = "fish" } }
      end
      if method == "session.list_blocks" then
        return { blocks = { { block_id = "block:b1", host_id = "host-gpu-1", creator_name = "com.superlogical.terminal", placement = "placed" } } }
      end
      if method == "hosts.list" then
        return { hosts = { { host_id = "host-gpu-1", label = "gpu", endpoints = { "ssh://alice@gpu.example" } } } }
      end
      if method == "session.new_split" then
        split_call = params
        return { anchor_id = params.anchor_id, block_ids = { "block:new-9" }, split_ids = { "split:1" }, revision = 2 }
      end
      error("unexpected rpc method: " .. tostring(method), 0)
    end,
    read_cmdline = function() return { "fish" } end,
  }
)
if not split_call then error("session.new_split was not called", 0) end
if split_call.session_id ~= "session:s1" or split_call.anchor_id ~= "block:b1" then
  error("unexpected target ids", 0)
end
if split_call.direction ~= "horizontal" or split_call.side ~= "after" or split_call.focus ~= true then
  error("unexpected split geometry/focus", 0)
end
if math.abs(split_call.ratio - 0.55) > 1e-6 then
  error("ratio = " .. tostring(split_call.ratio) .. ", want 0.55 for 45%% right split", 0)
end
local blk = split_call.layout and split_call.layout.block
if not blk or blk.flavor ~= "com.superlogical.terminal.shell" or blk.label ~= "browser:alice@gpu.example" then
  error("unexpected split block spec", 0)
end
local cmd = table.concat(blk.options.command, " ")
if cmd ~= "/opt/bin/termcast-browser attach --codec vp8 alice@gpu.example" then
  error("unexpected command: " .. cmd, 0)
end
if res.new_block_id ~= "block:new-9" or res.host ~= "alice@gpu.example" or res.mode ~= "remote" then
  error("unexpected open result", 0)
end
return res
`, pluginPath())

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(native-rpc) error = %v", err)
	}
}

func TestLuaPluginOpenCLISpawnErrorSurfacesReason(t *testing.T) {
	rexBin := requireRexCLI(t)
	script := fmt.Sprintf(`
local plugin = dofile(%q)
local ok, err = pcall(plugin.open, { block_id = "block:b1" }, {}, {
  use_cli = true,
  exec = function() return nil, "rex: executable file not found in PATH" end,
})
if ok then error("expected error when exec fails to spawn", 0) end
if not tostring(err):find("executable file not found in PATH", 1, true) then
  error("error did not surface exec spawn failure: " .. tostring(err), 0)
end
return { ok = true }
`, pluginPath())

	if _, err := runLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(cli-spawn-err) error = %v", err)
	}
}
