package plugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

func TestUpsertAndRemoveMarkerBlockRoundTrip(t *testing.T) {
	original := "[ui]\naccent = \"cyan\"\n"
	body := "[[keys.command]]\nkey = \"ctrl+shift+b\"\ntype = \"shell\"\ncommand = \"termcast-browser plugin open herdr\""

	edit, err := plugin.UpsertMarkerBlock(original, "#", body)
	if err != nil {
		t.Fatalf("UpsertMarkerBlock() error = %v", err)
	}
	if !edit.Changed {
		t.Fatal("UpsertMarkerBlock() Changed = false, want true")
	}
	if !plugin.HasMarkerBlock(edit.Content, "#") {
		t.Fatalf("HasMarkerBlock() = false for:\n%s", edit.Content)
	}
	if !strings.HasPrefix(edit.Content, original) {
		t.Fatalf("original prefix lost:\n%s", edit.Content)
	}

	again, err := plugin.UpsertMarkerBlock(edit.Content, "#", body)
	if err != nil {
		t.Fatalf("second UpsertMarkerBlock() error = %v", err)
	}
	if again.Changed || again.Content != edit.Content {
		t.Fatalf("second UpsertMarkerBlock() Changed=%v, want idempotent", again.Changed)
	}

	withTrailer := edit.Content + "\n[advanced]\nscrollback_limit_bytes = 1000\n"
	body2 := "[[keys.command]]\nkey = \"ctrl+shift+b\"\ntype = \"popup\""
	replaced, err := plugin.UpsertMarkerBlock(withTrailer, "#", body2)
	if err != nil {
		t.Fatalf("replace UpsertMarkerBlock() error = %v", err)
	}
	if !replaced.Changed || !strings.Contains(replaced.Content, `type = "popup"`) || !strings.Contains(replaced.Content, "[advanced]") {
		t.Fatalf("unexpected replaced content:\n%s", replaced.Content)
	}

	restored, err := plugin.RemoveMarkerBlock(edit.Content, "#")
	if err != nil {
		t.Fatalf("RemoveMarkerBlock() error = %v", err)
	}
	if !restored.Changed {
		t.Fatal("RemoveMarkerBlock() Changed = false, want true")
	}
	if restored.Content != original {
		t.Fatalf("restored = %q, want %q", restored.Content, original)
	}
	if plugin.HasMarkerBlock(restored.Content, "#") {
		t.Fatal("HasMarkerBlock() = true after removal")
	}
}

func TestMarkerBlockEmptyFileAndUnbalancedError(t *testing.T) {
	edit, err := plugin.UpsertMarkerBlock("", "--", "dofile(\"x.lua\").setup({})")
	if err != nil || !edit.Changed {
		t.Fatalf("UpsertMarkerBlock(empty) changed=%v err=%v", edit.Changed, err)
	}
	restored, err := plugin.RemoveMarkerBlock(edit.Content, "--")
	if err != nil || !restored.Changed || restored.Content != "" {
		t.Fatalf("RemoveMarkerBlock(only-block) = (%+v, %v), want empty restored", restored, err)
	}

	broken := "-- >>> termcast-browser >>>\ndofile(\"x.lua\")\n"
	if _, err := plugin.UpsertMarkerBlock(broken, "--", "new"); err == nil {
		t.Fatal("UpsertMarkerBlock(unbalanced) error = nil, want error")
	}
	if _, err := plugin.RemoveMarkerBlock(broken, "--"); err == nil {
		t.Fatal("RemoveMarkerBlock(unbalanced) error = nil, want error")
	}
}

func TestApplyConfigEditDryRunAndBackup(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "herdr", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	orig := "[ui]\naccent = \"blue\"\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write orig: %v", err)
	}

	next := orig + "\n# >>> termcast-browser >>>\nfoo = 1\n# <<< termcast-browser <<<\n"

	backup, err := plugin.ApplyConfigEdit(cfgPath, next, true)
	if err != nil {
		t.Fatalf("ApplyConfigEdit(dryRun) error = %v", err)
	}
	if backup != "" {
		t.Fatalf("dryRun backup = %q, want empty", backup)
	}
	got, _ := os.ReadFile(cfgPath)
	if string(got) != orig {
		t.Fatalf("dryRun modified config file: %q", string(got))
	}

	backup, err = plugin.ApplyConfigEdit(cfgPath, next, false)
	if err != nil {
		t.Fatalf("ApplyConfigEdit() error = %v", err)
	}
	if backup == "" {
		t.Fatal("backup path is empty, want backup created")
	}
	bakBytes, err := os.ReadFile(backup)
	if err != nil || string(bakBytes) != orig {
		t.Fatalf("backup content = %q err=%v, want %q", string(bakBytes), err, orig)
	}
	got, err = os.ReadFile(cfgPath)
	if err != nil || string(got) != next {
		t.Fatalf("updated content = %q err=%v, want %q", string(got), err, next)
	}
	info, err := os.Stat(cfgPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("preserved perm = %v err=%v, want 0600", info.Mode().Perm(), err)
	}
}
