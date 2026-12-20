package chrome

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const cdpHTTPTimeout = 10 * time.Second

var defaultCDPHTTPClient = &http.Client{Timeout: cdpHTTPTimeout}

type DiscoveryOptions struct {
	PathEnv        string
	PlaywrightDirs []string
	SystemPaths    []string
}

type cdpEndpoint struct {
	addr  string
	wsURL string
}

func DiscoverBinary() (string, error) {
	return DiscoverBinaryIn(defaultDiscoveryOptions())
}

func DiscoverBinaryIn(opts DiscoveryOptions) (string, error) {
	native, snapFallback := findInPath(opts.PathEnv)
	if native != "" {
		return native, nil
	}
	if sysPath := firstExecutable(opts.SystemPaths); sysPath != "" {
		return sysPath, nil
	}
	if pwPath := findInPlaywright(opts.PlaywrightDirs); pwPath != "" {
		return pwPath, nil
	}
	if snapFallback != "" {
		return snapFallback, nil
	}
	return "", errors.New("chrome: no Chrome, Chromium, or Playwright Chromium binary found (set --chrome-bin)")
}

func resolveExternalCDP(ctx context.Context, raw string) (cdpEndpoint, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return cdpEndpoint{}, fmt.Errorf("chrome: invalid external cdp url %q", raw)
	}
	if u.Scheme == "ws" || u.Scheme == "wss" {
		return cdpEndpoint{addr: u.Host, wsURL: u.String()}, nil
	}

	versionURL := fmt.Sprintf("%s://%s/json/version", u.Scheme, u.Host)
	wsURL, err := fetchBrowserWSURL(ctx, defaultCDPHTTPClient, versionURL)
	if err != nil {
		return cdpEndpoint{}, fmt.Errorf("chrome: probe external cdp %s: %w", raw, err)
	}
	return cdpEndpoint{addr: u.Host, wsURL: wsURL}, nil
}

func fetchBrowserWSURL(ctx context.Context, client *http.Client, versionURL string) (string, error) {
	if client == nil {
		client = defaultCDPHTTPClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, versionURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, versionURL)
	}

	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode /json/version: %w", err)
	}
	if payload.WebSocketDebuggerURL == "" {
		return "", errors.New("missing webSocketDebuggerUrl in /json/version")
	}
	return payload.WebSocketDebuggerURL, nil
}

func extractDebugPort(addr string) string {
	if addr == "" {
		return "0"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "0"
	}
	return port
}

func defaultDiscoveryOptions() DiscoveryOptions {
	var pwDirs []string
	if envDir := os.Getenv("PLAYWRIGHT_BROWSERS_PATH"); envDir != "" && envDir != "0" {
		pwDirs = append(pwDirs, envDir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		pwDirs = append(pwDirs,
			filepath.Join(home, ".cache", "ms-playwright"),
			filepath.Join(home, "Library", "Caches", "ms-playwright"),
		)
	}

	var sysPaths []string
	if runtime.GOOS == "darwin" {
		sysPaths = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	}
	return DiscoveryOptions{
		PathEnv:        os.Getenv("PATH"),
		PlaywrightDirs: pwDirs,
		SystemPaths:    sysPaths,
	}
}

func findInPath(pathEnv string) (string, string) {
	names := []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}
	dirs := filepath.SplitList(pathEnv)

	var snapFallback string
	for _, name := range names {
		for _, dir := range dirs {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, name)
			if !isExecutableFile(candidate) {
				continue
			}
			if !isSnapBacked(candidate) {
				return candidate, snapFallback
			}
			if snapFallback == "" {
				snapFallback = candidate
			}
		}
	}
	return "", snapFallback
}

func findInPlaywright(dirs []string) string {
	fullRel := []string{
		filepath.Join("chrome-linux64", "chrome"),
		filepath.Join("chrome-linux", "chrome"),
		filepath.Join("chrome-mac-arm64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
		filepath.Join("chrome-mac-arm64", "Chromium.app", "Contents", "MacOS", "Chromium"),
		filepath.Join("chrome-mac", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
		filepath.Join("chrome-mac", "Chromium.app", "Contents", "MacOS", "Chromium"),
	}
	if found := findPlaywrightPrefix(dirs, "chromium-", fullRel); found != "" {
		return found
	}

	shellRel := []string{
		filepath.Join("chrome-headless-shell-linux64", "chrome-headless-shell"),
		filepath.Join("chrome-headless-shell-linux", "chrome-headless-shell"),
		filepath.Join("chrome-headless-shell-mac-arm64", "chrome-headless-shell"),
		filepath.Join("chrome-headless-shell-mac", "chrome-headless-shell"),
	}
	return findPlaywrightPrefix(dirs, "chromium_headless_shell-", shellRel)
}

type pwRevision struct {
	rev  int
	path string
}

func findPlaywrightPrefix(dirs []string, prefix string, relCandidates []string) string {
	var matches []pwRevision
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			suffix, ok := strings.CutPrefix(entry.Name(), prefix)
			if !ok {
				continue
			}
			rev, err := strconv.Atoi(suffix)
			if err != nil {
				continue
			}
			matches = append(matches, pwRevision{rev: rev, path: filepath.Join(root, entry.Name())})
		}
	}

	slices.SortFunc(matches, func(a, b pwRevision) int {
		return cmp.Compare(b.rev, a.rev)
	})
	for _, m := range matches {
		for _, rel := range relCandidates {
			candidate := filepath.Join(m.path, rel)
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func firstExecutable(paths []string) string {
	for _, candidate := range paths {
		if isExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func isSnapBacked(path string) bool {
	if strings.HasPrefix(path, "/snap/") {
		return true
	}
	if target, err := filepath.EvalSymlinks(path); err == nil && strings.Contains(target, "/snap") {
		return true
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 64*1024 {
		return false
	}
	return strings.HasPrefix(string(data), "#!") && strings.Contains(string(data), "/snap/bin/chromium")
}
