package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestCLIAttachLocalModeAndNoArgsUseLocalDaemon(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "zero args", args: []string{"termcast-browser", "--no-auto-install"}},
		{name: "attach without host", args: []string{"termcast-browser", "attach", "--no-auto-install"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
			t.Setenv("TERMCAST_CONFIG", "")
			t.Setenv("HOME", filepath.Join(root, "home"))
			t.Setenv("PATH", filepath.Join(root, "empty-bin"))
			t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))

			var stderr bytes.Buffer
			err := runWithIO(t.Context(), tc.args, appIO{stderr: &stderr})
			if err == nil {
				t.Fatalf("runWithIO(%v) error = nil, want local browser auto-install disabled error", tc.args)
			}
			if !strings.Contains(err.Error(), "no Chrome/Chromium") {
				t.Fatalf("runWithIO(%v) error = %q, want local browser check error", tc.args, err)
			}
		})
	}
}

func TestCLIAttachRejectsInvalidCodec(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	err := Run(t.Context(), []string{"termcast-browser", "attach", "--codec", "invalid"})
	if err == nil {
		t.Fatal("cli attach --codec invalid error = nil, want error")
	}
	if !strings.Contains(err.Error(), "unsupported codec") {
		t.Fatalf("cli attach --codec invalid error = %q, want unsupported codec", err.Error())
	}
}

func TestCLIAttachValidatesQualityFlag(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	err := Run(t.Context(), []string{"termcast-browser", "attach", "--quality", "bogus"})
	if err == nil {
		t.Fatal("cli attach --quality bogus error = nil, want error")
	}
	if !strings.Contains(err.Error(), "unsupported quality") {
		t.Fatalf("cli attach --quality bogus error = %q, want unsupported quality", err.Error())
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, q := range []string{"auto", "low", "balanced", "high"} {
		if err := Run(ctx, []string{"termcast-browser", "attach", "--quality", q}); err != nil {
			t.Fatalf("Run(--quality %q) with canceled ctx error = %v, want nil", q, err)
		}
	}
}

func TestCLIAttachRemoteFlagsAcceptAutoUpgradeAndRemoteVersion(t *testing.T) {
	remoteHome := t.TempDir()
	shimPath := filepath.Join(t.TempDir(), "ssh-shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
shift
export HOME=%q
export PATH="/usr/bin:/bin"
exec /bin/sh -c "exec $*"
`, remoteHome)
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(ssh-shim) error = %v", err)
	}

	var stderr bytes.Buffer
	err := runWithIO(t.Context(), []string{
		"termcast-browser", "attach",
		"--ssh-bin", shimPath,
		"--no-auto-install",
		"--auto-upgrade",
		"--remote-version", "v0.2.0",
		"devbox",
	}, appIO{stderr: &stderr})
	if err == nil {
		t.Fatal("cli attach with missing remote binary and --no-auto-install error = nil, want error")
	}
	if !strings.Contains(err.Error(), "--no-auto-install") {
		t.Fatalf("cli attach error = %q, want --no-auto-install", err.Error())
	}
}

func TestCLIAttachValidatesDPRFlag(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, bad := range []string{"0", "-1", "nope"} {
		err := Run(t.Context(), []string{"termcast-browser", "attach", "--dpr", bad})
		if err == nil {
			t.Fatalf("cli attach --dpr %q error = nil, want error", bad)
		}
		if !strings.Contains(err.Error(), "invalid dpr") {
			t.Fatalf("cli attach --dpr %q error = %q, want invalid dpr", bad, err.Error())
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, args := range [][]string{
		{"termcast-browser", "--dpr", "2"},
		{"termcast-browser", "attach", "--dpr", "auto"},
	} {
		if err := Run(ctx, args); err != nil {
			t.Fatalf("Run(%v) with canceled ctx error = %v, want nil", args, err)
		}
	}
}

func TestCLIAttachLocalLoadsConfigAndHonorsPrecedence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "local-cfg.sock")
	helloCh := startHandshakeCaptureDaemon(t, ctx, sockPath)

	t.Run("root command loads XDG_CONFIG_HOME config", func(t *testing.T) {
		xdgCfg := filepath.Join(t.TempDir(), "xdg-cfg")
		t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		t.Setenv("TERMCAST_CONFIG", "")
		cfgPath := filepath.Join(xdgCfg, "termcast-browser", "config.json")
		saveTestConfig(t, cfgPath, config.ViewerConfig{
			Version: 1, DPR: "2", Codec: "vp8", Quality: "high", QUIC: false, GraphicsMode: "inline",
		})

		hello, stderr := runAttachOverPTYUntilHello(t, ctx, []string{"termcast-browser", "--socket", sockPath}, helloCh)
		if stderr != "" {
			t.Fatalf("unexpected stderr warnings: %q", stderr)
		}
		if hello.Viewport.DeviceScaleFactor != 2 {
			t.Fatalf("ClientHello DPR = %v, want 2", hello.Viewport.DeviceScaleFactor)
		}
		if len(hello.Codecs) == 0 || hello.Codecs[0] != "vp8" {
			t.Fatalf("ClientHello Codecs = %v, want primary vp8", hello.Codecs)
		}
	})

	t.Run("TERMCAST_CONFIG overrides XDG_CONFIG_HOME and --config overrides TERMCAST_CONFIG", func(t *testing.T) {
		xdgCfg := filepath.Join(t.TempDir(), "xdg-cfg")
		envCfg := filepath.Join(t.TempDir(), "env-config.json")
		flagCfg := filepath.Join(t.TempDir(), "flag-config.json")

		saveTestConfig(t, filepath.Join(xdgCfg, "termcast-browser", "config.json"), config.ViewerConfig{
			Version: 1, DPR: "2", Codec: "auto", Quality: "balanced", QUIC: true, GraphicsMode: "auto",
		})
		saveTestConfig(t, envCfg, config.ViewerConfig{
			Version: 1, DPR: "3", Codec: "auto", Quality: "balanced", QUIC: true, GraphicsMode: "auto",
		})
		saveTestConfig(t, flagCfg, config.ViewerConfig{
			Version: 1, DPR: "1.5", Codec: "auto", Quality: "balanced", QUIC: true, GraphicsMode: "auto",
		})

		t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		t.Setenv("TERMCAST_CONFIG", envCfg)

		helloEnv, _ := runAttachOverPTYUntilHello(t, ctx, []string{"termcast-browser", "attach", "--socket", sockPath}, helloCh)
		if helloEnv.Viewport.DeviceScaleFactor != 3 {
			t.Fatalf("TERMCAST_CONFIG DPR = %v, want 3", helloEnv.Viewport.DeviceScaleFactor)
		}

		helloFlag, _ := runAttachOverPTYUntilHello(t, ctx, []string{
			"termcast-browser", "attach", "--socket", sockPath, "--config", flagCfg,
		}, helloCh)
		if helloFlag.Viewport.DeviceScaleFactor != 1.5 {
			t.Fatalf("--config DPR = %v, want 1.5", helloFlag.Viewport.DeviceScaleFactor)
		}
	})

	t.Run("explicit --dpr and --codec override saved config", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		saveTestConfig(t, cfgPath, config.ViewerConfig{
			Version: 1, DPR: "2", Codec: "vp8", Quality: "balanced", QUIC: true, GraphicsMode: "auto",
		})

		hello, _ := runAttachOverPTYUntilHello(t, ctx, []string{
			"termcast-browser", "attach", "--socket", sockPath, "--config", cfgPath, "--dpr", "3", "--codec", "raw",
		}, helloCh)
		if hello.Viewport.DeviceScaleFactor != 3 {
			t.Fatalf("CLI override DPR = %v, want 3", hello.Viewport.DeviceScaleFactor)
		}
		if len(hello.Codecs) == 0 || hello.Codecs[0] != "raw" {
			t.Fatalf("CLI override Codecs = %v, want primary raw", hello.Codecs)
		}

		helloAuto, _ := runAttachOverPTYUntilHello(t, ctx, []string{
			"termcast-browser", "attach", "--socket", sockPath, "--config", cfgPath, "--dpr", "auto", "--codec", "auto",
		}, helloCh)
		if helloAuto.Viewport.DeviceScaleFactor != 1 {
			t.Fatalf("CLI --dpr auto override = %v, want inferred 1", helloAuto.Viewport.DeviceScaleFactor)
		}
		if len(helloAuto.Codecs) == 0 || helloAuto.Codecs[0] != "raw" {
			t.Fatalf("CLI --codec auto override Codecs = %v, want local default raw", helloAuto.Codecs)
		}
	})

	t.Run("malformed config warns non-fatally and falls back to defaults", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "broken.json")
		if err := os.WriteFile(cfgPath, []byte("{malformed"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		hello, stderr := runAttachOverPTYUntilHello(t, ctx, []string{
			"termcast-browser", "attach", "--socket", sockPath, "--config", cfgPath,
		}, helloCh)
		if !strings.Contains(stderr, "warning:") {
			t.Fatalf("stderr = %q, want non-fatal config warning", stderr)
		}
		if hello.Viewport.DeviceScaleFactor != 1 {
			t.Fatalf("fallback DPR = %v, want inferred 1", hello.Viewport.DeviceScaleFactor)
		}
		if len(hello.Codecs) == 0 || hello.Codecs[0] != "raw" {
			t.Fatalf("fallback Codecs = %v, want local default raw", hello.Codecs)
		}
	})
}

func TestCLIAttachLocalGraphicsModeFromConfigApplies(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "gfx-cfg.sock")
	startRawFrameDaemon(t, ctx, sockPath)

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	saveTestConfig(t, cfgPath, config.ViewerConfig{
		Version: 1, DPR: "auto", Codec: "raw", Quality: "balanced", QUIC: true, GraphicsMode: "inline",
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close(); _ = outW.Close(); _ = outR.Close() })

	runCtx, runCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	var stderr bytes.Buffer
	go func() {
		done <- runWithIO(runCtx, []string{
			"termcast-browser", "attach", "--socket", sockPath, "--config", cfgPath,
		}, appIO{stdin: inR, stdout: outW, stderr: &stderr})
	}()

	foundTransfer := make(chan string, 1)
	go func() {
		var pending bytes.Buffer
		tmp := make([]byte, 4096)
		for {
			n, err := outR.Read(tmp)
			if n > 0 {
				pending.Write(tmp[:n])
				if medium := inspectKittyOutputAndAnswerProbe(&pending, inW); medium != "" {
					select {
					case foundTransfer <- medium:
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	select {
	case medium := <-foundTransfer:
		if medium != "d" {
			t.Fatalf("expected graphics_mode=inline (t=d) from config, got transfer medium t=%q", medium)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for inline Kitty frame")
	}

	runCancel()
	if err := <-done; err != nil {
		t.Fatalf("runWithIO() shutdown error = %v", err)
	}
}

func TestCLIAttachCLIOverrideDoesNotLeakIntoSavedConfigOnOtherSettingChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockDir, err := os.MkdirTemp("", "tb-cli-*")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")
	startRawFrameDaemon(t, ctx, sockPath)

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	saveTestConfig(t, cfgPath, config.ViewerConfig{
		Version:      config.CurrentVersion,
		DPR:          "2",
		Codec:        "vp8",
		Quality:      "balanced",
		QUIC:         true,
		GraphicsMode: "auto",
	})

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBytesBuffer{}

	// Respond to Kitty probe immediately so Probe doesn't wait on timeout.
	go func() {
		_, _ = io.WriteString(inW, "\x1b_Gi=31;ENOENT\x1b\\\x1b_Gi=32;ENOENT\x1b\\")
	}()

	runCtx, runCancel := context.WithCancel(ctx)
	t.Cleanup(runCancel)
	done := make(chan error, 1)
	var stderr bytes.Buffer
	go func() {
		done <- runWithIO(runCtx, []string{
			"termcast-browser", "attach",
			"--socket", sockPath,
			"--config", cfgPath,
			"--dpr", "1",
			"--codec", "raw",
		}, appIO{stdin: inR, stdout: out, stderr: &stderr})
	}()

	waitForBufferAfter(t, bufferExpect{buf: out, wants: []string{"\x1b_Ga=T,"}})

	// Open Settings Modal: runtime displays one-off CLI overrides (dpr=1, codec=raw).
	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForBufferAfter(t, bufferExpect{buf: out, offset: openOff, wants: []string{"‹ 1 ›", "‹ raw ›", "‹ balanced ›"}})

	// Navigate to Video Quality (jj) and change balanced -> high: must NOT leak dpr=1 or codec=raw to disk.
	qOff := out.Len()
	_, _ = io.WriteString(inW, "jj\x1b[C")
	waitForBufferAfter(t, bufferExpect{buf: out, offset: qOff, wants: []string{"‹ high ›", "Saved"}})
	got, warnings := config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load() warnings = %v", warnings)
	}
	if got.Quality != "high" || got.DPR != "2" || got.Codec != "vp8" || !got.QUIC {
		t.Fatalf("config after quality change = %+v, want quality=high dpr=2 codec=vp8 quic=true", got)
	}

	// Navigate to QUIC Acceleration (jjj) and toggle off: must still preserve saved dpr=2 and codec=vp8.
	quicOff := out.Len()
	_, _ = io.WriteString(inW, "jjj\r")
	waitForBufferAfter(t, bufferExpect{buf: out, offset: quicOff, wants: []string{"[ off ]", "Saved"}})
	got, warnings = config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load() warnings = %v", warnings)
	}
	if got.QUIC || got.Quality != "high" || got.DPR != "2" || got.Codec != "vp8" {
		t.Fatalf("config after QUIC toggle = %+v, want quic=false quality=high dpr=2 codec=vp8", got)
	}

	// Navigate up to DPR (kkkk) and explicitly change 1 -> 1.5: explicit edit persists while codec=vp8 stays preserved.
	dprOff := out.Len()
	_, _ = io.WriteString(inW, "kkkk\x1b[C")
	waitForBufferAfter(t, bufferExpect{buf: out, offset: dprOff, wants: []string{"‹ 1.5 ›", "Saved"}})
	got, warnings = config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load() warnings = %v", warnings)
	}
	if got.DPR != "1.5" || got.Codec != "vp8" || got.Quality != "high" || got.QUIC {
		t.Fatalf("config after explicit DPR edit = %+v, want dpr=1.5 codec=vp8 quality=high quic=false", got)
	}

	runCancel()
	if err := <-done; err != nil {
		t.Fatalf("runWithIO() shutdown error = %v", err)
	}
}

type syncBytesBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBytesBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBytesBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBytesBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type bufferExpect struct {
	buf    *syncBytesBuffer
	offset int
	wants  []string
}

func waitForBufferAfter(t *testing.T, exp bufferExpect) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := exp.buf.String()
		if len(s) >= exp.offset {
			tail := s[exp.offset:]
			all := true
			for _, w := range exp.wants {
				if !strings.Contains(tail, w) {
					all = false
					break
				}
			}
			if all {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %v after offset %d", exp.wants, exp.offset)
}

func TestCLIAttachRemoteLoadsConfigQUICCodecAndCLIOverrides(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	binPath := buildCLITestBinary(t, ctx, dir)
	shimPath := writeCLILocalSSHShim(t, dir)
	sockPath := filepath.Join(dir, "remote-cfg.sock")
	helloCh := startHandshakeCaptureDaemon(t, ctx, sockPath)

	cfgPath := filepath.Join(dir, "config.json")
	saveTestConfig(t, cfgPath, config.ViewerConfig{
		Version: 1, DPR: "2", Codec: "raw", Quality: "low", QUIC: false, GraphicsMode: "inline",
	})

	hello, stderr := runAttachOverPTYUntilHello(t, ctx, []string{
		"termcast-browser", "attach",
		"--ssh-bin", shimPath,
		"--remote-bin", binPath,
		"--socket", sockPath,
		"--config", cfgPath,
		"--no-auto-install",
		"devbox",
	}, helloCh)
	if strings.Contains(stderr, "warning:") {
		t.Fatalf("unexpected config warning: %q", stderr)
	}
	if hello.QUIC {
		t.Fatalf("remote ClientHello.QUIC = true, want false from config")
	}
	if hello.Viewport.DeviceScaleFactor != 2 {
		t.Fatalf("remote ClientHello DPR = %v, want 2 from config", hello.Viewport.DeviceScaleFactor)
	}
	if len(hello.Codecs) == 0 || hello.Codecs[0] != "raw" {
		t.Fatalf("remote ClientHello Codecs = %v, want primary raw from config", hello.Codecs)
	}

	saveTestConfig(t, cfgPath, config.ViewerConfig{
		Version: 1, DPR: "2", Codec: "vp8", Quality: "balanced", QUIC: true, GraphicsMode: "auto",
	})
	helloOverride, _ := runAttachOverPTYUntilHello(t, ctx, []string{
		"termcast-browser", "attach",
		"--ssh-bin", shimPath,
		"--remote-bin", binPath,
		"--socket", sockPath,
		"--config", cfgPath,
		"--no-auto-install",
		"--dpr", "1.5",
		"--codec", "raw",
		"devbox",
	}, helloCh)
	if !helloOverride.QUIC {
		t.Fatalf("remote override ClientHello.QUIC = false, want true from config")
	}
	if helloOverride.Viewport.DeviceScaleFactor != 1.5 {
		t.Fatalf("remote override DPR = %v, want 1.5 from CLI flag", helloOverride.Viewport.DeviceScaleFactor)
	}
	if len(helloOverride.Codecs) == 0 || helloOverride.Codecs[0] != "raw" {
		t.Fatalf("remote override Codecs = %v, want primary raw from CLI flag", helloOverride.Codecs)
	}
}

func saveTestConfig(t *testing.T, path string, cfg config.ViewerConfig) {
	t.Helper()
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("config.Save(%s) error = %v", path, err)
	}
}

func startHandshakeCaptureDaemon(t *testing.T, ctx context.Context, sockPath string) <-chan protocol.ClientHello {
	t.Helper()
	helloCh := make(chan protocol.ClientHello, 8)
	ipc := serve.NewIPCServer(sockPath)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- ipc.Serve(runCtx, func(connCtx context.Context, conn net.Conn) {
			defer conn.Close()
			res, err := transport.ServerHandshake(connCtx, conn, func(_ protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecRaw)}
			})
			if err != nil {
				return
			}
			helloCh <- res.Client
			<-connCtx.Done()
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-ipc.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handshake capture IPC server")
	}
	return helloCh
}

func startRawFrameDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			enc, err := media.NewEncoder(media.EncoderConfig{Codec: media.CodecRaw})
			if err != nil {
				return err
			}
			defer enc.Close()

			rgba := make([]byte, 32*32*4)
			for i := 0; i < len(rgba); i += 4 {
				rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = 10, 40, 220, 255
			}
			pkt, err := enc.Encode(&media.Frame{
				Width: 32, Height: 32, Stride: 32 * 4, Format: media.PixelFormatRGBA,
				Data: rgba, Timestamp: 16 * time.Millisecond,
			})
			if err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
			}); err != nil {
				return err
			}
			<-sessCtx.Done()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-daemon.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for raw frame daemon")
	}
}

func runAttachOverPTYUntilHello(t *testing.T, ctx context.Context, args []string, helloCh <-chan protocol.ClientHello) (protocol.ClientHello, string) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()

	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: 30, Cols: 100, X: 1000, Y: 600}); err != nil {
		t.Fatalf("pty.Setsize() error = %v", err)
	}
	go answerKittyProbesOnPTY(ptmx)

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runWithIO(runCtx, args, appIO{stdin: tty, stdout: tty, stderr: &stderr})
	}()

	var hello protocol.ClientHello
	select {
	case hello = <-helloCh:
	case err := <-done:
		t.Fatalf("runWithIO(%v) exited before handshake: err=%v stderr=%q", args, err, stderr.String())
	case <-time.After(5 * time.Second):
		_ = ptmx.Close()
		t.Fatalf("timed out waiting for ClientHello for %v (stderr=%q)", args, stderr.String())
	}

	runCancel()
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(500 * time.Millisecond):
		_ = ptmx.Close()
		runErr = <-done
	}
	if runErr != nil {
		t.Fatalf("runWithIO(%v) shutdown error = %v", args, runErr)
	}
	return hello, stderr.String()
}

func answerKittyProbesOnPTY(ptmx io.ReadWriter) {
	var pending bytes.Buffer
	tmp := make([]byte, 4096)
	for {
		n, err := ptmx.Read(tmp)
		if n > 0 {
			pending.Write(tmp[:n])
			for {
				_, after, ok := strings.Cut(pending.String(), "\x1b_G")
				if !ok {
					if pending.Len() > 64 {
						keep := pending.Bytes()[pending.Len()-8:]
						pending.Reset()
						pending.Write(keep)
					}
					break
				}
				body, tail, ok := strings.Cut(after, "\x1b\\")
				if !ok {
					break
				}
				pending.Reset()
				pending.WriteString(tail)
				ctrl, _, _ := strings.Cut(body, ";")
				var action, id string
				for kv := range strings.SplitSeq(ctrl, ",") {
					k, v, found := strings.Cut(kv, "=")
					if !found {
						continue
					}
					switch k {
					case "a":
						action = v
					case "i":
						id = v
					}
				}
				if action == "q" && id != "" {
					_, _ = io.WriteString(ptmx, "\x1b_Gi="+id+";OK\x1b\\")
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func inspectKittyOutputAndAnswerProbe(buf *bytes.Buffer, in io.Writer) string {
	for {
		_, after, ok := strings.Cut(buf.String(), "\x1b_G")
		if !ok {
			return ""
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			return ""
		}
		buf.Reset()
		buf.WriteString(tail)

		ctrl, _, _ := strings.Cut(body, ";")
		var action, medium, id string
		for kv := range strings.SplitSeq(ctrl, ",") {
			k, v, found := strings.Cut(kv, "=")
			if !found {
				continue
			}
			switch k {
			case "a":
				action = v
			case "t":
				medium = v
			case "i":
				id = v
			}
		}
		if action == "q" && medium == "s" && id != "" {
			_, _ = io.WriteString(in, "\x1b_Gi="+id+";OK\x1b\\")
			continue
		}
		if action == "T" && medium != "" {
			return medium
		}
	}
}

func buildCLITestBinary(t *testing.T, ctx context.Context, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "termcast-browser")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build termcast-browser error = %v\n%s", err, string(out))
	}
	return binPath
}

func writeCLILocalSSHShim(t *testing.T, dir string) string {
	t.Helper()
	shimPath := filepath.Join(dir, "ssh-shim.sh")
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
shift
exec /bin/sh -c "exec $*"
`
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(ssh-shim) error = %v", err)
	}
	return shimPath
}
