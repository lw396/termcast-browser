package setup

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/term"
	xterm "golang.org/x/term"
)

type CheckStatus string

const (
	StatusOK   CheckStatus = "ok"
	StatusWarn CheckStatus = "warn"
	StatusFail CheckStatus = "fail"
	StatusInfo CheckStatus = "info"
)

type CheckResult struct {
	Name    string
	Status  CheckStatus
	Summary string
	Detail  string
	Hint    string
}

type DoctorCheckFunc func(ctx context.Context) CheckResult

type DoctorOptions struct {
	GOOS           string
	ChromeDiscover *chrome.DiscoveryOptions
	FFmpegDiscover *media.FFmpegDiscoveryOptions
	RunLdd         func(ctx context.Context, binaryPath string) (string, error)
	OSRelease      string
	Stdin          io.Reader
	Stdout         io.Writer
	ProbeTerminal  bool
	ExtraChecks    []DoctorCheckFunc
}

type DoctorReport struct {
	Checks []CheckResult
}

func (r DoctorReport) HasFailures() bool {
	return slices.ContainsFunc(r.Checks, func(c CheckResult) bool {
		return c.Status == StatusFail
	})
}

func RunDoctor(ctx context.Context, opts DoctorOptions) DoctorReport {
	goos := cmp.Or(opts.GOOS, runtime.GOOS)
	var checks []CheckResult

	browserCheck, browserPath := checkBrowser(opts)
	checks = append(checks, browserCheck)

	if goos == "linux" && browserPath != "" {
		checks = append(checks, checkLinuxSharedLibs(ctx, opts, browserPath))
	}

	ffmpegCheck, ffmpegPath := checkFFmpeg(opts)
	checks = append(checks, ffmpegCheck)
	checks = append(checks, checkHardwareEncoder(ctx, goos, ffmpegPath))
	checks = append(checks, checkTerminal(ctx, opts))

	for _, fn := range opts.ExtraChecks {
		if fn != nil {
			checks = append(checks, fn(ctx))
		}
	}
	return DoctorReport{Checks: checks}
}

func FormatDoctorReport(w io.Writer, report DoctorReport) {
	for _, c := range report.Checks {
		tag := strings.ToUpper(string(c.Status))
		_, _ = fmt.Fprintf(w, "[%s] %s: %s\n", tag, c.Name, c.Summary)
		if c.Detail != "" {
			_, _ = fmt.Fprintf(w, "       %s\n", c.Detail)
		}
		if c.Hint != "" {
			_, _ = fmt.Fprintf(w, "       Hint: %s\n", c.Hint)
		}
	}
}

type SharedLibDiagnosis struct {
	Missing     []string
	InstallHint string
}

func DiagnoseBrowserLibs(ctx context.Context, binaryPath string) (SharedLibDiagnosis, error) {
	out, err := runSystemLdd(ctx, binaryPath)
	if err != nil {
		return SharedLibDiagnosis{}, err
	}
	missing := ParseMissingSharedLibs(out)
	if len(missing) == 0 {
		return SharedLibDiagnosis{}, nil
	}
	return SharedLibDiagnosis{
		Missing:     missing,
		InstallHint: SharedLibInstallHint(missing, readOSRelease()),
	}, nil
}

func ParseMissingSharedLibs(lddOutput string) []string {
	var missing []string
	for rawLine := range strings.SplitSeq(lddOutput, "\n") {
		line := strings.TrimSpace(rawLine)
		left, right, ok := strings.Cut(line, "=>")
		if !ok {
			continue
		}
		if !strings.Contains(strings.ToLower(right), "not found") {
			continue
		}
		lib := strings.TrimSpace(left)
		if lib != "" && !slices.Contains(missing, lib) {
			missing = append(missing, lib)
		}
	}
	return missing
}

func SharedLibInstallHint(missingLibs []string, osRelease string) string {
	family := detectLinuxDistroFamily(osRelease)
	pkgs := mapSharedLibsToPackages(missingLibs, family)
	switch family {
	case "fedora":
		return "dnf install -y " + strings.Join(pkgs, " ")
	case "arch":
		return "pacman -S --needed " + strings.Join(pkgs, " ")
	default:
		return "apt-get update && apt-get install -y " + strings.Join(pkgs, " ")
	}
}

func checkBrowser(opts DoctorOptions) (CheckResult, string) {
	match, err := DiscoverBrowser(ChromeOptions{DiscoverOpts: opts.ChromeDiscover})
	if err != nil {
		return CheckResult{
			Name:    "Browser",
			Status:  StatusFail,
			Summary: "not found",
			Hint:    "Run `termcast-browser setup --browser` to download Chrome for Testing into user space",
		}, ""
	}
	status := StatusOK
	detail := fmt.Sprintf("source=%s", match.Source)
	hint := ""
	if match.Source == chrome.BinarySourceSnap {
		status = StatusWarn
		hint = "Snap Chromium can have sandbox/startup overhead; run `termcast-browser setup --browser` for Chrome for Testing"
	}
	return CheckResult{
		Name:    "Browser",
		Status:  status,
		Summary: match.Path,
		Detail:  detail,
		Hint:    hint,
	}, match.Path
}

func checkLinuxSharedLibs(ctx context.Context, opts DoctorOptions, browserPath string) CheckResult {
	lddFn := opts.RunLdd
	if lddFn == nil {
		lddFn = runSystemLdd
	}
	out, err := lddFn(ctx, browserPath)
	if err != nil {
		if strings.Contains(strings.ToLower(out), "not a dynamic executable") {
			return CheckResult{
				Name:    "Linux Shared Libraries",
				Status:  StatusInfo,
				Summary: "skipped (wrapper script or static binary)",
			}
		}
		return CheckResult{
			Name:    "Linux Shared Libraries",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("ldd check unavailable: %v", err),
		}
	}

	missing := ParseMissingSharedLibs(out)
	if len(missing) == 0 {
		return CheckResult{
			Name:    "Linux Shared Libraries",
			Status:  StatusOK,
			Summary: "all required shared libraries present",
		}
	}

	osRelease := cmp.Or(opts.OSRelease, readOSRelease())
	return CheckResult{
		Name:    "Linux Shared Libraries",
		Status:  StatusFail,
		Summary: fmt.Sprintf("missing %d shared libraries: %s", len(missing), strings.Join(missing, ", ")),
		Hint:    "Install missing packages (as root or with elevated privileges): " + SharedLibInstallHint(missing, osRelease),
	}
}

func checkFFmpeg(opts DoctorOptions) (CheckResult, string) {
	match, err := DiscoverFFmpeg(FFmpegOptions{DiscoverOpts: opts.FFmpegDiscover})
	if err != nil {
		return CheckResult{
			Name:    "FFmpeg",
			Status:  StatusWarn,
			Summary: "not found (optional for local mode; required for remote SSH streaming)",
			Hint:    "Run `termcast-browser setup --ffmpeg` to install static ffmpeg into user space",
		}, ""
	}
	return CheckResult{
		Name:    "FFmpeg",
		Status:  StatusOK,
		Summary: match.Path,
		Detail:  fmt.Sprintf("source=%s", match.Source),
	}, match.Path
}

func checkHardwareEncoder(ctx context.Context, goos, ffmpegPath string) CheckResult {
	if ffmpegPath == "" {
		return CheckResult{
			Name:    "Hardware Encoder",
			Status:  StatusInfo,
			Summary: "skipped (ffmpeg not found)",
		}
	}

	probe := media.ProbeHardwareEncoder(ctx, media.HWProbeOptions{
		FFmpegBin: ffmpegPath,
		Codec:     media.CodecH264,
		GOOS:      goos,
		ProbeAll:  true,
	})
	detail := formatHWCandidateSummary(goos, probe.Candidates)
	if probe.Selected != "" {
		return CheckResult{
			Name:    "Hardware Encoder",
			Status:  StatusOK,
			Summary: fmt.Sprintf("%s available (verified 1-frame encode)", probe.Selected),
			Detail:  detail,
		}
	}
	return CheckResult{
		Name:    "Hardware Encoder",
		Status:  StatusInfo,
		Summary: fmt.Sprintf("none available (software fallback: %s)", probe.SoftwareEncoder()),
		Detail:  detail,
	}
}

func formatHWCandidateSummary(goos string, candidates []media.HWProbeCandidate) string {
	if len(candidates) == 0 {
		return fmt.Sprintf("no hardware encoder candidates for %s", goos)
	}
	parts := make([]string, 0, len(candidates))
	for _, c := range candidates {
		state := "unavailable"
		if c.Available {
			state = "ok"
		}
		parts = append(parts, fmt.Sprintf("%s=%s", c.Encoder, state))
	}
	return "candidates: " + strings.Join(parts, ", ")
}

func checkTerminal(ctx context.Context, opts DoctorOptions) CheckResult {
	termEnv := cmp.Or(os.Getenv("TERM"), "unknown")
	termProg := os.Getenv("TERM_PROGRAM")
	detail := fmt.Sprintf("TERM=%s", termEnv)
	if termProg != "" {
		detail += fmt.Sprintf(", TERM_PROGRAM=%s", termProg)
	}

	if opts.ProbeTerminal && termEnv != "unknown" && termEnv != "dumb" {
		if mode, ok := probeTerminalGraphics(ctx, opts.Stdin, opts.Stdout); ok {
			return CheckResult{
				Name:    "Terminal",
				Status:  StatusOK,
				Summary: fmt.Sprintf("Kitty Graphics supported (mode=%s)", mode),
				Detail:  detail,
			}
		}
	}
	summary := "Kitty Graphics probe skipped (non-interactive stdout/stdin)"
	if termEnv == "dumb" {
		summary = "Kitty Graphics unavailable (TERM=dumb)"
	}
	return CheckResult{
		Name:    "Terminal",
		Status:  StatusInfo,
		Summary: summary,
		Detail:  detail,
	}
}

func probeTerminalGraphics(ctx context.Context, in io.Reader, out io.Writer) (term.GraphicsMode, bool) {
	inFile, okIn := in.(*os.File)
	outFile, okOut := out.(*os.File)
	if !okIn || !okOut || !xterm.IsTerminal(int(inFile.Fd())) || !xterm.IsTerminal(int(outFile.Fd())) {
		return "", false
	}
	state, err := xterm.MakeRaw(int(inFile.Fd()))
	if err != nil {
		return "", false
	}
	defer func() { _ = xterm.Restore(int(inFile.Fd()), state) }()

	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	renderer := term.NewRenderer(outFile)
	res, err := renderer.Probe(probeCtx, inFile)
	if err != nil {
		return "", false
	}
	return res.Mode, true
}

func runSystemLdd(ctx context.Context, binaryPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "ldd", binaryPath)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func readOSRelease() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	return string(data)
}

func detectLinuxDistroFamily(osRelease string) string {
	lower := strings.ToLower(osRelease)
	if strings.Contains(lower, "fedora") || strings.Contains(lower, "rhel") || strings.Contains(lower, "centos") || strings.Contains(lower, "rocky") || strings.Contains(lower, "almalinux") {
		return "fedora"
	}
	if strings.Contains(lower, "arch") || strings.Contains(lower, "manjaro") {
		return "arch"
	}
	return "debian"
}

type distroPkgSet struct {
	debian string
	fedora string
	arch   string
}

var sharedLibPackages = map[string]distroPkgSet{
	"libnss3.so":            {debian: "libnss3", fedora: "nss", arch: "nss"},
	"libnspr4.so":           {debian: "libnspr4", fedora: "nspr", arch: "nspr"},
	"libatk-1.0.so.0":       {debian: "libatk1.0-0", fedora: "atk", arch: "atk"},
	"libatk-bridge-2.0.so.0": {debian: "libatk-bridge2.0-0", fedora: "at-spi2-atk", arch: "at-spi2-core"},
	"libcups.so.2":          {debian: "libcups2", fedora: "cups-libs", arch: "libcups"},
	"libdrm.so.2":           {debian: "libdrm2", fedora: "libdrm", arch: "libdrm"},
	"libxkbcommon.so.0":     {debian: "libxkbcommon0", fedora: "libxkbcommon", arch: "libxkbcommon"},
	"libXcomposite.so.1":    {debian: "libxcomposite1", fedora: "libXcomposite", arch: "libxcomposite"},
	"libXdamage.so.1":       {debian: "libxdamage1", fedora: "libXdamage", arch: "libxdamage"},
	"libXfixes.so.3":        {debian: "libxfixes3", fedora: "libXfixes", arch: "libxfixes"},
	"libXrandr.so.2":        {debian: "libxrandr2", fedora: "libXrandr", arch: "libxrandr"},
	"libgbm.so.1":           {debian: "libgbm1", fedora: "mesa-libgbm", arch: "mesa"},
	"libasound.so.2":        {debian: "libasound2", fedora: "alsa-lib", arch: "alsa-lib"},
	"libpango-1.0.so.0":     {debian: "libpango-1.0-0", fedora: "pango", arch: "pango"},
	"libcairo.so.2":         {debian: "libcairo2", fedora: "cairo", arch: "cairo"},
	"libdbus-1.so.3":        {debian: "libdbus-1-3", fedora: "dbus-libs", arch: "dbus"},
	"libexpat.so.1":         {debian: "libexpat1", fedora: "expat", arch: "expat"},
	"libxcb.so.1":           {debian: "libxcb1", fedora: "libxcb", arch: "libxcb"},
}

func mapSharedLibsToPackages(libs []string, family string) []string {
	var pkgs []string
	for _, lib := range libs {
		set, ok := sharedLibPackages[lib]
		if !ok {
			continue
		}
		var pkg string
		switch family {
		case "fedora":
			pkg = set.fedora
		case "arch":
			pkg = set.arch
		default:
			pkg = set.debian
		}
		if pkg != "" && !slices.Contains(pkgs, pkg) {
			pkgs = append(pkgs, pkg)
		}
	}
	if len(pkgs) == 0 {
		switch family {
		case "fedora":
			return []string{"nss", "atk", "at-spi2-atk", "cups-libs", "libdrm", "mesa-libgbm", "alsa-lib"}
		case "arch":
			return []string{"nss", "atk", "at-spi2-core", "libcups", "libdrm", "mesa", "alsa-lib"}
		default:
			return []string{"libnss3", "libatk1.0-0", "libatk-bridge2.0-0", "libcups2", "libdrm2", "libgbm1", "libasound2"}
		}
	}
	return pkgs
}
