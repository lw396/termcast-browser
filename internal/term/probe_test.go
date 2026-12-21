package term_test

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestRendererProbeSelectsSHMAndPreservesInterleavedInput(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}
	p := newProbePipes(t)

	var probedSHMPath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		path, err := respondSHMProbeWithEarlyInput(p.outR, p.inW)
		probedSHMPath = path
		doneResponder <- err
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("virtual terminal responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeSHM || r.Mode() != term.GraphicsModeSHM {
		t.Fatalf("Probe mode = %q (renderer %q), want %q", res.Mode, r.Mode(), term.GraphicsModeSHM)
	}
	gotBuf := make([]byte, len("hi\x1b[A!"))
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "hi\x1b[A!" {
		t.Fatalf("Input read = (%q, %v), want %q", string(gotBuf), err, "hi\x1b[A!")
	}
	if _, err := os.Stat(probedSHMPath); !os.IsNotExist(err) {
		t.Fatalf("probe shm %s not cleaned up after Probe(), err = %v", probedSHMPath, err)
	}
}

type probePipes struct {
	inR  io.Reader
	inW  io.Writer
	outR io.Reader
	outW io.Writer
}

func newProbePipes(t *testing.T) probePipes {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})
	return probePipes{inR: inR, inW: inW, outR: outR, outW: outW}
}

func respondSHMProbeWithEarlyInput(outR io.Reader, inW io.Writer) (string, error) {
	chunk, err := readSingleKittyAPC(outR)
	if err != nil {
		return "", err
	}
	if chunk.params["a"] != "q" || chunk.params["t"] != "s" {
		return "", io.ErrUnexpectedEOF
	}
	nameBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
	if err != nil {
		return "", err
	}
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(string(nameBytes), "/"))
	if data, err := os.ReadFile(shmPath); err != nil || len(data) != 4 {
		return shmPath, os.ErrNotExist
	}
	_, _ = inW.Write([]byte("hi\x1b[A\x1b_Gi=" + chunk.params["i"] + ";"))
	_, _ = inW.Write([]byte("OK\x1b\\!"))
	return shmPath, nil
}

func TestRendererProbeFallsBackFromSHMToFile(t *testing.T) {
	p := newProbePipes(t)

	var probedFilePath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		path, err := respondSHMFailThenFileOK(p.outR, p.inW)
		probedFilePath = path
		doneResponder <- err
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("virtual terminal responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeFile || r.Mode() != term.GraphicsModeFile {
		t.Fatalf("Probe mode = %q, want %q", res.Mode, term.GraphicsModeFile)
	}
	if _, err := os.Stat(probedFilePath); !os.IsNotExist(err) {
		t.Fatalf("probe temp file %s not cleaned up after Probe(), err = %v", probedFilePath, err)
	}
}

func respondSHMFailThenFileOK(outR io.Reader, inW io.Writer) (string, error) {
	for range 2 {
		chunk, err := readSingleKittyAPC(outR)
		if err != nil {
			return "", err
		}
		if chunk.params["t"] == "s" {
			_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\"))
			continue
		}
		if chunk.params["t"] == "f" {
			pathBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
			if err != nil {
				return "", err
			}
			p := string(pathBytes)
			if data, err := os.ReadFile(p); err != nil || len(data) != 4 {
				return p, os.ErrNotExist
			}
			_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";OK\x1b\\"))
			return p, nil
		}
	}
	return "", io.ErrUnexpectedEOF
}

func TestRendererProbeFallsBackToInlineAndKeepsEarlyInputOnTimeout(t *testing.T) {
	t.Run("explicit errors", testProbeExplicitErrorsFallback)
	t.Run("timeout preserves typed keys", testProbeTimeoutPreservesTypedKeys)
	t.Run("nil reader", testProbeNilReaderFallback)
	t.Run("pipe timeout continuation preserves subsequent writes", testProbePipeTimeoutContinuation)
}

func testProbeExplicitErrorsFallback(t *testing.T) {
	p := newProbePipes(t)
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		for range 2 {
			chunk, err := readSingleKittyAPC(p.outR)
			if err != nil {
				doneResponder <- err
				return
			}
			if _, err := p.inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\")); err != nil {
				doneResponder <- err
				return
			}
		}
		doneResponder <- nil
	}()
	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(500 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	start := time.Now()
	res, err := r.Probe(t.Context(), p.inR)
	elapsed := time.Since(start)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe() = (%q, %v), want inline", res.Mode, err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("responder error = %v", respErr)
	}
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("Probe() took %v on explicit ENOSYS replies, likely timed out instead of handling errors", elapsed)
	}
}

func testProbeTimeoutPreservesTypedKeys(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer inR.Close()
	defer inW.Close()
	if _, err := inW.Write([]byte("q\x1b")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetProbeTimeout(35 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })
	res, err := r.Probe(t.Context(), inR)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe() = (%q, %v), want inline", res.Mode, err)
	}
	gotBuf := make([]byte, 2)
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "q\x1b" {
		t.Fatalf("Input read = (%q, %v), want q\\x1b", string(gotBuf), err)
	}
}

func testProbeNilReaderFallback(t *testing.T) {
	var out bytes.Buffer
	res, err := term.NewRenderer(&out).Probe(t.Context(), nil)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe(nil) = (%q, %v), want inline", res.Mode, err)
	}
}

func testProbePipeTimeoutContinuation(t *testing.T) {
	inR, inW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetProbeTimeout(25 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), inR)
	if err != nil || res.Mode != term.GraphicsModeInline || res.Input == nil {
		t.Fatalf("Probe() = (%+v, %v), want inline with continuation reader", res, err)
	}
	go func() {
		_, _ = io.WriteString(inW, "hello-world")
		_ = inW.Close()
	}()
	got, err := io.ReadAll(res.Input)
	if err != nil || string(got) != "hello-world" {
		t.Fatalf("continuation read = (%q, %v), want hello-world", string(got), err)
	}
}

func readSingleKittyAPC(r io.Reader) (kittyChunk, error) {
	var buf bytes.Buffer
	tmp := make([]byte, 256)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			s := buf.String()
			if _, after, ok := strings.Cut(s, "\x1b_G"); ok {
				if body, _, ok := strings.Cut(after, "\x1b\\"); ok {
					ctrl, payload, _ := strings.Cut(body, ";")
					params := make(map[string]string)
					for kv := range strings.SplitSeq(ctrl, ",") {
						if k, v, ok := strings.Cut(kv, "="); ok {
							params[k] = v
						}
					}
					return kittyChunk{params: params, payload: payload}, nil
				}
			}
		}
		if err != nil {
			return kittyChunk{}, err
		}
	}
}

func TestRendererProbeParsesOSC10AndOSC11Colors(t *testing.T) {
	p := newProbePipes(t)

	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		chunk, err := readSingleKittyAPC(p.outR)
		if err != nil {
			doneResponder <- err
			return
		}
		_, _ = p.inW.Write([]byte("a\x1b]10;rgb:2020/2121/"))
		_, _ = p.inW.Write([]byte("2424\x1b\\\x1b]11;rgb:f7f7/f8f8/fafa\x07\x1b_Gi=" + chunk.params["i"] + ";OK\x1b\\b"))
		doneResponder <- nil
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("responder error = %v", respErr)
	}
	wantFG := term.RGB{R: 0x20, G: 0x21, B: 0x24}
	wantBG := term.RGB{R: 0xf7, G: 0xf8, B: 0xfa}
	if !res.Colors.HasFG || res.Colors.FG != wantFG {
		t.Fatalf("Colors.FG = (%+v, %v), want (%+v, true)", res.Colors.FG, res.Colors.HasFG, wantFG)
	}
	if !res.Colors.HasBG || res.Colors.BG != wantBG {
		t.Fatalf("Colors.BG = (%+v, %v), want (%+v, true)", res.Colors.BG, res.Colors.HasBG, wantBG)
	}
	gotBuf := make([]byte, 2)
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "ab" {
		t.Fatalf("Input read = (%q, %v), want %q", string(gotBuf), err, "ab")
	}
}
