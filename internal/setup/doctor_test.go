package setup_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/setup"
)

func TestDoctorReportsLinuxMissingSharedLibrariesWithCopyableHint(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	chromeBin := filepath.Join(binDir, "google-chrome")
	ffmpegBin := filepath.Join(binDir, "ffmpeg")
	writeTestExec(t, chromeBin, "#!/bin/sh\nexit 0\n")
	writeTestExec(t, ffmpegBin, "#!/bin/sh\nexit 0\n")

	lddOutput := strings.Join([]string{
		"\tlinux-vdso.so.1 (0x00007ffc)",
		"\tlibnss3.so => not found",
		"\tlibgbm.so.1 => not found",
		"\tlibasound.so.2 => not found",
		"\tlibc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007f00)",
	}, "\n")

	report := setup.RunDoctor(t.Context(), setup.DoctorOptions{
		GOOS:           "linux",
		ChromeDiscover: &chrome.DiscoveryOptions{PathEnv: binDir},
		FFmpegDiscover: &media.FFmpegDiscoveryOptions{PathEnv: binDir},
		RunLdd: func(ctx context.Context, path string) (string, error) {
			return lddOutput, nil
		},
		OSRelease: "ID=ubuntu\nID_LIKE=debian\n",
		ExtraChecks: []setup.DoctorCheckFunc{
			func(ctx context.Context) setup.CheckResult {
				return setup.CheckResult{
					Name:    "Hardware Encoder",
					Status:  setup.StatusInfo,
					Summary: "software fallback ready",
				}
			},
		},
	})

	var buf bytes.Buffer
	setup.FormatDoctorReport(&buf, report)
	out := buf.String()

	for _, want := range []string{
		"Browser",
		chromeBin,
		"Linux Shared Libraries",
		"libnss3.so",
		"libgbm.so.1",
		"apt-get install -y",
		"libnss3",
		"libgbm1",
		"FFmpeg",
		ffmpegBin,
		"Terminal",
		"Hardware Encoder",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor report missing %q:\n%s", want, out)
		}
	}
}

func TestDoctorPackageHintForFedoraAndArch(t *testing.T) {
	fedoraHint := setup.SharedLibInstallHint([]string{"libnss3.so", "libgbm.so.1"}, "ID=fedora\n")
	if !strings.Contains(fedoraHint, "dnf install -y") || !strings.Contains(fedoraHint, "nss") {
		t.Fatalf("fedora hint = %q, want dnf install with nss", fedoraHint)
	}

	archHint := setup.SharedLibInstallHint([]string{"libnss3.so", "libgbm.so.1"}, "ID=arch\n")
	if !strings.Contains(archHint, "pacman -S") || !strings.Contains(archHint, "nss") {
		t.Fatalf("arch hint = %q, want pacman -S with nss", archHint)
	}
}

func TestDoctorReportsMissingDependencies(t *testing.T) {
	emptyDir := t.TempDir()
	report := setup.RunDoctor(t.Context(), setup.DoctorOptions{
		GOOS:           "linux",
		ChromeDiscover: &chrome.DiscoveryOptions{PathEnv: emptyDir},
		FFmpegDiscover: &media.FFmpegDiscoveryOptions{PathEnv: emptyDir},
	})

	var buf bytes.Buffer
	setup.FormatDoctorReport(&buf, report)
	out := buf.String()
	if !strings.Contains(out, "[FAIL] Browser") || !strings.Contains(out, "termcast-browser setup --browser") {
		t.Fatalf("missing browser report = \n%s", out)
	}
	if !strings.Contains(out, "FFmpeg") || !strings.Contains(out, "local mode") {
		t.Fatalf("missing ffmpeg report should explain local mode:\n%s", out)
	}
}
