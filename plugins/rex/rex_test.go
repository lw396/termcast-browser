package rex

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseSSHArgv(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
		ok   bool
	}{
		{
			name: "plain host",
			argv: []string{"ssh", "devbox"},
			want: "devbox",
			ok:   true,
		},
		{
			name: "user at host",
			argv: []string{"ssh", "alice@devbox"},
			want: "alice@devbox",
			ok:   true,
		},
		{
			name: "full path with common options and remote command",
			argv: []string{
				"/usr/bin/ssh",
				"-p", "2222",
				"-i", "/home/alice/.ssh/id_ed25519",
				"-L", "8080:127.0.0.1:8080",
				"-J", "jump@bastion",
				"-o", "StrictHostKeyChecking=no",
				"-t", "-v",
				"alice@devbox.internal",
				"tmux", "attach",
			},
			want: "alice@devbox.internal",
			ok:   true,
		},
		{
			name: "bundled flags and inline option values",
			argv: []string{"ssh", "-tv", "-p2222", "-i~/.ssh/key", "-l", "deploy", "devbox"},
			want: "deploy@devbox",
			ok:   true,
		},
		{
			name: "bundled boolean plus inline login user",
			argv: []string{"ssh", "-tlalice", "devbox"},
			want: "alice@devbox",
			ok:   true,
		},
		{
			name: "explicit user in destination overrides -l",
			argv: []string{"ssh", "-l", "ignored", "bob@devbox"},
			want: "bob@devbox",
			ok:   true,
		},
		{
			name: "double dash terminator",
			argv: []string{"ssh", "-v", "--", "devbox", "bash", "-l"},
			want: "devbox",
			ok:   true,
		},
		{
			name: "option value containing ssh text",
			argv: []string{"ssh", "-o", "ProxyCommand ssh -W %h:%p bastion", "prod-box"},
			want: "prod-box",
			ok:   true,
		},
		{
			name: "ssh URI without port normalizes to user@host",
			argv: []string{"ssh", "ssh://valian@43.153.145.231"},
			want: "valian@43.153.145.231",
			ok:   true,
		},
		{
			name: "ssh URI with port preserved",
			argv: []string{"ssh", "ssh://valian@43.153.145.231:2222"},
			want: "ssh://valian@43.153.145.231:2222",
			ok:   true,
		},
		{
			name: "non-ssh command rejected",
			argv: []string{"vim", "ssh_config"},
			want: "",
			ok:   false,
		},
		{
			name: "ssh version flag without host",
			argv: []string{"ssh", "-V"},
			want: "",
			ok:   false,
		},
		{
			name: "dangling option without destination",
			argv: []string{"ssh", "-p", "2222"},
			want: "",
			ok:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseSSHArgv(tc.argv)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ParseSSHArgv(%q) = (%q, %v), want (%q, %v)", tc.argv, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestParseSSHCmdline(t *testing.T) {
	t.Run("procfs nul-delimited cmdline", func(t *testing.T) {
		raw := []byte("/usr/bin/ssh\x00-o\x00ProxyCommand ssh -W %h:%p bastion\x00alice@gpu-01\x00")
		got, ok := ParseSSHCmdline(raw)
		if !ok || got != "alice@gpu-01" {
			t.Fatalf("ParseSSHCmdline(procfs) = (%q, %v), want (%q, true)", got, ok, "alice@gpu-01")
		}
	})

	t.Run("ps space-delimited with quotes", func(t *testing.T) {
		raw := []byte(`ssh -i "/tmp/my key" -o 'StrictHostKeyChecking=no' -p 2200 bob@devbox tmux`)
		got, ok := ParseSSHCmdline(raw)
		if !ok || got != "bob@devbox" {
			t.Fatalf("ParseSSHCmdline(ps) = (%q, %v), want (%q, true)", got, ok, "bob@devbox")
		}
	})
}

func TestBuildSplitArgs(t *testing.T) {
	t.Run("default right split args", func(t *testing.T) {
		got, err := BuildSplitArgs(SplitSpec{
			BlockID: "block:123",
			Host:    "alice@devbox",
		})
		if err != nil {
			t.Fatalf("BuildSplitArgs() error = %v", err)
		}
		want := []string{
			"split",
			"--block", "block:123",
			"--split", "right",
			"--ratio", "50",
			"--label", "browser:alice@devbox",
			"--",
			"termcast-browser", "attach", "alice@devbox",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("BuildSplitArgs() = %q, want %q", got, want)
		}
	})

	t.Run("custom ratio binary label attach args and focus false", func(t *testing.T) {
		got, err := BuildSplitArgs(SplitSpec{
			SessionID:   "session:work",
			BlockID:     "block:123",
			Host:        "alice@devbox",
			Ratio:       40,
			TermcastBin: "/usr/local/bin/termcast-browser",
			Label:       "personal",
			Focus:       new(false),
			AttachArgs:  []string{"--codec", "vp8"},
		})
		if err != nil {
			t.Fatalf("BuildSplitArgs() error = %v", err)
		}
		want := []string{
			"split",
			"--session", "session:work",
			"--block", "block:123",
			"--split", "right",
			"--ratio", "40",
			"--label", "personal",
			"--focus=false",
			"--",
			"/usr/local/bin/termcast-browser", "attach", "--codec", "vp8", "alice@devbox",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("BuildSplitArgs() = %q, want %q", got, want)
		}
	})

	t.Run("invalid ratio rejected", func(t *testing.T) {
		if _, err := BuildSplitArgs(SplitSpec{BlockID: "block:1", Host: "devbox", Ratio: 100}); err == nil {
			t.Fatal("expected error for ratio 100")
		}
	})
}

func TestOpenWithMockRexCLI(t *testing.T) {
	t.Run("REX_BLOCK foreground ssh with flags opens right split", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			processJSON: `{"foreground":{"pid":4242,"name":"ssh","path":"/usr/bin/ssh","argv0":"ssh"}}`,
		})

		res, err := Open(t.Context(), Config{
			RexBin:      mock.binPath,
			TermcastBin: "/opt/bin/termcast-browser",
			Ratio:       45,
			AttachArgs:  []string{"--codec", "vp8"},
			Env:         []string{"REX_BLOCK=block:agent-1"},
			ReadCmdline: func(pid int) ([]string, error) {
				if pid != 4242 {
					return nil, fmt.Errorf("unexpected pid %d", pid)
				}
				return []string{"/usr/bin/ssh", "-p", "2222", "-i", "/key", "alice@devbox"}, nil
			},
		})
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		if res.Host != "alice@devbox" || res.BlockID != "block:agent-1" {
			t.Fatalf("Open() = %+v, want Host=alice@devbox BlockID=block:agent-1", res)
		}

		calls := mock.calls(t)
		wantSplit := "split --block block:agent-1 --split right --ratio 45 --label browser:alice@devbox -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox"
		if !slices.Contains(calls, wantSplit) {
			t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
		}
	})

	t.Run("TERM_PROGRAM=rex discovers block and parses ancestor ssh", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			blockListJSON: `{"blocks":[{"block_id":"block:term-9","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"local-host"}]}`,
			processJSON:   `{"foreground":{"pid":9001,"name":"claude"},"ancestors":[{"pid":9000,"name":"ssh","argv0":"ssh"}]}`,
		})

		res, err := Open(t.Context(), Config{
			RexBin: mock.binPath,
			Env:    []string{"TERM_PROGRAM=rex"},
			ReadCmdline: func(pid int) ([]string, error) {
				if pid == 9000 {
					return []string{"ssh", "-t", "gpu-box", "claude"}, nil
				}
				return nil, os.ErrNotExist
			},
		})
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		if res.Host != "gpu-box" || res.BlockID != "block:term-9" {
			t.Fatalf("Open() = %+v, want Host=gpu-box BlockID=block:term-9", res)
		}
	})

	t.Run("remote Rex host_id fallback extracts ssh endpoint", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			blockListJSON: `{"blocks":[{"block_id":"block:remote-1","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"remote-host-uuid"}]}`,
			processJSON:   `{"foreground":{"pid":555,"name":"fish"},"child":{"pid":555,"name":"fish"}}`,
			hostsJSON:     `{"home":{"this_machine":true},"hosts":[{"host":{"label":"prod","host_id":"remote-host-uuid","endpoints":["ssh://valian@43.153.145.231"]}}]}`,
		})

		res, err := Open(t.Context(), Config{
			RexBin: mock.binPath,
			Env:    []string{"REX_BLOCK=block:remote-1"},
			ReadCmdline: func(int) ([]string, error) {
				return []string{"fish"}, nil
			},
		})
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		if res.Host != "valian@43.153.145.231" {
			t.Fatalf("Open().Host = %q, want %q", res.Host, "valian@43.153.145.231")
		}
	})

	t.Run("no SSH host returns clear non-destructive error without splitting", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			blockListJSON: `{"blocks":[{"block_id":"block:local-1","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"local-host"}]}`,
			processJSON:   `{"foreground":{"pid":777,"name":"fish"},"child":{"pid":777,"name":"fish"}}`,
			hostsJSON:     `{"home":{"this_machine":true},"hosts":[]}`,
		})

		_, err := Open(t.Context(), Config{
			RexBin: mock.binPath,
			Env:    []string{"REX_BLOCK=block:local-1"},
			ReadCmdline: func(int) ([]string, error) {
				return []string{"fish"}, nil
			},
		})
		if err == nil {
			t.Fatal("expected error when no SSH host is detected")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "ssh") {
			t.Fatalf("error = %q, want clear message mentioning SSH", err.Error())
		}
		for _, call := range mock.calls(t) {
			if strings.HasPrefix(call, "split ") {
				t.Fatalf("unexpected split call on missing SSH host: %q", call)
			}
		}
	})

	t.Run("outside Rex environment fails cleanly without calling rex", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{})

		_, err := Open(t.Context(), Config{
			RexBin: mock.binPath,
			Env:    []string{"TERM_PROGRAM=xterm"},
		})
		if err == nil {
			t.Fatal("expected error outside Rex environment")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "rex") {
			t.Fatalf("error = %q, want message mentioning Rex", err.Error())
		}
		if calls := mock.calls(t); len(calls) != 0 {
			t.Fatalf("unexpected rex calls outside Rex env: %q", calls)
		}
	})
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
	blockFile := filepath.Join(dir, "blocks.json")
	procFile := filepath.Join(dir, "process.json")
	hostsFile := filepath.Join(dir, "hosts.json")

	writeFixture := func(path, data string) {
		if data == "" {
			data = "{}"
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFixture(blockFile, fixture.blockListJSON)
	writeFixture(procFile, fixture.processJSON)
	writeFixture(hostsFile, fixture.hostsJSON)

	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case "$1 $2 $3" in
  "block ls --json")
    cat %q
    ;;
  "block call process")
    cat %q
    ;;
  "hosts --json"*)
    cat %q
    ;;
  "split "*)
    printf '{"block_ids":["block:split-new"]}\n'
    ;;
  *)
    printf 'unexpected mock rex command: %%s\n' "$*" >&2
    exit 1
    ;;
esac
`, logPath, blockFile, procFile, hostsFile)

	binPath := filepath.Join(dir, "rex")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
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
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

type rexConfigCheckReport struct {
	Exists      bool     `json:"exists"`
	Bindings    int      `json:"bindings"`
	Actions     []any    `json:"actions"`
	Diagnostics []any    `json:"diagnostics"`
}

func TestLuaPluginConfigCheck(t *testing.T) {
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex CLI not installed")
	}

	pluginPath, err := filepath.Abs("init.lua")
	if err != nil {
		t.Fatalf("abs init.lua: %v", err)
	}

	t.Run("default setup registers action and keybind without diagnostics", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "init.lua")
		cfg := fmt.Sprintf(`dofile(%q).setup({
  key = "shift+ctrl+b",
  ratio = 45,
  bin = "/usr/local/bin/termcast-browser",
  attach_args = { "--codec", "vp8" },
})
`, pluginPath)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		out, err := exec.CommandContext(t.Context(), rexBin, "config", "check", "--json", cfgPath).CombinedOutput()
		if err != nil {
			t.Fatalf("rex config check failed: %v\n%s", err, string(out))
		}

		var report rexConfigCheckReport
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("decode config check json: %v", err)
		}
		if !report.Exists || report.Bindings != 1 || len(report.Actions) != 1 || len(report.Diagnostics) != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
	})

	t.Run("setup with key=false registers action without binding", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "init.lua")
		cfg := fmt.Sprintf(`dofile(%q).setup({ key = false })`+"\n", pluginPath)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		out, err := exec.CommandContext(t.Context(), rexBin, "config", "check", "--json", cfgPath).CombinedOutput()
		if err != nil {
			t.Fatalf("rex config check failed: %v\n%s", err, string(out))
		}

		var report rexConfigCheckReport
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("decode config check json: %v", err)
		}
		if report.Bindings != 0 || len(report.Actions) != 1 || len(report.Diagnostics) != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
	})
}

func TestLuaPluginBehavior(t *testing.T) {
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex CLI not installed")
	}

	pluginPath, err := filepath.Abs("init.lua")
	if err != nil {
		t.Fatalf("abs init.lua: %v", err)
	}

	t.Run("parses ssh commands and builds split command", func(t *testing.T) {
		script := fmt.Sprintf(`
local plugin = dofile(%q)
local function assert_eq(got, want, label)
  if got ~= want then
    error(label .. ": got " .. tostring(got) .. ", want " .. tostring(want), 0)
  end
end

assert_eq(plugin.parse_ssh_argv({ "ssh", "devbox" }), "devbox", "plain host")
assert_eq(plugin.parse_ssh_argv({ "ssh", "alice@devbox" }), "alice@devbox", "user@host")
assert_eq(
  plugin.parse_ssh_argv({ "/usr/bin/ssh", "-p", "2222", "-i", "/key", "-L", "8080:localhost:80", "-J", "jump", "-o", "StrictHostKeyChecking=no", "-tv", "alice@devbox", "tmux" }),
  "alice@devbox",
  "complex flags"
)
assert_eq(plugin.parse_ssh_argv({ "ssh", "-tlalice", "-p2222", "devbox" }), "alice@devbox", "bundled -tl")
assert_eq(plugin.parse_ssh_argv({ "ssh", "-v", "--", "devbox", "bash" }), "devbox", "double dash")
assert_eq(plugin.parse_ssh_argv({ "ssh", "ssh://valian@43.153.145.231" }), "valian@43.153.145.231", "ssh uri")
assert_eq(plugin.parse_ssh_argv({ "fish" }), nil, "non-ssh")
assert_eq(plugin.parse_ssh_argv({ "ssh", "-V" }), nil, "ssh -V")

assert_eq(
  plugin.parse_ssh_cmdline("/usr/bin/ssh\0-o\0ProxyCommand ssh -W %%h:%%p bastion\0alice@gpu-01\0"),
  "alice@gpu-01",
  "procfs nul cmdline"
)
assert_eq(
  plugin.parse_ssh_cmdline('ssh -i "/tmp/my key" -p 2200 bob@devbox tmux'),
  "bob@devbox",
  "ps quoted cmdline"
)

local argv = plugin.build_split_command({
  rex_bin = "/mock/rex",
  session_id = "session:work",
  block_id = "block:42",
  host = "alice@devbox",
  ratio = 0.45,
  bin = "/opt/bin/termcast-browser",
  attach_args = { "--codec", "vp8" },
  focus = false,
})
assert_eq(
  table.concat(argv, " "),
  "/mock/rex split --session session:work --block block:42 --split right --ratio 45 --label browser:alice@devbox --focus=false -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox",
  "build_split_command"
)
return { ok = true }
`, pluginPath)

		out, err := exec.CommandContext(t.Context(), rexBin, "do", "-e", script, "--json").CombinedOutput()
		if err != nil {
			t.Fatalf("rex do lua unit tests failed: %v\n%s", err, string(out))
		}
	})

	t.Run("open uses mock rex CLI for split and fails cleanly without SSH", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			processJSON: `{"foreground":{"pid":4242,"name":"ssh","path":"/usr/bin/ssh","argv0":"ssh"}}`,
		})

		script := fmt.Sprintf(`
local plugin = dofile(%q)
local res = plugin.open(
  { block_id = "block:agent-7" },
  {},
  {
    rex_bin = %q,
    bin = "/opt/bin/termcast-browser",
    ratio = 45,
    attach_args = { "--codec", "vp8" },
    use_cli = true,
    read_cmdline = function(pid)
      if pid == 4242 then
        return { "/usr/bin/ssh", "-p", "2222", "alice@devbox" }
      end
      return nil
    end,
  }
)
if res.host ~= "alice@devbox" or res.block_id ~= "block:agent-7" then
  error("unexpected result", 0)
end
return res
`, pluginPath, mock.binPath)

		out, err := exec.CommandContext(t.Context(), rexBin, "do", "-e", script, "--json").CombinedOutput()
		if err != nil {
			t.Fatalf("rex do open test failed: %v\n%s", err, string(out))
		}

		wantSplit := "split --block block:agent-7 --split right --ratio 45 --label browser:alice@devbox -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox"
		if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
			t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
		}

		noSSHMock := newMockRexCLI(t, mockRexFixture{
			blockListJSON: `{"blocks":[{"block_id":"block:local-2","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"local"}]}`,
			processJSON:   `{"foreground":{"pid":99,"name":"fish"}}`,
			hostsJSON:     `{"hosts":[]}`,
		})
		noSSHScript := fmt.Sprintf(`
local plugin = dofile(%q)
local ok, err = pcall(plugin.open,
  { block_id = "block:local-2" },
  {},
  {
    rex_bin = %q,
    use_cli = true,
    read_cmdline = function() return { "fish" } end,
  }
)
if ok then
  error("expected error when no SSH host detected", 0)
end
if not tostring(err):lower():find("ssh", 1, true) then
  error("expected clear ssh error message, got: " .. tostring(err), 0)
end
return { err = tostring(err) }
`, pluginPath, noSSHMock.binPath)

		out, err = exec.CommandContext(t.Context(), rexBin, "do", "-e", noSSHScript, "--json").CombinedOutput()
		if err != nil {
			t.Fatalf("rex do no-SSH test failed: %v\n%s", err, string(out))
		}
		for _, call := range noSSHMock.calls(t) {
			if strings.HasPrefix(call, "split ") {
				t.Fatalf("unexpected split call when no SSH detected: %q", call)
			}
		}
	})

	t.Run("env detection and remote Rex host fallback", func(t *testing.T) {
		mock := newMockRexCLI(t, mockRexFixture{
			blockListJSON: `{"blocks":[{"block_id":"block:remote-4","creator_name":"com.superlogical.terminal","placement":"placed","host_id":"remote-host-4"}]}`,
			processJSON:   `{"foreground":{"pid":555,"name":"fish"}}`,
			hostsJSON:     `{"hosts":[{"host":{"label":"gpu","host_id":"remote-host-4","endpoints":["ssh://valian@43.153.145.231"]}}]}`,
		})

		script := fmt.Sprintf(`
local plugin = dofile(%q)
local res = plugin.open({}, {}, {
  rex_bin = %q,
  use_cli = true,
  getenv = function(k)
    if k == "TERM_PROGRAM" then return "rex" end
    return nil
  end,
  read_cmdline = function() return { "fish" } end,
})
if res.block_id ~= "block:remote-4" or res.host ~= "valian@43.153.145.231" then
  error("unexpected remote host fallback result", 0)
end

local ok, err = pcall(plugin.open, {}, {}, {
  rex_bin = %q,
  use_cli = true,
  getenv = function(k)
    if k == "TERM_PROGRAM" then return "xterm" end
    return nil
  end,
})
if ok or not tostring(err):lower():find("rex", 1, true) then
  error("expected clear Rex env error, got: " .. tostring(err), 0)
end
return res
`, pluginPath, mock.binPath, mock.binPath)

		out, err := exec.CommandContext(t.Context(), rexBin, "do", "-e", script, "--json").CombinedOutput()
		if err != nil {
			t.Fatalf("rex do env/remote test failed: %v\n%s", err, string(out))
		}
		wantSplit := "split --block block:remote-4 --split right --ratio 50 --label browser:valian@43.153.145.231 -- termcast-browser attach valian@43.153.145.231"
		if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
			t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
		}
	})
}

func TestLauncherScript(t *testing.T) {
	launcherPath, err := filepath.Abs("termcast-browser-rex")
	if err != nil {
		t.Fatalf("abs launcher: %v", err)
	}

	t.Run("fails cleanly outside Rex environment", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), launcherPath)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + os.Getenv("HOME"),
			"TERM_PROGRAM=xterm",
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit outside Rex env, output: %s", string(out))
		}
		if !strings.Contains(strings.ToLower(string(out)), "rex") {
			t.Fatalf("output = %q, want clear message mentioning Rex", string(out))
		}
	})

	t.Run("invokes right split via mock rex CLI when inside Rex env", func(t *testing.T) {
		rexBin, err := exec.LookPath("rex")
		if err != nil {
			t.Skip("rex CLI not installed")
		}
		mock := newMockRexCLI(t, mockRexFixture{
			processJSON: `{"foreground":{"pid":1,"name":"fish"}}`,
		})

		cmd := exec.CommandContext(
			t.Context(),
			launcherPath,
			"--host", "alice@devbox",
			"--ratio", "40",
			"--bin", "/opt/bin/termcast-browser",
			"--rex-bin", mock.binPath,
			"--", "--codec", "vp8",
		)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + os.Getenv("HOME"),
			"XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR"),
			"REX_BLOCK=block:cli-1",
			"REX_LUA_BIN=" + rexBin,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("launcher failed: %v\n%s", err, string(out))
		}

		wantSplit := "split --block block:cli-1 --split right --ratio 40 --label browser:alice@devbox -- /opt/bin/termcast-browser attach --codec vp8 alice@devbox"
		if calls := mock.calls(t); !slices.Contains(calls, wantSplit) {
			t.Fatalf("mock rex calls = %q, missing %q", calls, wantSplit)
		}
	})
}
