package chrome

import (
	"bufio"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultInitialWidth  = 1280
	defaultInitialHeight = 720
	defaultStartTimeout  = 15 * time.Second
	defaultRestartDelay  = 200 * time.Millisecond
	processStopGrace     = 2 * time.Second
	cdpHTTPTimeout       = 10 * time.Second
	devtoolsListeningKey = "DevTools listening on "
)

var defaultCDPHTTPClient = &http.Client{Timeout: cdpHTTPTimeout}

type DiscoveryOptions struct {
	PathEnv        string
	PlaywrightDirs []string
	SystemPaths    []string
}

type ProcessConfig struct {
	Binary         string
	CDPAddr        string
	ExternalCDPURL string
	UserDataDir    string
	InitialURL     string
	InitialWidth   int
	InitialHeight  int
	RestartDelay   time.Duration
	StartTimeout   time.Duration
}

type cdpEndpoint struct {
	addr  string
	wsURL string
}

type managedInstance struct {
	cmd      *exec.Cmd
	pid      int
	cdpAddr  string
	wsURL    string
	waitDone chan struct{}
	waitErr  error
}

type stderrMonitor struct {
	wsCh          chan string
	done          chan struct{}
	mu            sync.Mutex
	tail          []string
	sandboxFailed bool
}

func newStderrMonitor() *stderrMonitor {
	return &stderrMonitor{
		wsCh: make(chan string, 1),
		done: make(chan struct{}),
	}
}

func (m *stderrMonitor) drain(r io.Reader) {
	defer close(m.done)

	scanner := bufio.NewScanner(r)
	sent := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !sent {
			if _, after, ok := strings.Cut(line, devtoolsListeningKey); ok {
				m.wsCh <- strings.TrimSpace(after)
				sent = true
			}
		}
		m.mu.Lock()
		if strings.Contains(line, "No usable sandbox") {
			m.sandboxFailed = true
		}
		m.tail = append(m.tail, line)
		if len(m.tail) > 12 {
			m.tail = m.tail[len(m.tail)-12:]
		}
		m.mu.Unlock()
	}
}

func (m *stderrMonitor) summary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.tail, " | ")
}

func (m *stderrMonitor) failedSandbox() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sandboxFailed
}

type Process struct {
	cfg ProcessConfig

	mu            sync.Mutex
	started       bool
	closing       bool
	external      bool
	noSandbox     bool
	binary        string
	cdpAddr       string
	wsURL         string
	current       *managedInstance
	changed       chan struct{}
	stopCh        chan struct{}
	superviseDone chan struct{}
}

func NewProcess(cfg ProcessConfig) *Process {
	return &Process{
		cfg:     cfg,
		changed: make(chan struct{}),
		stopCh:  make(chan struct{}),
	}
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

func (p *Process) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if p.cfg.ExternalCDPURL != "" {
		return p.startExternal(ctx)
	}
	return p.startManaged(ctx)
}

func (p *Process) CDPAddr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cdpAddr != "" {
		return p.cdpAddr
	}
	return p.cfg.CDPAddr
}

func (p *Process) BrowserWSURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wsURL
}

func (p *Process) PID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.external || p.current == nil {
		return 0
	}
	return p.current.pid
}

func (p *Process) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *Process) Close() error {
	p.mu.Lock()
	if p.closing {
		done := p.superviseDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	p.closing = true
	external := p.external
	inst := p.current
	done := p.superviseDone
	close(p.stopCh)
	p.mu.Unlock()

	if external {
		return nil
	}
	if inst != nil {
		terminateInstance(inst)
	}
	if done != nil {
		<-done
	}
	return nil
}

func (p *Process) startExternal(ctx context.Context) error {
	ep, err := resolveExternalCDP(ctx, p.cfg.ExternalCDPURL)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.started = true
	p.external = true
	p.cdpAddr = ep.addr
	p.wsURL = ep.wsURL
	p.mu.Unlock()
	return nil
}

func (p *Process) startManaged(ctx context.Context) error {
	bin := p.cfg.Binary
	if bin == "" {
		discovered, err := DiscoverBinary()
		if err != nil {
			return err
		}
		bin = discovered
	}

	inst, err := p.launchWithSandboxFallback(ctx, bin)
	if err != nil {
		return err
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		terminateInstance(inst)
		return context.Canceled
	}
	p.started = true
	p.binary = bin
	p.current = inst
	p.cdpAddr = inst.cdpAddr
	p.wsURL = inst.wsURL
	p.superviseDone = make(chan struct{})
	p.mu.Unlock()

	go p.superviseLoop(inst)
	return nil
}

func (p *Process) superviseLoop(inst *managedInstance) {
	defer close(p.superviseDone)

	for {
		select {
		case <-p.stopCh:
			terminateInstance(inst)
			return
		case <-inst.waitDone:
		}

		if p.isClosing() || !p.waitRestartDelay() {
			return
		}
		next, err := p.restartInstance()
		if err != nil {
			continue
		}
		inst = next
	}
}

func (p *Process) restartInstance() (*managedInstance, error) {
	p.mu.Lock()
	bin := p.binary
	p.mu.Unlock()

	startCtx, cancel := context.WithTimeout(context.Background(), p.startTimeout())
	defer cancel()

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-p.stopCh:
			cancel()
		case <-stopWatch:
		}
	}()
	inst, err := p.launchWithSandboxFallback(startCtx, bin)
	close(stopWatch)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		terminateInstance(inst)
		return nil, context.Canceled
	}
	p.current = inst
	p.cdpAddr = inst.cdpAddr
	p.wsURL = inst.wsURL
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	return inst, nil
}

var errSandboxUnavailable = errors.New("chrome: no usable sandbox")

func (p *Process) launchWithSandboxFallback(ctx context.Context, bin string) (*managedInstance, error) {
	p.mu.Lock()
	noSandbox := p.noSandbox
	p.mu.Unlock()

	inst, err := p.launchInstance(ctx, bin, noSandbox)
	if err == nil || noSandbox || !errors.Is(err, errSandboxUnavailable) {
		return inst, err
	}

	p.mu.Lock()
	p.noSandbox = true
	p.mu.Unlock()
	return p.launchInstance(ctx, bin, true)
}

type spawnedChrome struct {
	inst *managedInstance
	mon  *stderrMonitor
}

func (p *Process) launchInstance(ctx context.Context, bin string, noSandbox bool) (*managedInstance, error) {
	if p.cfg.UserDataDir != "" {
		if err := os.MkdirAll(p.cfg.UserDataDir, 0o700); err != nil {
			return nil, fmt.Errorf("chrome: create user-data-dir %s: %w", p.cfg.UserDataDir, err)
		}
	}

	spawned, err := p.spawnChrome(bin, noSandbox)
	if err != nil {
		return nil, err
	}
	return p.finalizeChromeStart(ctx, spawned.inst, spawned.mon)
}

func (p *Process) spawnChrome(bin string, noSandbox bool) (spawnedChrome, error) {
	cmd := exec.Command(bin, p.buildChromeArgs(bin, noSandbox)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return spawnedChrome{}, fmt.Errorf("chrome: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return spawnedChrome{}, fmt.Errorf("chrome: start %s: %w", bin, err)
	}

	inst := &managedInstance{
		cmd:      cmd,
		pid:      cmd.Process.Pid,
		waitDone: make(chan struct{}),
	}
	mon := newStderrMonitor()
	go mon.drain(stderrPipe)
	go func() {
		inst.waitErr = cmd.Wait()
		close(inst.waitDone)
	}()
	return spawnedChrome{inst: inst, mon: mon}, nil
}

func (p *Process) finalizeChromeStart(ctx context.Context, inst *managedInstance, mon *stderrMonitor) (*managedInstance, error) {
	wsURL, err := waitForDevToolsWS(ctx, p.startTimeout(), inst, mon)
	if err != nil {
		terminateInstance(inst)
		<-mon.done
		if mon.failedSandbox() {
			return nil, fmt.Errorf("%w: %v", errSandboxUnavailable, err)
		}
		if summary := mon.summary(); summary != "" {
			return nil, fmt.Errorf("chrome: startup failed: %w (stderr: %s)", err, summary)
		}
		return nil, fmt.Errorf("chrome: startup failed: %w", err)
	}

	parsed, err := url.Parse(wsURL)
	if err != nil || parsed.Host == "" {
		terminateInstance(inst)
		return nil, fmt.Errorf("chrome: invalid devtools websocket url %q", wsURL)
	}
	inst.wsURL = wsURL
	inst.cdpAddr = parsed.Host
	return inst, nil
}

func (p *Process) buildChromeArgs(bin string, noSandbox bool) []string {
	width := cmp.Or(p.cfg.InitialWidth, defaultInitialWidth)
	height := cmp.Or(p.cfg.InitialHeight, defaultInitialHeight)
	port := extractDebugPort(p.cfg.CDPAddr)

	headlessFlag := "--headless=new"
	base := strings.ToLower(filepath.Base(bin))
	if strings.Contains(base, "headless-shell") || strings.Contains(base, "headless_shell") {
		headlessFlag = "--headless"
	}

	args := []string{
		headlessFlag,
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=" + port,
		fmt.Sprintf("--window-size=%d,%d", width, height),
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-default-apps",
		"--metrics-recording-only",
		"--mute-audio",
		"--disable-dev-shm-usage",
		"--password-store=basic",
		"--use-mock-keychain",
	}
	if noSandbox {
		args = append(args, "--no-sandbox")
	}
	if p.cfg.UserDataDir != "" {
		args = append(args, "--user-data-dir="+p.cfg.UserDataDir)
	}
	args = append(args, cmp.Or(p.cfg.InitialURL, aboutBlankURL))
	return args
}

func (p *Process) isClosing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closing
}

func (p *Process) waitRestartDelay() bool {
	delay := cmp.Or(p.cfg.RestartDelay, defaultRestartDelay)
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-p.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

func (p *Process) startTimeout() time.Duration {
	return cmp.Or(p.cfg.StartTimeout, defaultStartTimeout)
}

func waitForDevToolsWS(ctx context.Context, timeout time.Duration, inst *managedInstance, mon *stderrMonitor) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case wsURL := <-mon.wsCh:
		return wsURL, nil
	case <-inst.waitDone:
		if inst.waitErr == nil {
			return "", errors.New("browser exited before DevTools endpoint became ready")
		}
		return "", fmt.Errorf("browser exited before DevTools endpoint became ready: %w", inst.waitErr)
	case <-waitCtx.Done():
		return "", waitCtx.Err()
	}
}

func terminateInstance(inst *managedInstance) {
	if inst == nil || inst.pid <= 0 {
		return
	}
	select {
	case <-inst.waitDone:
		return
	default:
	}

	_ = syscall.Kill(-inst.pid, syscall.SIGTERM)

	timer := time.NewTimer(processStopGrace)
	defer timer.Stop()

	select {
	case <-inst.waitDone:
	case <-timer.C:
		_ = syscall.Kill(-inst.pid, syscall.SIGKILL)
		<-inst.waitDone
	}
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
