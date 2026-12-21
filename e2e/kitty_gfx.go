//go:build unix

package e2e

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type VirtualKittyConfig struct {
	SupportSHM  bool
	SupportFile bool
}

type CapturedKittyFrame struct {
	Medium       string
	Width        int
	Height       int
	Cols         int
	Rows         int
	RGBA         []byte
	ResourcePath string
}

type VirtualKittyTerminal struct {
	cfg           VirtualKittyConfig
	viewer        *PTYProcess
	cursor        int
	repliedQuery  map[string]bool
	inlineActive  bool
	inlineFormat  string
	inlineWidth   int
	inlineHeight  int
	inlineCols    int
	inlineRows    int
	inlinePayload strings.Builder
	Frames        []CapturedKittyFrame
	QueriesSeen   []string
	HasSyncOutput bool
}

func NewVirtualKittyTerminal(viewer *PTYProcess, cfg VirtualKittyConfig) *VirtualKittyTerminal {
	return &VirtualKittyTerminal{
		cfg:          cfg,
		viewer:       viewer,
		repliedQuery: make(map[string]bool),
	}
}

func (v *VirtualKittyTerminal) Step() error {
	raw := v.viewer.Output()
	if len(raw) <= v.cursor {
		return nil
	}
	if !v.HasSyncOutput && strings.Contains(raw, "\x1b[?2026h") && strings.Contains(raw, "\x1b[?2026l") {
		v.HasSyncOutput = true
	}

	slice := raw[v.cursor:]
	for {
		startIdx := strings.Index(slice, "\x1b_G")
		if startIdx < 0 {
			keep := trailingAPCPrefixLen(slice)
			v.cursor += len(slice) - keep
			return nil
		}
		after := slice[startIdx+3:]
		endIdx := strings.Index(after, "\x1b\\")
		if endIdx < 0 {
			v.cursor += startIdx
			return nil
		}

		body := after[:endIdx]
		consumed := startIdx + 3 + endIdx + 2
		v.cursor += consumed
		slice = slice[consumed:]

		if err := v.handleAPC(body); err != nil {
			return err
		}
	}
}

func (v *VirtualKittyTerminal) handleAPC(body string) error {
	ctrl, payload, _ := strings.Cut(body, ";")
	params := parseKittyParams(ctrl)

	if params["a"] == "q" {
		return v.handleQuery(params, payload)
	}
	if params["a"] == "T" && (params["f"] == "32" || params["f"] == "24") {
		v.handleTransmitStart(params, payload)
		return nil
	}
	if v.inlineActive {
		v.inlinePayload.WriteString(payload)
		if params["m"] == "0" {
			v.finishInlineFrame()
		}
	}
	return nil
}

func (v *VirtualKittyTerminal) handleQuery(params map[string]string, payload string) error {
	id := params["i"]
	medium := params["t"]
	key := id + ":" + medium
	if v.repliedQuery[key] {
		return nil
	}
	v.repliedQuery[key] = true
	v.QueriesSeen = append(v.QueriesSeen, medium)

	reply := "ENOSYS"
	switch medium {
	case "s":
		if v.cfg.SupportSHM && verifyProbeSHM(payload) {
			reply = "OK"
		}
	case "f":
		if v.cfg.SupportFile && verifyProbeFile(payload) {
			reply = "OK"
		}
	}

	_, err := fmt.Fprintf(v.viewer, "\x1b_Gi=%s;%s\x1b\\", id, reply)
	return err
}

type kittyTransmitMeta struct {
	width  int
	height int
	cols   int
	rows   int
}

func (v *VirtualKittyTerminal) handleTransmitStart(params map[string]string, payload string) {
	w, _ := strconv.Atoi(params["s"])
	h, _ := strconv.Atoi(params["v"])
	if w <= 0 || h <= 0 {
		return
	}
	cols, _ := strconv.Atoi(params["c"])
	rows, _ := strconv.Atoi(params["r"])
	meta := kittyTransmitMeta{width: w, height: h, cols: cols, rows: rows}

	switch params["t"] {
	case "s":
		v.captureSHMFrame(meta, payload)
	case "f":
		v.captureFileFrame(meta, payload)
	case "d":
		if params["o"] != "z" {
			return
		}
		v.inlineActive = true
		v.inlineFormat = params["f"]
		v.inlineWidth = w
		v.inlineHeight = h
		v.inlineCols = cols
		v.inlineRows = rows
		v.inlinePayload.Reset()
		v.inlinePayload.WriteString(payload)
		if params["m"] == "0" || params["m"] == "" {
			v.finishInlineFrame()
		}
	}
}

func (v *VirtualKittyTerminal) captureSHMFrame(meta kittyTransmitMeta, payload string) {
	nameBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return
	}
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(string(nameBytes), "/"))
	rgba, err := os.ReadFile(shmPath)
	if err != nil || len(rgba) != meta.width*meta.height*4 {
		return
	}
	v.Frames = append(v.Frames, CapturedKittyFrame{
		Medium:       "s",
		Width:        meta.width,
		Height:       meta.height,
		Cols:         meta.cols,
		Rows:         meta.rows,
		RGBA:         rgba,
		ResourcePath: shmPath,
	})
}

func (v *VirtualKittyTerminal) captureFileFrame(meta kittyTransmitMeta, payload string) {
	pathBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return
	}
	filePath := string(pathBytes)
	rgba, err := os.ReadFile(filePath)
	if err != nil || len(rgba) != meta.width*meta.height*4 {
		return
	}
	v.Frames = append(v.Frames, CapturedKittyFrame{
		Medium:       "f",
		Width:        meta.width,
		Height:       meta.height,
		Cols:         meta.cols,
		Rows:         meta.rows,
		RGBA:         rgba,
		ResourcePath: filePath,
	})
}

func (v *VirtualKittyTerminal) finishInlineFrame() {
	v.inlineActive = false
	meta := kittyTransmitMeta{width: v.inlineWidth, height: v.inlineHeight}
	rgba, ok := decodeInlineKittyPixels(v.inlineFormat, meta, v.inlinePayload.String())
	if !ok {
		return
	}
	v.Frames = append(v.Frames, CapturedKittyFrame{
		Medium: "d",
		Width:  v.inlineWidth,
		Height: v.inlineHeight,
		Cols:   v.inlineCols,
		Rows:   v.inlineRows,
		RGBA:   rgba,
	})
}

func HasLeakedSHMForPID(pid int) ([]string, error) {
	entries, err := os.ReadDir("/dev/shm")
	if err != nil {
		return nil, err
	}
	needle := fmt.Sprintf("tb-%d-", pid)
	var leaked []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), needle) {
			leaked = append(leaked, entry.Name())
		}
	}
	return leaked, nil
}

func (f CapturedKittyFrame) MatchesSplitRedBlue() bool {
	left := f.SamplePixel(image.Pt(f.Width/4, f.Height/2))
	right := f.SamplePixel(image.Pt((f.Width*3)/4, f.Height/2))
	return isRedPixel(left) && isBluePixel(right)
}

func (f CapturedKittyFrame) SamplePixel(pt image.Point) color.RGBA {
	idx := (pt.Y*f.Width + pt.X) * 4
	if pt.X < 0 || pt.Y < 0 || pt.X >= f.Width || pt.Y >= f.Height || idx+3 >= len(f.RGBA) {
		return color.RGBA{}
	}
	return color.RGBA{R: f.RGBA[idx], G: f.RGBA[idx+1], B: f.RGBA[idx+2], A: f.RGBA[idx+3]}
}

func ExtractInlineKittyFrames(stream string) []CapturedKittyFrame {
	var frames []CapturedKittyFrame
	rest := stream
	var w, h, cols, rows int
	var format string
	var b64 strings.Builder
	inFrame := false

	for {
		_, after, ok := strings.Cut(rest, "\x1b_G")
		if !ok {
			break
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			break
		}
		rest = tail

		ctrl, payload, _ := strings.Cut(body, ";")
		params := parseKittyParams(ctrl)
		if params["a"] == "T" && (params["f"] == "32" || params["f"] == "24") && params["t"] == "d" && params["o"] == "z" {
			format = params["f"]
			w, _ = strconv.Atoi(params["s"])
			h, _ = strconv.Atoi(params["v"])
			cols, _ = strconv.Atoi(params["c"])
			rows, _ = strconv.Atoi(params["r"])
			b64.Reset()
			inFrame = true
		}
		if !inFrame {
			continue
		}
		b64.WriteString(payload)
		if params["m"] == "0" || params["m"] == "" {
			inFrame = false
			if rgba, ok := decodeInlineKittyPixels(format, kittyTransmitMeta{width: w, height: h}, b64.String()); ok {
				frames = append(frames, CapturedKittyFrame{Medium: "d", Width: w, Height: h, Cols: cols, Rows: rows, RGBA: rgba})
			}
		}
	}
	return frames
}

func decodeInlineKittyPixels(format string, meta kittyTransmitMeta, encoded string) ([]byte, bool) {
	if meta.width <= 0 || meta.height <= 0 {
		return nil, false
	}
	raw, err := inflateZlibBase64(encoded)
	if err != nil {
		return nil, false
	}
	if format == "32" {
		if len(raw) != meta.width*meta.height*4 {
			return nil, false
		}
		return raw, true
	}
	if format != "24" || len(raw) != meta.width*meta.height*3 {
		return nil, false
	}
	rgba := make([]byte, meta.width*meta.height*4)
	for i, j := 0, 0; i < len(raw); i, j = i+3, j+4 {
		rgba[j] = raw[i]
		rgba[j+1] = raw[i+1]
		rgba[j+2] = raw[i+2]
		rgba[j+3] = 255
	}
	return rgba, true
}

func verifyProbeSHM(payload string) bool {
	nameBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(string(nameBytes), "/"))
	data, err := os.ReadFile(shmPath)
	return err == nil && len(data) == 4
}

func verifyProbeFile(payload string) bool {
	pathBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(string(pathBytes))
	return err == nil && len(data) == 4
}

func parseKittyParams(ctrl string) map[string]string {
	params := make(map[string]string)
	for kv := range strings.SplitSeq(ctrl, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			params[k] = v
		}
	}
	return params
}

func trailingAPCPrefixLen(s string) int {
	n := len(s)
	if n >= 2 && s[n-2] == 0x1b && s[n-1] == '_' {
		return 2
	}
	if n >= 1 && s[n-1] == 0x1b {
		return 1
	}
	return 0
}

func inflateZlibBase64(encoded string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}
