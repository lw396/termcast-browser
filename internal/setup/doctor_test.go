package setup_test

import (
	"bytes"
	"context"
	"fmt"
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
					Name:    "Custom Plugin",
					Status:  setup.StatusInfo,
					Summary: "custom plugin check ready",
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
		"Custom Plugin",
		"custom plugin check ready",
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
	if !strings.Contains(out, "[INFO] Hardware Encoder: skipped (ffmpeg not found)") {
		t.Fatalf("missing ffmpeg report should mark hardware encoder skipped:\n%s", out)
	}
}

func TestDoctorReportsHardwareEncoderAvailableAndSoftwareFallback(t *testing.T) {
	t.Run("SoftwareFallback", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		writeTestExec(t, filepath.Join(binDir, "google-chrome"), "#!/bin/sh\nexit 0\n")
		writeTestExec(t, filepath.Join(binDir, "ffmpeg"), "#!/bin/sh\necho 'no hw device' >&2\nexit 1\n")

		report := setup.RunDoctor(t.Context(), setup.DoctorOptions{
			GOOS:           "linux",
			ChromeDiscover: &chrome.DiscoveryOptions{PathEnv: binDir},
			FFmpegDiscover: &media.FFmpegDiscoveryOptions{PathEnv: binDir},
			RunLdd:         func(context.Context, string) (string, error) { return "", nil },
		})

		var buf bytes.Buffer
		setup.FormatDoctorReport(&buf, report)
		out := buf.String()
		for _, want := range []string{
			"[INFO] Hardware Encoder: none available (software fallback: libx264)",
			"h264_nvenc=unavailable",
			"h264_vaapi=unavailable",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("doctor fallback output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("AvailableHardware", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping real ffmpeg delegate doctor test in short mode")
		}
		realFFmpeg, err := media.DiscoverFFmpeg()
		if err != nil {
			t.Skipf("real ffmpeg unavailable: %v", err)
		}

		binDir := filepath.Join(t.TempDir(), "bin")
		writeTestExec(t, filepath.Join(binDir, "google-chrome"), "#!/bin/sh\nexit 0\n")
		writeTestExec(t, filepath.Join(binDir, "ffmpeg"), fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" -c:v h264_nvenc "*)
    echo "no cuda" >&2
    exit 1
    ;;
  *" -c:v h264_vaapi "*)
    exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s 160x128 -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -f flv pipe:1
    ;;
esac
exit 1
`, realFFmpeg))

		report := setup.RunDoctor(t.Context(), setup.DoctorOptions{
			GOOS:           "linux",
			ChromeDiscover: &chrome.DiscoveryOptions{PathEnv: binDir},
			FFmpegDiscover: &media.FFmpegDiscoveryOptions{PathEnv: binDir},
			RunLdd:         func(context.Context, string) (string, error) { return "", nil },
		})

		var buf bytes.Buffer
		setup.FormatDoctorReport(&buf, report)
		out := buf.String()
		for _, want := range []string{
			"[OK] Hardware Encoder: h264_vaapi available (verified 1-frame encode)",
			"h264_nvenc=unavailable",
			"h264_vaapi=ok",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("doctor hw-ok output missing %q:\n%s", want, out)
			}
		}
	})
}
