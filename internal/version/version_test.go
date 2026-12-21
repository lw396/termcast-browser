package version

import "testing"

func TestCurrentDefaultsToDev(t *testing.T) {
	got := Current()
	if got.Version != DefaultVersion || got.Commit != "" || got.Date != "" {
		t.Fatalf("Current() = %+v, want %q with empty commit/date", got, DefaultVersion)
	}
	if String() != DefaultVersion {
		t.Fatalf("String() = %q, want %q", String(), DefaultVersion)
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
}

func TestInfoStringFormatting(t *testing.T) {
	tests := []struct {
		name string
		info Info
		want string
	}{
		{
			name: "dev only",
			info: Info{Version: "dev"},
			want: "dev",
		},
		{
			name: "release tag only",
			info: Info{Version: "v0.2.0"},
			want: "v0.2.0",
		},
		{
			name: "release with commit",
			info: Info{Version: "v0.2.0", Commit: "abc1234"},
			want: "v0.2.0 (commit abc1234)",
		},
		{
			name: "release with date only",
			info: Info{Version: "v0.2.0", Date: "2026-01-02T03:04:05Z"},
			want: "v0.2.0 (built 2026-01-02T03:04:05Z)",
		},
		{
			name: "release with commit and date",
			info: Info{Version: "v0.2.0", Commit: "abc1234", Date: "2026-01-02T03:04:05Z"},
			want: "v0.2.0 (commit abc1234, built 2026-01-02T03:04:05Z)",
		},
		{
			name: "trims surrounding whitespace",
			info: Info{Version: " v1.0.0 ", Commit: " deadbeef ", Date: " 2026-05-01T00:00:00Z "},
			want: "v1.0.0 (commit deadbeef, built 2026-05-01T00:00:00Z)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.String(); got != tc.want {
				t.Fatalf("Info.String() = %q, want %q", got, tc.want)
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
