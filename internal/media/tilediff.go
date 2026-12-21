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

type tileAnchor struct {
	mu       sync.Mutex
	refW     int
	refH     int
	refData  []byte
	anchored bool
}

func (a *tileAnchor) HasAnchor() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.anchored
}

func (a *tileAnchor) Invalidate() {
	a.mu.Lock()
	a.invalidateLocked()
	a.mu.Unlock()
}

func (a *tileAnchor) invalidateLocked() {
	a.anchored = false
	a.refW = 0
	a.refH = 0
	a.refData = nil
}

func (a *tileAnchor) SetAnchor(frame *Frame) error {
	packed, err := clonePackedRGBAFrame(frame)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.refW = frame.Width
	a.refH = frame.Height
	a.refData = packed
	a.anchored = true
	a.mu.Unlock()
	return nil
}

func (a *tileAnchor) refViewLocked() tileFrameView {
	return tileFrameView{width: a.refW, height: a.refH, stride: a.refW * 4, data: a.refData}
}

type TileDiffEncoder struct {
	tileAnchor
	cfg    TileDiffConfig
	pngDec *PNGDecoder
}

func NewTileDiffEncoder(cfg TileDiffConfig) *TileDiffEncoder {
	return &TileDiffEncoder{
		cfg:    normalizeTileDiffConfig(cfg),
		pngDec: NewPNGDecoder(),
	}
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
	return e.EncodeWithTolerance(frame, e.cfg.ChannelTolerance)
}

func (e *TileDiffEncoder) EncodeWithTolerance(frame *Frame, tol uint8) (TileDiffResult, error) {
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
	ref := e.refViewLocked()
	dirty, total := findDirtyTiles(tileDiffSpec{ref: ref, cur: cur, tol: tol}, e.cfg.TileSize)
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
	tileAnchor
	closed atomic.Bool
}

func NewTileDiffDecoder() *TileDiffDecoder {
	return &TileDiffDecoder{}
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

	ref := d.refViewLocked()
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

func TileDiffWithinThreshold(prev, cur *Frame, cfg TileDiffConfig) (int, bool) {
	if prev == nil || cur == nil || prev.Width != cur.Width || prev.Height != cur.Height {
		return 0, false
	}
	if err := validateTileFrameDims(cur.Width, cur.Height); err != nil {
		return 0, false
	}
	prevStride, err := validateRGBAFrame(prev, prev.Width, prev.Height)
	if err != nil {
		return 0, false
	}
	curStride, err := validateRGBAFrame(cur, cur.Width, cur.Height)
	if err != nil {
		return 0, false
	}
	norm := normalizeTileDiffConfig(cfg)
	spec := tileDiffSpec{
		ref: tileFrameView{width: prev.Width, height: prev.Height, stride: prevStride, data: prev.Data},
		cur: tileFrameView{width: cur.Width, height: cur.Height, stride: curStride, data: cur.Data},
		tol: norm.ChannelTolerance,
	}
	cols, rows := tileGridDims(cur.Width, cur.Height, norm.TileSize)
	total := cols * rows
	maxDirty := int(math.Floor(norm.MotionThreshold * float64(total)))
	dirty, exceeded := countDirtyTilesLimited(spec, norm.TileSize, maxDirty)
	if exceeded {
		return dirty, false
	}
	return dirty, true
}

func countDirtyTilesLimited(spec tileDiffSpec, tileSize, maxDirty int) (int, bool) {
	cols, rows := tileGridDims(spec.cur.width, spec.cur.height, tileSize)
	hdr := tilePacketHeader{width: spec.cur.width, height: spec.cur.height, tileSize: tileSize}
	dirty := 0
	for ty := range rows {
		for tx := range cols {
			if tileDiffers(spec, computeTileRect(tileCoord{x: tx, y: ty}, hdr)) {
				dirty++
				if dirty > maxDirty {
					return dirty, true
				}
			}
		}
	}
	return dirty, false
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
	rowBytes := rect.w * 4
	for dy := range rect.h {
		y := rect.y0 + dy
		refOff := y*spec.ref.stride + rect.x0*4
		curOff := y*spec.cur.stride + rect.x0*4
		refRow := spec.ref.data[refOff : refOff+rowBytes]
		curRow := spec.cur.data[curOff : curOff+rowBytes]
		if bytes.Equal(refRow, curRow) {
			continue
		}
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
