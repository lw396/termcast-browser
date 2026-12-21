package media

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
)

const (
	DefaultTileSize             = 64
	DefaultTileMotionThreshold  = 0.35
	DefaultTileChannelTolerance = 8

	minTileSize = 8
	maxTileSize = 512
)

type TileDiffConfig struct {
	TileSize         int
	MotionThreshold  float64
	ChannelTolerance uint8
}

func DefaultTileDiffConfig() TileDiffConfig {
	return TileDiffConfig{
		TileSize:         DefaultTileSize,
		MotionThreshold:  DefaultTileMotionThreshold,
		ChannelTolerance: DefaultTileChannelTolerance,
	}
}

func normalizeTileDiffConfig(cfg TileDiffConfig) TileDiffConfig {
	cfg.TileSize = cmp.Or(cfg.TileSize, DefaultTileSize)
	cfg.TileSize = min(max(cfg.TileSize, minTileSize), maxTileSize)
	if cfg.MotionThreshold <= 0 || cfg.MotionThreshold > 1 {
		cfg.MotionThreshold = DefaultTileMotionThreshold
	}
	return cfg
}

type TileDiffOutcome int

const (
	TileDiffFallbackVideo TileDiffOutcome = iota
	TileDiffEncoded
	TileDiffUnchanged
)

type TileDiffResult struct {
	Outcome    TileDiffOutcome
	Packet     *EncodedPacket
	DirtyTiles int
	TotalTiles int
}

type tileCoord struct {
	x int
	y int
}

type tileRect struct {
	x0 int
	y0 int
	w  int
	h  int
}

type tileFrameView struct {
	width  int
	height int
	stride int
	data   []byte
}

type tileDiffSpec struct {
	ref tileFrameView
	cur tileFrameView
	tol uint8
}

type TileDiffEncoder struct {
	mu       sync.Mutex
	cfg      TileDiffConfig
	pngDec   *PNGDecoder
	refW     int
	refH     int
	refData  []byte
	anchored bool
}

func NewTileDiffEncoder(cfg TileDiffConfig) *TileDiffEncoder {
	return &TileDiffEncoder{
		cfg:    normalizeTileDiffConfig(cfg),
		pngDec: NewPNGDecoder(),
	}
}

func (e *TileDiffEncoder) HasAnchor() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.anchored
}

func (e *TileDiffEncoder) Invalidate() {
	e.mu.Lock()
	e.invalidateLocked()
	e.mu.Unlock()
}

func (e *TileDiffEncoder) invalidateLocked() {
	e.anchored = false
	e.refW = 0
	e.refH = 0
	e.refData = nil
}

func (e *TileDiffEncoder) SetAnchor(frame *Frame) error {
	packed, err := clonePackedRGBAFrame(frame)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.refW = frame.Width
	e.refH = frame.Height
	e.refData = packed
	e.anchored = true
	e.mu.Unlock()
	return nil
}

func (e *TileDiffEncoder) SetAnchorPNG(pngData []byte) error {
	frame, err := e.pngDec.Decode(&EncodedPacket{
		Codec:    CodecPNG,
		Data:     pngData,
		KeyFrame: true,
	})
	if err != nil {
		return err
	}
	return e.SetAnchor(frame)
}

func (e *TileDiffEncoder) Encode(frame *Frame) (TileDiffResult, error) {
	stride, err := validateRGBAFrame(frame, frame.Width, frame.Height)
	if err != nil {
		return TileDiffResult{}, err
	}
	if err := validateTileFrameDims(frame.Width, frame.Height); err != nil {
		return TileDiffResult{}, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.anchored || frame.Width != e.refW || frame.Height != e.refH {
		e.invalidateLocked()
		return TileDiffResult{Outcome: TileDiffFallbackVideo}, nil
	}

	cur := tileFrameView{width: frame.Width, height: frame.Height, stride: stride, data: frame.Data}
	ref := tileFrameView{width: e.refW, height: e.refH, stride: e.refW * 4, data: e.refData}
	dirty, total := findDirtyTiles(tileDiffSpec{ref: ref, cur: cur, tol: e.cfg.ChannelTolerance}, e.cfg.TileSize)
	if len(dirty) == 0 {
		return TileDiffResult{Outcome: TileDiffUnchanged, TotalTiles: total}, nil
	}
	if float64(len(dirty))/float64(total) > e.cfg.MotionThreshold {
		e.invalidateLocked()
		return TileDiffResult{Outcome: TileDiffFallbackVideo, DirtyTiles: len(dirty), TotalTiles: total}, nil
	}

	payload, err := encodeDirtyTilePacket(cur, dirty, e.cfg.TileSize)
	if err != nil {
		return TileDiffResult{}, err
	}
	applyDirtyTilesToRef(tileDiffSpec{ref: ref, cur: cur}, dirty, e.cfg.TileSize)
	return TileDiffResult{
		Outcome: TileDiffEncoded,
		Packet: &EncodedPacket{
			Codec:     CodecTile,
			Data:      payload,
			Timestamp: frame.Timestamp,
			KeyFrame:  false,
		},
		DirtyTiles: len(dirty),
		TotalTiles: total,
	}, nil
}

type TileDiffDecoder struct {
	mu       sync.Mutex
	refW     int
	refH     int
	refData  []byte
	anchored bool
	closed   atomic.Bool
}

func NewTileDiffDecoder() *TileDiffDecoder {
	return &TileDiffDecoder{}
}

func (d *TileDiffDecoder) HasAnchor() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.anchored
}

func (d *TileDiffDecoder) Invalidate() {
	d.mu.Lock()
	d.invalidateLocked()
	d.mu.Unlock()
}

func (d *TileDiffDecoder) invalidateLocked() {
	d.anchored = false
	d.refW = 0
	d.refH = 0
	d.refData = nil
}

func (d *TileDiffDecoder) SetAnchor(frame *Frame) error {
	packed, err := clonePackedRGBAFrame(frame)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.refW = frame.Width
	d.refH = frame.Height
	d.refData = packed
	d.anchored = true
	d.mu.Unlock()
	return nil
}

func (d *TileDiffDecoder) Decode(pkt *EncodedPacket) (*Frame, error) {
	if d.closed.Load() {
		return nil, errDecoderClosed
	}
	if pkt == nil || len(pkt.Data) == 0 {
		return nil, errors.New("media: empty encoded packet")
	}
	if pkt.Codec != "" && pkt.Codec != CodecTile {
		return nil, fmt.Errorf("media: tile diff decoder got codec %q", pkt.Codec)
	}

	hdr, err := parseTileHeader(pkt.Data)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.anchored || hdr.width != d.refW || hdr.height != d.refH {
		d.invalidateLocked()
		return nil, ErrAwaitingKeyFrame
	}

	body, err := decompressTileBody(hdr, pkt.Data[tileHeaderSize:])
	if err != nil {
		return nil, err
	}
	tiles, err := parseTilesFromBody(hdr, body)
	if err != nil {
		return nil, err
	}

	ref := tileFrameView{width: d.refW, height: d.refH, stride: d.refW * 4, data: d.refData}
	for _, tile := range tiles {
		compositeTileIntoRef(ref, tile)
	}
	return &Frame{
		Width:     d.refW,
		Height:    d.refH,
		Stride:    d.refW * 4,
		Format:    PixelFormatRGBA,
		Data:      bytes.Clone(d.refData),
		Timestamp: pkt.Timestamp,
	}, nil
}

func (d *TileDiffDecoder) Close() error {
	d.closed.Store(true)
	d.Invalidate()
	return nil
}

func validateTileFrameDims(width, height int) error {
	if width <= 0 || height <= 0 || width > math.MaxUint16 || height > math.MaxUint16 {
		return fmt.Errorf("media: invalid tile frame dimensions %dx%d", width, height)
	}
	_, err := rawPixelByteCount(width, height)
	return err
}

func clonePackedRGBAFrame(frame *Frame) ([]byte, error) {
	if frame == nil {
		return nil, errors.New("media: nil frame")
	}
	if err := validateTileFrameDims(frame.Width, frame.Height); err != nil {
		return nil, err
	}
	stride, err := validateRGBAFrame(frame, frame.Width, frame.Height)
	if err != nil {
		return nil, err
	}
	rowBytes := frame.Width * 4
	out := make([]byte, rowBytes*frame.Height)
	copyPackedRGBA(out, frame.Data, packedRGBACopy{
		widthBytes: rowBytes,
		height:     frame.Height,
		stride:     stride,
	})
	return out, nil
}

func tileGridDims(width, height, tileSize int) (int, int) {
	cols := (width + tileSize - 1) / tileSize
	rows := (height + tileSize - 1) / tileSize
	return cols, rows
}

func computeTileRect(coord tileCoord, hdr tilePacketHeader) tileRect {
	x0 := coord.x * hdr.tileSize
	y0 := coord.y * hdr.tileSize
	return tileRect{
		x0: x0,
		y0: y0,
		w:  min(hdr.tileSize, hdr.width-x0),
		h:  min(hdr.tileSize, hdr.height-y0),
	}
}

func findDirtyTiles(spec tileDiffSpec, tileSize int) ([]tileCoord, int) {
	cols, rows := tileGridDims(spec.cur.width, spec.cur.height, tileSize)
	hdr := tilePacketHeader{width: spec.cur.width, height: spec.cur.height, tileSize: tileSize}
	var dirty []tileCoord
	for ty := range rows {
		for tx := range cols {
			coord := tileCoord{x: tx, y: ty}
			if tileDiffers(spec, computeTileRect(coord, hdr)) {
				dirty = append(dirty, coord)
			}
		}
	}
	return dirty, cols * rows
}

func tileDiffers(spec tileDiffSpec, rect tileRect) bool {
	if spec.tol == 0 {
		return tileDiffersExact(spec, rect)
	}
	tol := int(spec.tol)
	for dy := range rect.h {
		y := rect.y0 + dy
		refRow := spec.ref.data[y*spec.ref.stride+rect.x0*4:]
		curRow := spec.cur.data[y*spec.cur.stride+rect.x0*4:]
		rowBytes := rect.w * 4
		for i := range rowBytes {
			diff := int(refRow[i]) - int(curRow[i])
			if diff > tol || diff < -tol {
				return true
			}
		}
	}
	return false
}

func tileDiffersExact(spec tileDiffSpec, rect tileRect) bool {
	rowBytes := rect.w * 4
	for dy := range rect.h {
		y := rect.y0 + dy
		refOff := y*spec.ref.stride + rect.x0*4
		curOff := y*spec.cur.stride + rect.x0*4
		if !bytes.Equal(spec.ref.data[refOff:refOff+rowBytes], spec.cur.data[curOff:curOff+rowBytes]) {
			return true
		}
	}
	return false
}

func applyDirtyTilesToRef(spec tileDiffSpec, dirty []tileCoord, tileSize int) {
	hdr := tilePacketHeader{width: spec.cur.width, height: spec.cur.height, tileSize: tileSize}
	for _, coord := range dirty {
		rect := computeTileRect(coord, hdr)
		rowBytes := rect.w * 4
		for dy := range rect.h {
			y := rect.y0 + dy
			dstOff := y*spec.ref.stride + rect.x0*4
			srcOff := y*spec.cur.stride + rect.x0*4
			copy(spec.ref.data[dstOff:dstOff+rowBytes], spec.cur.data[srcOff:srcOff+rowBytes])
		}
	}
}
