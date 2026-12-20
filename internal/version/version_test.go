package version

import "testing"

func TestCurrentDefaultsToDev(t *testing.T) {
	restore := saveBuildVars()
	t.Cleanup(restore)

	Version = "dev"
	Commit = ""
	Date = ""

	got := Current()
	if got.Version != "dev" || got.Commit != "" || got.Date != "" {
		t.Fatalf("Current() = %+v, want dev with empty commit/date", got)
	}
	if !got.IsDev() {
		t.Fatal("Current().IsDev() = false, want true")
	}
	if String() != "dev" {
		t.Fatalf("String() = %q, want %q", String(), "dev")
	}
}

func TestCurrentEmptyVersionNormalizesToDev(t *testing.T) {
	restore := saveBuildVars()
	t.Cleanup(restore)

	Version = "   "
	Commit = ""
	Date = ""

	got := Current()
	if got.Version != "dev" {
		t.Fatalf("Current().Version = %q, want %q", got.Version, "dev")
	}
	if !got.IsDev() {
		t.Fatal("Current().IsDev() = false, want true")
	}
}

func TestInfoStringFormatting(t *testing.T) {
	tests := []struct {
		name    string
		info    Info
		want    string
		wantDev bool
	}{
		{
			name:    "dev only",
			info:    Info{Version: "dev"},
			want:    "dev",
			wantDev: true,
		},
		{
			name:    "release tag only",
			info:    Info{Version: "v0.2.0"},
			want:    "v0.2.0",
			wantDev: false,
		},
		{
			name:    "release with commit",
			info:    Info{Version: "v0.2.0", Commit: "abc1234"},
			want:    "v0.2.0 (commit abc1234)",
			wantDev: false,
		},
		{
			name:    "release with date only",
			info:    Info{Version: "v0.2.0", Date: "2026-01-02T03:04:05Z"},
			want:    "v0.2.0 (built 2026-01-02T03:04:05Z)",
			wantDev: false,
		},
		{
			name:    "release with commit and date",
			info:    Info{Version: "v0.2.0", Commit: "abc1234", Date: "2026-01-02T03:04:05Z"},
			want:    "v0.2.0 (commit abc1234, built 2026-01-02T03:04:05Z)",
			wantDev: false,
		},
		{
			name:    "trims surrounding whitespace",
			info:    Info{Version: " v1.0.0 ", Commit: " deadbeef ", Date: " 2026-05-01T00:00:00Z "},
			want:    "v1.0.0 (commit deadbeef, built 2026-05-01T00:00:00Z)",
			wantDev: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.String(); got != tc.want {
				t.Fatalf("Info.String() = %q, want %q", got, tc.want)
			}
			if gotDev := tc.info.IsDev(); gotDev != tc.wantDev {
				t.Fatalf("Info.IsDev() = %v, want %v", gotDev, tc.wantDev)
			}
		})
	}
}

func saveBuildVars() func() {
	origVersion, origCommit, origDate := Version, Commit, Date
	return func() {
		Version = origVersion
		Commit = origCommit
		Date = origDate
	}
}
