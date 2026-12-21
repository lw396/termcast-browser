package setup

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lw396/termcast-browser/internal/term"
)

const (
	defaultDownloadMode      = os.FileMode(0o644)
	progressEmitInterval     = 100 * time.Millisecond
	progressMinPercentStep   = 5
	bytesPerMB               = 1024.0 * 1024.0
	defaultDownloadUserAgent = "termcast-browser-setup"
	maxChecksumBytes         = 256 << 10
)

var (
	ErrChecksumMismatch    = errors.New("setup: sha256 checksum mismatch")
	ErrAutoInstallDisabled = errors.New("setup: automatic dependency installation is disabled (--no-auto-install)")
)

type DownloadRequest struct {
	URL            string
	DestPath       string
	ExpectedSHA256 string
	Mode           os.FileMode
	Step           string
	Component      string
	Progress       io.Writer
	Client         *http.Client
}

func DownloadFile(ctx context.Context, req DownloadRequest) (string, error) {
	if strings.TrimSpace(req.URL) == "" {
		return "", errors.New("setup: download URL is empty")
	}
	if strings.TrimSpace(req.DestPath) == "" {
		return "", errors.New("setup: destination path is empty")
	}

	destDir := filepath.Dir(req.DestPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("setup: create target directory %s: %w", destDir, err)
	}

	tmpFile, err := os.CreateTemp(destDir, "."+filepath.Base(req.DestPath)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("setup: create temp file in %s: %w", destDir, err)
	}
	tmpPath := tmpFile.Name()
	succeeded := false
	defer func() {
		if !succeeded {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	actualSum, err := streamDownloadToFile(ctx, req, tmpFile)
	if err != nil {
		return "", err
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("setup: close temp file: %w", err)
	}

	if err := finalizeDownloadedFile(tmpPath, req, actualSum); err != nil {
		return "", err
	}
	succeeded = true
	return actualSum, nil
}

func streamDownloadToFile(ctx context.Context, req DownloadRequest, dst *os.File) (string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return "", fmt.Errorf("setup: create request for %s: %w", req.URL, err)
	}
	httpReq.Header.Set("User-Agent", defaultDownloadUserAgent)

	client := cmp.Or(req.Client, http.DefaultClient)
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", normalizeCancelErr(ctx, fmt.Errorf("setup: download %s: %w", req.URL, err))
	}
	defer resp.Body.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = resp.Body.Close()
	})
	defer stopCancel()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("setup: download %s failed with HTTP %d", req.URL, resp.StatusCode)
	}

	hasher := sha256.New()
	pw := newProgressWriter(req, resp.ContentLength)
	writer := io.MultiWriter(dst, hasher, pw)
	if _, err := io.Copy(writer, resp.Body); err != nil {
		pw.Abort()
		return "", normalizeCancelErr(ctx, fmt.Errorf("setup: read %s: %w", req.URL, err))
	}
	pw.Finish()
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func finalizeDownloadedFile(tmpPath string, req DownloadRequest, actualSum string) error {
	if req.ExpectedSHA256 != "" {
		if err := VerifySHA256(actualSum, req.ExpectedSHA256); err != nil {
			return err
		}
	}
	mode := cmp.Or(req.Mode, defaultDownloadMode)
	if err := os.Chmod(tmpPath, mode); err != nil {
		return fmt.Errorf("setup: chmod %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, req.DestPath); err != nil {
		return fmt.Errorf("setup: replace %s: %w", req.DestPath, err)
	}
	return nil
}

func VerifySHA256(actual, expected string) error {
	normActual := strings.ToLower(strings.TrimSpace(actual))
	normExpected := strings.ToLower(strings.TrimSpace(expected))
	if !isHexSHA256(normExpected) {
		return fmt.Errorf("%w: invalid expected sha256 %q", ErrChecksumMismatch, expected)
	}
	if subtle.ConstantTimeCompare([]byte(normActual), []byte(normExpected)) != 1 {
		return fmt.Errorf("%w: got %s, want %s", ErrChecksumMismatch, normActual, normExpected)
	}
	return nil
}

func ParseChecksumFile(content, filename string) (string, bool) {
	baseName := filepath.Base(filename)
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 1 && isHexSHA256(fields[0]) {
			return strings.ToLower(fields[0]), true
		}
		if len(fields) < 2 || !isHexSHA256(fields[0]) {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == filename || filepath.Base(name) == baseName {
			return strings.ToLower(fields[0]), true
		}
	}
	return "", false
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func normalizeCancelErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

type progressWriter struct {
	out       io.Writer
	step      string
	component string
	total     int64
	isTTY     bool

	started     time.Time
	lastEmit    time.Time
	lastPercent int
	written     int64
	emitted     bool
}

func newProgressWriter(req DownloadRequest, total int64) *progressWriter {
	return &progressWriter{
		out:         req.Progress,
		step:        req.Step,
		component:   cmp.Or(req.Component, "dependency"),
		total:       total,
		isTTY:       term.IsTerminalWriter(req.Progress),
		started:     time.Now(),
		lastPercent: -1,
	}
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.written += int64(len(b))
	if p.out == nil {
		return len(b), nil
	}
	if p.shouldEmit() {
		p.emit(false)
	}
	return len(b), nil
}

func (p *progressWriter) Finish() {
	if p.out == nil {
		return
	}
	if !p.isTTY && p.emitted && p.total > 0 && p.lastPercent >= 100 {
		return
	}
	p.emit(true)
}

func (p *progressWriter) Abort() {
	if p.out == nil || !p.emitted || !p.isTTY {
		return
	}
	_, _ = io.WriteString(p.out, "\n")
}

func (p *progressWriter) shouldEmit() bool {
	if !p.emitted {
		return true
	}
	if time.Since(p.lastEmit) >= progressEmitInterval {
		return true
	}
	if p.total > 0 {
		pct := int(p.written * 100 / p.total)
		if pct-p.lastPercent >= progressMinPercentStep {
			return true
		}
	}
	return false
}

func (p *progressWriter) emit(final bool) {
	line := p.formatLine(final)
	if p.isTTY {
		suffix := ""
		if final {
			suffix = "\n"
		}
		_, _ = fmt.Fprintf(p.out, "\r\x1b[2K%s%s", line, suffix)
	} else {
		_, _ = fmt.Fprintf(p.out, "%s\n", line)
	}
	p.emitted = true
	p.lastEmit = time.Now()
	if p.total > 0 {
		p.lastPercent = int(min(p.written*100/p.total, 100))
	}
}

func (p *progressWriter) formatLine(final bool) string {
	prefix := ""
	if p.step != "" {
		prefix = fmt.Sprintf("[%s] ", p.step)
	}

	elapsed := max(time.Since(p.started).Seconds(), 0.001)
	mbDone := float64(p.written) / bytesPerMB
	speed := mbDone / elapsed

	if p.total > 0 {
		pct := min(int(p.written*100/p.total), 100)
		if final {
			pct = 100
		}
		mbTotal := float64(p.total) / bytesPerMB
		return fmt.Sprintf("%sDownloading %s... %d%% (%.2f/%.2f MB, %.2f MB/s)",
			prefix, p.component, pct, mbDone, mbTotal, speed)
	}
	if final {
		return fmt.Sprintf("%sDownloaded %s (%.2f MB, %.2f MB/s)",
			prefix, p.component, mbDone, speed)
	}
	return fmt.Sprintf("%sDownloading %s... %.2f MB (%.2f MB/s)",
		prefix, p.component, mbDone, speed)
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
