package rex_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/plugins/rex"
)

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
	pluginPath := rex.PluginPath()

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

func checkTempRexConfig(t *testing.T, rexBin, cfg string) rex.ConfigCheckReport {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "init.lua")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	report, err := rex.CheckConfig(t.Context(), rexBin, cfgPath)
	if err != nil {
		t.Fatalf("CheckConfig() error = %v", err)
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
`, rex.PluginPath())

	if _, err := rex.RunLua(t.Context(), rexBin, script); err != nil {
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
`, rex.PluginPath(), mock.binPath)

	if _, err := rex.RunLua(t.Context(), rexBin, script); err != nil {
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
`, rex.PluginPath(), mock.binPath)

	if _, err := rex.RunLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(local-fallback) error = %v", err)
	}
	wantSplit := "split --block block:local-2 --split right --ratio 50 --label browser:local -- termcast-browser attach"
	if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
		t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
	}
}

func TestEmbeddedInitLuaMatchesDiskFile(t *testing.T) {
	disk, err := os.ReadFile(rex.PluginPath())
	if err != nil {
		t.Fatalf("read init.lua: %v", err)
	}
	if string(rex.EmbeddedInitLua) != string(disk) {
		t.Fatalf("EmbeddedInitLua does not match %s", rex.PluginPath())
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
`, rex.PluginPath(), mock.binPath, mock.binPath)

	if _, err := rex.RunLua(t.Context(), rexBin, script); err != nil {
		t.Fatalf("RunLua(remote/env) error = %v", err)
	}
	wantSplit := "split --block block:remote-4 --split right --ratio 50 --label browser:valian@43.153.145.231 -- termcast-browser attach valian@43.153.145.231"
	if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
		t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
	}
}
