package cli

import (
	"slices"
	"testing"

	"github.com/urfave/cli/v2"
)

func TestServeFlagsIncludeQUICAddrAndEnv(t *testing.T) {
	for _, flag := range serveFlags() {
		sf, ok := flag.(*cli.StringFlag)
		if !ok || sf.Name != "quic-addr" {
			continue
		}
		if sf.Value != "" {
			t.Fatalf("quic-addr default Value = %q, want empty string so daemon applies :9223/:0 fallback", sf.Value)
		}
		if !slices.Contains(sf.EnvVars, "TERMCAST_QUIC_ADDR") {
			t.Fatalf("quic-addr EnvVars = %v, want TERMCAST_QUIC_ADDR", sf.EnvVars)
		}
		return
	}
	t.Fatal("serveFlags() missing --quic-addr flag")
}
