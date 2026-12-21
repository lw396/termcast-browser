package term

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type GraphicsMode string

const (
	GraphicsModeInline GraphicsMode = "inline"
	GraphicsModeFile   GraphicsMode = "file"
	GraphicsModeSHM    GraphicsMode = "shm"
)

const (
	syncOutputBegin      = "\x1b[?2026h"
	syncOutputEnd        = "\x1b[?2026l"
	kittyAPCPrefix       = "\x1b_G"
	kittyAPCSuffix       = "\x1b\\"
	kittyClearAll        = "\x1b_Ga=d,d=a,q=2\x1b\\"
	kittyChunkLimit      = 4096
	defaultTempFileSlots = 4
	defaultSHMSlots      = 4
)

var ErrSHMUnsupported = errors.New("term: POSIX shared memory requires /dev/shm (Linux) when built with CGO_ENABLED=0")

type frameSpec struct {
	imageID int
	width   int
	height  int
	rgba    []byte
}

type Renderer struct {
	mu            sync.Mutex
	out           io.Writer
	mode          GraphicsMode
	probeTimeout  time.Duration
	originRow     int
	originCol     int
	canvasCols    int
	canvasRows    int
	cursorRestore func() string
	activeImageID int
	nextImageID   int
	shmPool       *SHMPool
	tempDir       string
	tempFiles     [defaultTempFileSlots]string
	tempCursor    int
	tempSeq       uint64
	rgbBuf        []byte
	zlibBuf       bytes.Buffer
	zlibWriter    *zlib.Writer
	b64Buf        []byte
	frameBuf      bytes.Buffer
	closed        bool
}

func NewRenderer(out io.Writer) *Renderer {
	return &Renderer{
		out:          out,
		mode:         GraphicsModeInline,
		probeTimeout: defaultProbeTimeout,
		originRow:    1,
		originCol:    1,
		nextImageID:  1,
	}
}

func (r *Renderer) Mode() GraphicsMode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mode
}

func (r *Renderer) SetMode(mode GraphicsMode) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch mode {
	case GraphicsModeSHM, GraphicsModeFile, GraphicsModeInline:
		r.mode = mode
	default:
		r.mode = GraphicsModeInline
	}
}

func (r *Renderer) SetOrigin(row, col int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.originRow = max(1, row)
	r.originCol = max(1, col)
}

func (r *Renderer) SetCanvasCells(cols, rows int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cols <= 0 || rows <= 0 {
		r.canvasCols = 0
		r.canvasRows = 0
		return
	}
	r.canvasCols = cols
	r.canvasRows = rows
}

func (r *Renderer) SetCursorRestore(fn func() string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cursorRestore = fn
}

func (r *Renderer) SetProbeTimeout(timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probeTimeout = timeout
}

func (r *Renderer) RenderRGBA(width, height int, rgba []byte) error {
	if r.out == nil {
		return errors.New("term: renderer output is nil")
	}
	if width <= 0 || height <= 0 {
		return fmt.Errorf("term: invalid image dimensions %dx%d", width, height)
	}
	expected := width * height * 4
	if len(rgba) != expected {
		return fmt.Errorf("term: rgba length %d does not match %dx%d (%d)", len(rgba), width, height, expected)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errors.New("term: renderer is closed")
	}

	frame := frameSpec{
		imageID: r.nextImageID,
		width:   width,
		height:  height,
		rgba:    rgba,
	}
	prevID := r.activeImageID

	r.frameBuf.Reset()
	r.frameBuf.WriteString(syncOutputBegin)
	fmt.Fprintf(&r.frameBuf, "\x1b[%d;%dH", r.originRow, r.originCol)
	if err := r.encodeFrameLocked(frame); err != nil {
		return err
	}
	if prevID != 0 {
		writeKittyDeleteID(&r.frameBuf, prevID)
	}
	if r.cursorRestore != nil {
		r.frameBuf.WriteString(r.cursorRestore())
	}
	r.frameBuf.WriteString(syncOutputEnd)

	if _, err := r.out.Write(r.frameBuf.Bytes()); err != nil {
		return err
	}
	r.activeImageID = frame.imageID
	r.nextImageID = alternateImageID(frame.imageID)
	return nil
}

func (r *Renderer) Clear() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || r.out == nil {
		return nil
	}
	activeID := r.activeImageID
	r.activeImageID = 0

	var buf bytes.Buffer
	buf.WriteString(syncOutputBegin)
	if activeID != 0 {
		writeKittyDeleteID(&buf, activeID)
	} else {
		buf.WriteString(kittyClearAll)
	}
	buf.WriteString(syncOutputEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

func (r *Renderer) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	activeID := r.activeImageID
	r.activeImageID = 0
	pool := r.shmPool
	r.shmPool = nil
	tempDir := r.tempDir
	r.tempDir = ""
	out := r.out
	r.mu.Unlock()

	var errs []error
	if activeID != 0 && out != nil {
		var buf bytes.Buffer
		buf.WriteString(syncOutputBegin)
		writeKittyDeleteID(&buf, activeID)
		buf.WriteString(syncOutputEnd)
		if _, err := out.Write(buf.Bytes()); err != nil {
			errs = append(errs, err)
		}
	}
	if pool != nil {
		if err := pool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if tempDir != "" {
		if err := os.RemoveAll(tempDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Renderer) encodeFrameLocked(frame frameSpec) error {
	if r.mode == GraphicsModeSHM {
		if err := r.writeSHMFrameLocked(frame); err == nil {
			return nil
		}
		r.mode = GraphicsModeFile
	}
	if r.mode == GraphicsModeFile {
		if err := r.writeFileFrameLocked(frame); err == nil {
			return nil
		}
		r.mode = GraphicsModeInline
	}
	return r.writeInlineFrameLocked(frame)
}

func (r *Renderer) writeSHMFrameLocked(frame frameSpec) error {
	if r.shmPool == nil {
		pool, err := NewSHMPool(defaultSHMSlots, len(frame.rgba))
		if err != nil {
			return err
		}
		r.shmPool = pool
	}
	shmName, err := r.shmPool.WriteFrame(frame.rgba)
	if err != nil {
		return err
	}
	encodedName := base64.StdEncoding.EncodeToString([]byte(shmName))
	fmt.Fprintf(
		&r.frameBuf,
		"%sa=T,f=32,s=%d,v=%d%s,t=s,i=%d,p=1,C=1,q=2;%s%s",
		kittyAPCPrefix, frame.width, frame.height, r.placementCellsParamLocked(), frame.imageID, encodedName, kittyAPCSuffix,
	)
	return nil
}

func (r *Renderer) writeFileFrameLocked(frame frameSpec) error {
	if r.tempDir == "" {
		dir, err := os.MkdirTemp("", "termcast-kitty-*")
		if err != nil {
			return err
		}
		r.tempDir = dir
	}

	r.tempSeq++
	filePath := filepath.Join(r.tempDir, fmt.Sprintf("frame-%d.rgba", r.tempSeq))
	if err := os.WriteFile(filePath, frame.rgba, 0o600); err != nil {
		return err
	}

	slot := r.tempCursor
	r.tempCursor = (r.tempCursor + 1) % len(r.tempFiles)
	if oldPath := r.tempFiles[slot]; oldPath != "" {
		_ = os.Remove(oldPath)
	}
	r.tempFiles[slot] = filePath

	encodedPath := base64.StdEncoding.EncodeToString([]byte(filePath))
	fmt.Fprintf(
		&r.frameBuf,
		"%sa=T,f=32,s=%d,v=%d%s,t=f,i=%d,p=1,C=1,q=2;%s%s",
		kittyAPCPrefix, frame.width, frame.height, r.placementCellsParamLocked(), frame.imageID, encodedPath, kittyAPCSuffix,
	)
	return nil
}

func (r *Renderer) writeInlineFrameLocked(frame frameSpec) error {
	rgb := r.packRGBLocked(frame.rgba)
	compressed, err := r.compressZlibLocked(rgb)
	if err != nil {
		return fmt.Errorf("term: compress rgb frame: %w", err)
	}
	encodedLen := base64.StdEncoding.EncodedLen(len(compressed))
	if cap(r.b64Buf) < encodedLen {
		r.b64Buf = make([]byte, encodedLen)
	}
	encoded := r.b64Buf[:encodedLen]
	base64.StdEncoding.Encode(encoded, compressed)
	r.writeInlineChunksLocked(frame, encoded)
	return nil
}

func (r *Renderer) packRGBLocked(rgba []byte) []byte {
	rgbLen := (len(rgba) / 4) * 3
	if cap(r.rgbBuf) < rgbLen {
		r.rgbBuf = make([]byte, rgbLen)
	}
	rgb := r.rgbBuf[:rgbLen]
	j := 0
	for i := 0; i < len(rgba); i += 4 {
		rgb[j] = rgba[i]
		rgb[j+1] = rgba[i+1]
		rgb[j+2] = rgba[i+2]
		j += 3
	}
	return rgb
}

func (r *Renderer) compressZlibLocked(raw []byte) ([]byte, error) {
	r.zlibBuf.Reset()
	if r.zlibWriter == nil {
		zw, err := zlib.NewWriterLevel(&r.zlibBuf, zlib.BestSpeed)
		if err != nil {
			return nil, err
		}
		r.zlibWriter = zw
	} else {
		r.zlibWriter.Reset(&r.zlibBuf)
	}
	if _, err := r.zlibWriter.Write(raw); err != nil {
		_ = r.zlibWriter.Close()
		r.zlibWriter = nil
		return nil, err
	}
	if err := r.zlibWriter.Close(); err != nil {
		r.zlibWriter = nil
		return nil, err
	}
	return r.zlibBuf.Bytes(), nil
}

func writeKittyDeleteID(buf *bytes.Buffer, id int) {
	fmt.Fprintf(buf, "%sa=d,d=I,i=%d,q=2%s", kittyAPCPrefix, id, kittyAPCSuffix)
}

func (r *Renderer) writeInlineChunksLocked(frame frameSpec, encoded []byte) {
	total := len(encoded)
	for offset := 0; offset < total; offset += kittyChunkLimit {
		end := min(offset+kittyChunkLimit, total)
		more := 0
		if end < total {
			more = 1
		}

		r.frameBuf.WriteString(kittyAPCPrefix)
		if offset == 0 {
			fmt.Fprintf(
				&r.frameBuf,
				"a=T,f=24,s=%d,v=%d%s,t=d,o=z,i=%d,p=1,C=1,q=2,m=%d;",
				frame.width, frame.height, r.placementCellsParamLocked(), frame.imageID, more,
			)
		} else {
			fmt.Fprintf(&r.frameBuf, "m=%d;", more)
		}
		_, _ = r.frameBuf.Write(encoded[offset:end])
		r.frameBuf.WriteString(kittyAPCSuffix)
	}
}

func (r *Renderer) placementCellsParamLocked() string {
	if r.canvasCols <= 0 || r.canvasRows <= 0 {
		return ""
	}
	return fmt.Sprintf(",c=%d,r=%d", r.canvasCols, r.canvasRows)
}

func alternateImageID(current int) int {
	if current == 1 {
		return 2
	}
	return 1
}
