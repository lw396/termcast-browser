package setup

import (
	"archive/zip"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lw396/termcast-browser/internal/chrome"
)

const (
	cftManifestFilename = "last-known-good-versions-with-downloads.json"
	maxManifestBytes    = 8 << 20
	maxChecksumBytes    = 256 << 10
)

type ChromeOptions struct {
	BaseURL       string
	BrowsersDir   string
	GOOS          string
	GOARCH        string
	NoAutoInstall bool
	Force         bool
	Step          string
	Progress      io.Writer
	Client        *http.Client
	DiscoverOpts  *chrome.DiscoveryOptions
}

type cftManifest struct {
	Channels struct {
		Stable cftChannel `json:"Stable"`
	} `json:"channels"`
}

type cftChannel struct {
	Version   string `json:"version"`
	Downloads struct {
		Chrome []cftDownload `json:"chrome"`
	} `json:"downloads"`
}

type cftDownload struct {
	Platform string `json:"platform"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

func DiscoverBrowser(opts ChromeOptions) (chrome.BinaryMatch, error) {
	if opts.DiscoverOpts != nil {
		return chrome.DiscoverBinaryDetailedIn(*opts.DiscoverOpts)
	}
	return chrome.DiscoverBinaryDetailed()
}

func EnsureBrowser(ctx context.Context, opts ChromeOptions) (string, error) {
	if !opts.Force {
		if match, err := DiscoverBrowser(opts); err == nil {
			return match.Path, nil
		}
	}
	if opts.NoAutoInstall {
		return "", fmt.Errorf("%w: no Chrome/Chromium binary found (install Chrome/Chromium, pass --chrome-bin, or run `termcast-browser setup --browser`)", ErrAutoInstallDisabled)
	}

	platform, err := ChromePlatform(cmp.Or(opts.GOOS, runtime.GOOS), cmp.Or(opts.GOARCH, runtime.GOARCH))
	if err != nil {
		return "", err
	}

	rel, err := fetchChromeRelease(ctx, opts, platform)
	if err != nil {
		return "", err
	}
	expectedSHA, err := resolveChromeSHA256(ctx, opts, rel.download)
	if err != nil {
		return "", err
	}

	browsersDir := cmp.Or(opts.BrowsersDir, BrowsersDir())
	return downloadAndInstallChrome(ctx, opts, chromeInstallSpec{
		browsersDir: browsersDir,
		version:     rel.version,
		platform:    platform,
		url:         rel.download.URL,
		sha256:      expectedSHA,
	})
}

type chromeRelease struct {
	version  string
	download cftDownload
}

type chromeInstallSpec struct {
	browsersDir string
	version     string
	platform    string
	url         string
	sha256      string
}

func downloadAndInstallChrome(ctx context.Context, opts ChromeOptions, spec chromeInstallSpec) (string, error) {
	if err := os.MkdirAll(spec.browsersDir, 0o755); err != nil {
		return "", fmt.Errorf("setup: create browsers dir %s: %w", spec.browsersDir, err)
	}

	archivePath := filepath.Join(spec.browsersDir, fmt.Sprintf(".chrome-%s-%s.zip", spec.version, spec.platform))
	defer func() { _ = os.Remove(archivePath) }()

	_, err := DownloadFile(ctx, DownloadRequest{
		URL:            spec.url,
		DestPath:       archivePath,
		ExpectedSHA256: spec.sha256,
		Mode:           0o644,
		Step:           opts.Step,
		Component:      "Chrome for Testing " + spec.version,
		Progress:       opts.Progress,
		Client:         opts.Client,
	})
	if err != nil {
		return "", err
	}

	return extractChromeArchive(ctx, spec.browsersDir, archivePath, spec.version)
}

func extractChromeArchive(ctx context.Context, browsersDir, archivePath, version string) (string, error) {
	stageDir, err := os.MkdirTemp(browsersDir, ".chrome-stage-*")
	if err != nil {
		return "", fmt.Errorf("setup: create staging dir: %w", err)
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := unzipArchive(ctx, archivePath, stageDir); err != nil {
		return "", err
	}

	targetDir := filepath.Join(browsersDir, "chrome-"+version)
	if err := replaceDirectory(stageDir, targetDir); err != nil {
		return "", err
	}
	installed = true

	binPath := findExtractedChromeBinary(targetDir)
	if binPath == "" {
		return "", fmt.Errorf("setup: extracted Chrome archive in %s does not contain an executable browser binary", targetDir)
	}
	if err := os.Chmod(binPath, 0o755); err != nil {
		return "", fmt.Errorf("setup: chmod %s: %w", binPath, err)
	}
	return binPath, nil
}

func fetchChromeRelease(ctx context.Context, opts ChromeOptions, platform string) (chromeRelease, error) {
	manifestURL := resolveChromeManifestURL(cmp.Or(strings.TrimRight(opts.BaseURL, "/"), ChromeBaseURL()))
	body, err := httpGetBytes(ctx, opts.Client, manifestURL, maxManifestBytes)
	if err != nil {
		return chromeRelease{}, fmt.Errorf("setup: fetch Chrome for Testing manifest: %w", err)
	}

	var manifest cftManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return chromeRelease{}, fmt.Errorf("setup: decode Chrome for Testing manifest: %w", err)
	}
	stable := manifest.Channels.Stable
	if stable.Version == "" {
		return chromeRelease{}, errors.New("setup: Chrome for Testing manifest missing Stable version")
	}
	for _, entry := range stable.Downloads.Chrome {
		if entry.Platform == platform && entry.URL != "" {
			return chromeRelease{version: stable.Version, download: entry}, nil
		}
	}
	return chromeRelease{}, fmt.Errorf("setup: Chrome for Testing manifest has no download for platform %q", platform)
}

func resolveChromeManifestURL(baseURL string) string {
	if strings.HasSuffix(baseURL, ".json") {
		return baseURL
	}
	return baseURL + "/" + cftManifestFilename
}

func resolveChromeSHA256(ctx context.Context, opts ChromeOptions, entry cftDownload) (string, error) {
	if sum := strings.TrimSpace(entry.SHA256); sum != "" {
		return sum, nil
	}
	shaURL := entry.URL + ".sha256"
	res, err := httpGetOptional(ctx, opts.Client, shaURL, maxChecksumBytes)
	if err != nil {
		return "", fmt.Errorf("setup: fetch %s: %w", shaURL, err)
	}
	if res.status == http.StatusNotFound {
		if allowAbsentChromeSHA256(entry.URL, strings.TrimSpace(opts.BaseURL)) {
			return "", nil
		}
		return "", fmt.Errorf("setup: refusing unverified non-HTTPS download %s without SHA256 checksum", entry.URL)
	}
	if res.status != http.StatusOK {
		return "", fmt.Errorf("setup: fetch %s returned HTTP %d", shaURL, res.status)
	}
	sum, ok := ParseChecksumFile(string(res.body), filepath.Base(entry.URL))
	if !ok {
		return "", fmt.Errorf("setup: invalid sha256 file at %s", shaURL)
	}
	return sum, nil
}

func allowAbsentChromeSHA256(downloadURL, explicitBaseURL string) bool {
	dl, err := url.Parse(downloadURL)
	if err != nil {
		return false
	}
	if strings.EqualFold(dl.Scheme, "https") {
		return true
	}
	if explicitBaseURL == "" {
		return false
	}
	base, err := url.Parse(explicitBaseURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(dl.Scheme, base.Scheme) && strings.EqualFold(dl.Host, base.Host)
}

func unzipArchive(ctx context.Context, zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("setup: open zip archive %s: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	cleanDest := filepath.Clean(destDir)
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := extractZipEntry(f, cleanDest); err != nil {
			return err
		}
	}
	return nil
}

func extractZipEntry(f *zip.File, cleanDest string) error {
	targetPath := filepath.Join(cleanDest, f.Name)
	rel, err := filepath.Rel(cleanDest, targetPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("setup: archive entry %q escapes target directory", f.Name)
	}
	if f.FileInfo().IsDir() {
		return os.MkdirAll(targetPath, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	if f.Mode()&os.ModeSymlink != 0 {
		return extractZipSymlink(f, targetPath)
	}
	return extractZipFile(f, targetPath)
}

func extractZipSymlink(f *zip.File, targetPath string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	linkBytes, err := io.ReadAll(io.LimitReader(rc, 4096))
	if err != nil {
		return err
	}
	_ = os.Remove(targetPath)
	return os.Symlink(string(linkBytes), targetPath)
}

func extractZipFile(f *zip.File, targetPath string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	mode := f.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func replaceDirectory(stageDir, targetDir string) error {
	if _, err := os.Stat(targetDir); err == nil {
		backupDir := targetDir + ".old"
		_ = os.RemoveAll(backupDir)
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("setup: move existing %s aside: %w", targetDir, err)
		}
		if err := os.Rename(stageDir, targetDir); err != nil {
			_ = os.Rename(backupDir, targetDir)
			return fmt.Errorf("setup: install %s: %w", targetDir, err)
		}
		_ = os.RemoveAll(backupDir)
		return nil
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		return fmt.Errorf("setup: install %s: %w", targetDir, err)
	}
	return nil
}

func findExtractedChromeBinary(versionDir string) string {
	candidates := []string{
		filepath.Join("chrome-linux64", "chrome"),
		filepath.Join("chrome-linux-arm64", "chrome"),
		filepath.Join("chrome-linux", "chrome"),
		filepath.Join("chrome-mac-arm64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
		filepath.Join("chrome-mac-x64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
		"chrome",
	}
	for _, rel := range candidates {
		p := filepath.Join(versionDir, rel)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

type httpResponse struct {
	body   []byte
	status int
}

func httpGetBytes(ctx context.Context, client *http.Client, url string, maxBytes int64) ([]byte, error) {
	res, err := httpGetOptional(ctx, client, url, maxBytes)
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", res.status, url)
	}
	return res.body, nil
}

func httpGetOptional(ctx context.Context, client *http.Client, url string, maxBytes int64) (httpResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return httpResponse{}, err
	}
	req.Header.Set("User-Agent", defaultDownloadUserAgent)

	resp, err := cmp.Or(client, http.DefaultClient).Do(req)
	if err != nil {
		return httpResponse{}, normalizeCancelErr(ctx, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return httpResponse{status: resp.StatusCode}, normalizeCancelErr(ctx, err)
	}
	return httpResponse{body: body, status: resp.StatusCode}, nil
}
