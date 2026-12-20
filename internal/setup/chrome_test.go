package setup_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/setup"
)

func TestEnsureBrowserReusesExistingWithoutNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	binDir := filepath.Join(t.TempDir(), "bin")
	existing := filepath.Join(binDir, "google-chrome")
	writeTestExec(t, existing, "#!/bin/sh\nexit 0\n")

	got, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
		BaseURL:     srv.URL,
		BrowsersDir: filepath.Join(t.TempDir(), "browsers"),
		Client:      srv.Client(),
		DiscoverOpts: &chrome.DiscoveryOptions{
			PathEnv: binDir,
		},
	})
	if err != nil {
		t.Fatalf("EnsureBrowser() error = %v", err)
	}
	if got != existing {
		t.Fatalf("EnsureBrowser() = %q, want %q", got, existing)
	}
	if hits.Load() != 0 {
		t.Fatalf("unexpected HTTP hits = %d, want 0", hits.Load())
	}
}

func TestEnsureBrowserRespectsNoAutoInstall(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
		BaseURL:       srv.URL,
		BrowsersDir:   filepath.Join(t.TempDir(), "browsers"),
		NoAutoInstall: true,
		Client:        srv.Client(),
		DiscoverOpts: &chrome.DiscoveryOptions{
			PathEnv: t.TempDir(),
		},
	})
	if !errors.Is(err, setup.ErrAutoInstallDisabled) {
		t.Fatalf("EnsureBrowser(NoAutoInstall) error = %v, want ErrAutoInstallDisabled", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("unexpected HTTP hits = %d, want 0", hits.Load())
	}
}

func TestEnsureBrowserDownloadsVerifiesAndExtracts(t *testing.T) {
	archive := buildTestZip(t, map[string]string{
		"chrome-linux64/chrome": "#!/bin/sh\necho fake-chrome\n",
		"chrome-linux64/README": "chrome for testing\n",
	})
	archiveSum := sha256Hex(archive)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/last-known-good-versions-with-downloads.json":
			manifest := fmt.Sprintf(`{
				"channels": {
					"Stable": {
						"version": "131.0.6778.204",
						"downloads": {
							"chrome": [
								{"platform": "linux64", "url": "%s/chrome-linux64.zip", "sha256": "%s"}
							]
						}
					}
				}
			}`, srv.URL, archiveSum)
			_, _ = w.Write([]byte(manifest))
		case "/chrome-linux64.zip":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	browsersDir := filepath.Join(t.TempDir(), "browsers")
	var progress bytes.Buffer
	got, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
		BaseURL:     srv.URL,
		BrowsersDir: browsersDir,
		GOOS:        "linux",
		GOARCH:      "amd64",
		Step:        "1/1",
		Progress:    &progress,
		Client:      srv.Client(),
		DiscoverOpts: &chrome.DiscoveryOptions{
			PathEnv:     t.TempDir(),
			ManagedDirs: []string{browsersDir},
		},
	})
	if err != nil {
		t.Fatalf("EnsureBrowser() error = %v", err)
	}

	want := filepath.Join(browsersDir, "chrome-131.0.6778.204", "chrome-linux64", "chrome")
	if got != want {
		t.Fatalf("EnsureBrowser() = %q, want %q", got, want)
	}
	info, err := os.Stat(got)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", got, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("installed chrome mode = %o, want executable", info.Mode().Perm())
	}

	discovered, err := chrome.DiscoverBinaryIn(chrome.DiscoveryOptions{
		PathEnv:     t.TempDir(),
		ManagedDirs: []string{browsersDir},
	})
	if err != nil || discovered != want {
		t.Fatalf("DiscoverBinaryIn() = (%q, %v), want %q", discovered, err, want)
	}

	if !strings.Contains(progress.String(), "Chrome for Testing") || !strings.Contains(progress.String(), "100%") {
		t.Fatalf("progress output = %q, want Chrome for Testing and 100%%", progress.String())
	}
	assertNoTempEntries(t, browsersDir)
}

func TestEnsureBrowserRejectsSHA256Mismatch(t *testing.T) {
	archive := buildTestZip(t, map[string]string{
		"chrome-linux64/chrome": "#!/bin/sh\nexit 0\n",
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/last-known-good-versions-with-downloads.json":
			manifest := fmt.Sprintf(`{
				"channels": {
					"Stable": {
						"version": "131.0.6778.204",
						"downloads": {
							"chrome": [
								{"platform": "linux64", "url": "%s/chrome-linux64.zip", "sha256": "%s"}
							]
						}
					}
				}
			}`, srv.URL, strings.Repeat("f", 64))
			_, _ = w.Write([]byte(manifest))
		case "/chrome-linux64.zip":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	browsersDir := filepath.Join(t.TempDir(), "browsers")
	_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
		BaseURL:     srv.URL,
		BrowsersDir: browsersDir,
		GOOS:        "linux",
		GOARCH:      "amd64",
		Client:      srv.Client(),
		DiscoverOpts: &chrome.DiscoveryOptions{
			PathEnv:     t.TempDir(),
			ManagedDirs: []string{browsersDir},
		},
	})
	if !errors.Is(err, setup.ErrChecksumMismatch) {
		t.Fatalf("EnsureBrowser(bad sha256) error = %v, want ErrChecksumMismatch", err)
	}
	assertDirEmpty(t, browsersDir)
}

func TestEnsureBrowserSidecarSHA256Verification(t *testing.T) {
	archive := buildTestZip(t, map[string]string{
		"chrome-linux64/chrome": "#!/bin/sh\necho sidecar-chrome\n",
	})
	archiveSum := sha256Hex(archive)

	t.Run("Rejects500SidecarError", func(t *testing.T) {
		srv := newSidecarChromeServer(t, archive, func(w http.ResponseWriter) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		})
		browsersDir := filepath.Join(t.TempDir(), "browsers")
		_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: browsersDir,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      srv.Client(),
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{browsersDir},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("EnsureBrowser(500 sha256) error = %v, want HTTP 500 error", err)
		}
		assertDirEmpty(t, browsersDir)
	})

	t.Run("RejectsMalformedSidecarBody", func(t *testing.T) {
		srv := newSidecarChromeServer(t, archive, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte("not-a-valid-sha256-checksum\n"))
		})
		browsersDir := filepath.Join(t.TempDir(), "browsers")
		_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: browsersDir,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      srv.Client(),
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{browsersDir},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "invalid sha256") {
			t.Fatalf("EnsureBrowser(malformed sha256) error = %v, want invalid sha256 error", err)
		}
		assertDirEmpty(t, browsersDir)
	})

	t.Run("RejectsNetworkErrorOnSidecar", func(t *testing.T) {
		srv := newSidecarChromeServer(t, archive, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(archiveSum + "  chrome-linux64.zip\n"))
		})
		baseTransport := srv.Client().Transport
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, ".sha256") {
					return nil, errors.New("simulated network reset")
				}
				return baseTransport.RoundTrip(r)
			}),
		}
		browsersDir := filepath.Join(t.TempDir(), "browsers")
		_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: browsersDir,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      client,
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{browsersDir},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "simulated network reset") {
			t.Fatalf("EnsureBrowser(network err sha256) error = %v, want network error", err)
		}
		assertDirEmpty(t, browsersDir)
	})

	t.Run("RejectsNonHTTPS404WithoutExplicitSameOriginBaseURL", func(t *testing.T) {
		t.Setenv(setup.EnvChromeBaseURL, "")
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case setup.DefaultChromeBaseURL + "/last-known-good-versions-with-downloads.json":
					body := `{"channels":{"Stable":{"version":"131.0.6778.204","downloads":{"chrome":[{"platform":"linux64","url":"http://insecure.example.test/chrome-linux64.zip"}]}}}}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header:     make(http.Header),
					}, nil
				case "http://insecure.example.test/chrome-linux64.zip.sha256":
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader("not found")),
						Header:     make(http.Header),
					}, nil
				default:
					return nil, fmt.Errorf("unexpected URL %s", r.URL.String())
				}
			}),
		}
		browsersDir := filepath.Join(t.TempDir(), "browsers")
		_, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BrowsersDir: browsersDir,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      client,
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{browsersDir},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
			t.Fatalf("EnsureBrowser(non-HTTPS 404) error = %v, want non-HTTPS rejection", err)
		}
		assertDirEmpty(t, browsersDir)
	})

	t.Run("Allows404SidecarOverHTTPSAndVerifies200Strictly", func(t *testing.T) {
		var sidecarMode atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/last-known-good-versions-with-downloads.json":
				manifest := fmt.Sprintf(`{"channels":{"Stable":{"version":"131.0.6778.204","downloads":{"chrome":[{"platform":"linux64","url":"%s/chrome-linux64.zip"}]}}}}`, srv.URL)
				_, _ = w.Write([]byte(manifest))
			case "/chrome-linux64.zip.sha256":
				switch sidecarMode.Load() {
				case 0:
					http.NotFound(w, r)
				case 1:
					_, _ = fmt.Fprintf(w, "%s  chrome-linux64.zip\n", archiveSum)
				default:
					_, _ = fmt.Fprintf(w, "%s  chrome-linux64.zip\n", strings.Repeat("d", 64))
				}
			case "/chrome-linux64.zip":
				_, _ = w.Write(archive)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// 404 over HTTPS succeeds.
		dir404 := filepath.Join(t.TempDir(), "b404")
		if _, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: dir404,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      srv.Client(),
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{dir404},
			},
		}); err != nil {
			t.Fatalf("EnsureBrowser(HTTPS 404 sha256) error = %v", err)
		}

		// 200 matching sidecar succeeds.
		sidecarMode.Store(1)
		dir200 := filepath.Join(t.TempDir(), "b200")
		if _, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: dir200,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      srv.Client(),
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{dir200},
			},
		}); err != nil {
			t.Fatalf("EnsureBrowser(HTTPS 200 sha256) error = %v", err)
		}

		// 200 mismatched sidecar fails strictly.
		sidecarMode.Store(2)
		dirBad := filepath.Join(t.TempDir(), "bbad")
		if _, err := setup.EnsureBrowser(t.Context(), setup.ChromeOptions{
			BaseURL:     srv.URL,
			BrowsersDir: dirBad,
			GOOS:        "linux",
			GOARCH:      "amd64",
			Client:      srv.Client(),
			DiscoverOpts: &chrome.DiscoveryOptions{
				PathEnv:     t.TempDir(),
				ManagedDirs: []string{dirBad},
			},
		}); !errors.Is(err, setup.ErrChecksumMismatch) {
			t.Fatalf("EnsureBrowser(HTTPS 200 bad sha256) error = %v, want ErrChecksumMismatch", err)
		}
	})
}

func newSidecarChromeServer(t *testing.T, archive []byte, handleSidecar func(http.ResponseWriter)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/last-known-good-versions-with-downloads.json":
			manifest := fmt.Sprintf(`{"channels":{"Stable":{"version":"131.0.6778.204","downloads":{"chrome":[{"platform":"linux64","url":"%s/chrome-linux64.zip"}]}}}}`, srv.URL)
			_, _ = w.Write([]byte(manifest))
		case "/chrome-linux64.zip.sha256":
			handleSidecar(w)
		case "/chrome-linux64.zip":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func buildTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		hdr := &zip.FileHeader{
			Name:   name,
			Method: zip.Deflate,
		}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip CreateHeader(%s) error = %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip Write(%s) error = %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close() error = %v", err)
	}
	return buf.Bytes()
}

func writeTestExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
}

func assertNoTempEntries(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("found leftover temp entry %q in %s", entry.Name(), dir)
		}
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty dir %s, got %v", dir, entryNames(entries))
	}
}
