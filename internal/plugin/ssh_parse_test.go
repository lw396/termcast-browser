package plugin_test

import (
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

func TestParseSSHArgv(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{name: "plain host", argv: []string{"ssh", "devbox"}, want: "devbox"},
		{name: "user at host", argv: []string{"ssh", "alice@devbox"}, want: "alice@devbox"},
		{
			name: "complex flags",
			argv: []string{"/usr/bin/ssh", "-p", "2222", "-i", "/key", "-L", "8080:localhost:80", "-J", "jump", "-o", "StrictHostKeyChecking=no", "-tv", "alice@devbox", "tmux"},
			want: "alice@devbox",
		},
		{name: "bundled -tl", argv: []string{"ssh", "-tlalice", "-p2222", "devbox"}, want: "alice@devbox"},
		{name: "separate -l", argv: []string{"ssh", "-l", "bob", "devbox"}, want: "bob@devbox"},
		{name: "double dash", argv: []string{"ssh", "-v", "--", "devbox", "bash"}, want: "devbox"},
		{name: "ssh uri simple", argv: []string{"ssh", "ssh://valian@43.153.145.231"}, want: "valian@43.153.145.231"},
		{name: "ssh uri with port", argv: []string{"ssh", "ssh://valian@43.153.145.231:2222"}, want: "ssh://valian@43.153.145.231:2222"},
		{name: "non ssh", argv: []string{"fish"}, want: ""},
		{name: "version only", argv: []string{"ssh", "-V"}, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := plugin.ParseSSHArgv(tc.argv); got != tc.want {
				t.Fatalf("ParseSSHArgv(%q) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestParseSSHCmdline(t *testing.T) {
	nulRaw := "/usr/bin/ssh\x00-o\x00ProxyCommand ssh -W %h:%p bastion\x00alice@gpu-01\x00"
	if got := plugin.ParseSSHCmdline(nulRaw); got != "alice@gpu-01" {
		t.Fatalf("ParseSSHCmdline(nul) = %q, want alice@gpu-01", got)
	}

	psRaw := `ssh -i "/tmp/my key" -p 2200 bob@devbox tmux`
	if got := plugin.ParseSSHCmdline(psRaw); got != "bob@devbox" {
		t.Fatalf("ParseSSHCmdline(ps) = %q, want bob@devbox", got)
	}
}

func TestShellQuoteCommand(t *testing.T) {
	got := plugin.ShellQuoteCommand([]string{"exec", "termcast-browser", "attach", "alice@devbox"})
	if got != "exec termcast-browser attach alice@devbox" {
		t.Fatalf("ShellQuoteCommand(simple) = %q", got)
	}
	got = plugin.ShellQuoteCommand([]string{"exec", "/tmp/my dir/termcast-browser", "attach", "a'b"})
	want := "exec '/tmp/my dir/termcast-browser' attach 'a'\"'\"'b'"
	if got != want {
		t.Fatalf("ShellQuoteCommand(special) = %q, want %q", got, want)
	}
}
