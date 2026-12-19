package term

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	syncOutputBegin = "\x1b[?2026h"
	syncOutputEnd   = "\x1b[?2026l"
	kittyAPCPrefix  = "\x1b_G"
	kittyAPCSuffix  = "\x1b\\"
	kittyClearAll   = "\x1b_Ga=d,d=a,q=2\x1b\\"
	kittyChunkLimit = 4096
)

type Renderer struct {
	mu        sync.Mutex
	out       io.Writer
	originRow int
	originCol int
	imageID   int
	zlibBuf   bytes.Buffer
	frameBuf  bytes.Buffer
}

func NewRenderer(out io.Writer) *Renderer {
	return &Renderer{
		out:       out,
		originRow: 1,
		originCol: 1,
		imageID:   1,
	}
}

func (r *Renderer) SetOrigin(row, col int) {
	r.mu.Lock()
	r.originRow = max(row, 1)
	r.originCol = max(col, 1)
	r.mu.Unlock()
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

	compressed, err := r.compressZlibLocked(rgba)
	if err != nil {
		return fmt.Errorf("term: compress rgba frame: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(compressed)

	r.frameBuf.Reset()
	r.frameBuf.WriteString(syncOutputBegin)
	fmt.Fprintf(&r.frameBuf, "\x1b[%d;%dH", r.originRow, r.originCol)
	r.writeInlineChunksLocked(width, height, encoded)
	r.frameBuf.WriteString(syncOutputEnd)

	_, err = r.out.Write(r.frameBuf.Bytes())
	return err
}

func (r *Renderer) Clear() error {
	if r.out == nil {
		return errors.New("term: renderer output is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	_, err := io.WriteString(r.out, syncOutputBegin+kittyClearAll+syncOutputEnd)
	return err
}

func (r *Renderer) Close() error {
	return nil
}

func (r *Renderer) compressZlibLocked(raw []byte) ([]byte, error) {
	r.zlibBuf.Reset()
	zw, err := zlib.NewWriterLevel(&r.zlibBuf, zlib.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return r.zlibBuf.Bytes(), nil
}

func (r *Renderer) writeInlineChunksLocked(width, height int, encoded string) {
	total := len(encoded)
	for offset := 0; offset < total || (total == 0 && offset == 0); offset += kittyChunkLimit {
		end := min(offset+kittyChunkLimit, total)
		more := 0
		if end < total {
			more = 1
		}

		r.frameBuf.WriteString(kittyAPCPrefix)
		if offset == 0 {
			fmt.Fprintf(
				&r.frameBuf,
				"a=T,f=32,s=%d,v=%d,t=d,o=z,i=%d,p=1,C=1,q=2,m=%d;",
				width, height, r.imageID, more,
			)
		} else {
			fmt.Fprintf(&r.frameBuf, "m=%d;", more)
		}
		r.frameBuf.WriteString(encoded[offset:end])
		r.frameBuf.WriteString(kittyAPCSuffix)

		if total == 0 {
			return
		}
	}
}
