package chrome

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
	devtoolsListeningKey = "DevTools listening on "

	// Primary virtual display stays 1x for Agent Space and standard viewports;
	// secondary display at x=2560 provides a native 2x Retina backing surface
	// for HiDPI User Space screencast frames without altering Agent DPR.
	headlessPrimaryScreenW = 2560
	headlessScreenInfoFlag = "--screen-info={2560x1440}{3840x2160 devicePixelRatio=2.0}"
)

var ErrLaunchFailed = errors.New("chrome: launch failed")

type ProcessConfig struct {
	Binary         string
	CDPAddr        string
	ExternalCDPURL string
	UserDataDir    string
	InitialURL     string
	InitialWidth   int
	InitialHeight  int
	RestartDelay   time.Duration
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
	starting      bool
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

func (p *Process) Start(ctx context.Context) error {
	already, err := p.claimStart()
	if err != nil || already {
		return err
	}
	if p.cfg.ExternalCDPURL != "" {
		err = p.startExternal(ctx)
	} else {
		err = p.startManaged(ctx)
	}
	if err != nil {
		p.mu.Lock()
		p.starting = false
		p.mu.Unlock()
	}
	return err
}

func (p *Process) claimStart() (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false, context.Canceled
	}
	if p.started {
		return true, nil
	}
	if p.starting {
		return false, errors.New("chrome: start already in progress")
	}
	p.starting = true
	return false, nil
}

func (p *Process) Endpoint() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cmp.Or(p.wsURL, p.cdpAddr, p.cfg.CDPAddr)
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
	p.starting = false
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
			return fmt.Errorf("%w: %w", ErrLaunchFailed, err)
		}
		bin = discovered
	}

	inst, err := p.launchWithSandboxFallback(ctx, bin)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLaunchFailed, err)
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		terminateInstance(inst)
		return context.Canceled
	}
	p.started = true
	p.starting = false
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

	startCtx, cancel := context.WithTimeout(context.Background(), defaultStartTimeout)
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
	wsURL, err := waitForDevToolsWS(ctx, defaultStartTimeout, inst, mon)
	if err != nil {
		terminateInstance(inst)
		<-mon.done
		if mon.failedSandbox() {
			return nil, fmt.Errorf("%w: %w", errSandboxUnavailable, err)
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
	if headlessFlag == "--headless=new" {
		args = append(args, headlessScreenInfoFlag)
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
