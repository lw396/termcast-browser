package media

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	tilePacketVersion   = 1
	tileHeaderSize      = 14
	tileCoordHeaderSize = 4
	tileFlagZlib        = 1 << 0
)

var tilePacketMagic = [4]byte{'T', 'D', 'I', 'F'}

type tilePacketHeader struct {
	width     int
	height    int
	tileSize  int
	tileCount int
	flags     byte
}

type decodedTile struct {
	rect tileRect
	data []byte
}

func encodeDirtyTilePacket(cur tileFrameView, dirty []tileCoord, tileSize int) ([]byte, error) {
	if len(dirty) > math.MaxUint16 {
		return nil, fmt.Errorf("media: too many dirty tiles (%d)", len(dirty))
	}
	var out bytes.Buffer
	var header [tileHeaderSize]byte
	copy(header[0:4], tilePacketMagic[:])
	header[4] = tilePacketVersion
	header[5] = tileFlagZlib
	binary.BigEndian.PutUint16(header[6:8], uint16(cur.width))
	binary.BigEndian.PutUint16(header[8:10], uint16(cur.height))
	binary.BigEndian.PutUint16(header[10:12], uint16(tileSize))
	binary.BigEndian.PutUint16(header[12:14], uint16(len(dirty)))
	out.Write(header[:])

	zw, err := zlib.NewWriterLevel(&out, zlib.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("media: create tile zlib writer: %w", err)
	}
	hdr := tilePacketHeader{width: cur.width, height: cur.height, tileSize: tileSize}
	var coordBuf [tileCoordHeaderSize]byte
	for _, coord := range dirty {
		binary.BigEndian.PutUint16(coordBuf[0:2], uint16(coord.x))
		binary.BigEndian.PutUint16(coordBuf[2:4], uint16(coord.y))
		if _, err := zw.Write(coordBuf[:]); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("media: write tile header: %w", err)
		}
		if err := writeTileRGBA(zw, cur, computeTileRect(coord, hdr)); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("media: write tile pixels: %w", err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("media: finalize tile zlib stream: %w", err)
	}
	return out.Bytes(), nil
}

func writeTileRGBA(w io.Writer, src tileFrameView, rect tileRect) error {
	rowBytes := rect.w * 4
	for dy := range rect.h {
		off := (rect.y0+dy)*src.stride + rect.x0*4
		if _, err := w.Write(src.data[off : off+rowBytes]); err != nil {
			return err
		}
	}
	return nil
}

func parseTileHeader(data []byte) (tilePacketHeader, error) {
	if len(data) < tileHeaderSize {
		return tilePacketHeader{}, errors.New("media: tile packet too short")
	}
	if !bytes.Equal(data[0:4], tilePacketMagic[:]) {
		return tilePacketHeader{}, errors.New("media: invalid tile packet magic")
	}
	if data[4] != tilePacketVersion {
		return tilePacketHeader{}, fmt.Errorf("media: unsupported tile packet version %d", data[4])
	}
	flags := data[5]
	if flags&^tileFlagZlib != 0 {
		return tilePacketHeader{}, fmt.Errorf("media: unsupported tile packet flags 0x%x", flags)
	}
	hdr := tilePacketHeader{
		width:     int(binary.BigEndian.Uint16(data[6:8])),
		height:    int(binary.BigEndian.Uint16(data[8:10])),
		tileSize:  int(binary.BigEndian.Uint16(data[10:12])),
		tileCount: int(binary.BigEndian.Uint16(data[12:14])),
		flags:     flags,
	}
	if err := validateTileFrameDims(hdr.width, hdr.height); err != nil {
		return tilePacketHeader{}, err
	}
	if hdr.tileSize < minTileSize || hdr.tileSize > maxTileSize {
		return tilePacketHeader{}, fmt.Errorf("media: invalid tile size %d", hdr.tileSize)
	}
	cols, rows := tileGridDims(hdr.width, hdr.height, hdr.tileSize)
	if hdr.tileCount > cols*rows {
		return tilePacketHeader{}, fmt.Errorf("media: tile count %d exceeds grid %dx%d", hdr.tileCount, cols, rows)
	}
	return hdr, nil
}

func decompressTileBody(hdr tilePacketHeader, payload []byte) ([]byte, error) {
	maxBody := int64(hdr.width)*int64(hdr.height)*4 + int64(hdr.tileCount)*tileCoordHeaderSize
	if hdr.flags&tileFlagZlib == 0 {
		if int64(len(payload)) > maxBody {
			return nil, errors.New("media: uncompressed tile payload exceeds frame size")
		}
		return payload, nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("media: open tile zlib reader: %w", err)
	}
	defer func() { _ = zr.Close() }()

	body, err := io.ReadAll(io.LimitReader(zr, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("media: decompress tile payload: %w", err)
	}
	if int64(len(body)) > maxBody {
		return nil, errors.New("media: decompressed tile payload exceeds frame limit")
	}
	return body, nil
}

func parseTilesFromBody(hdr tilePacketHeader, body []byte) ([]decodedTile, error) {
	cols, rows := tileGridDims(hdr.width, hdr.height, hdr.tileSize)
	tiles := make([]decodedTile, 0, hdr.tileCount)
	off := 0
	for range hdr.tileCount {
		if off+tileCoordHeaderSize > len(body) {
			return nil, errors.New("media: truncated tile coordinate header")
		}
		tx := int(binary.BigEndian.Uint16(body[off : off+2]))
		ty := int(binary.BigEndian.Uint16(body[off+2 : off+4]))
		off += tileCoordHeaderSize
		if tx >= cols || ty >= rows {
			return nil, fmt.Errorf("media: tile coord (%d,%d) out of bounds %dx%d", tx, ty, cols, rows)
		}
		rect := computeTileRect(tileCoord{x: tx, y: ty}, hdr)
		pixelBytes := rect.w * rect.h * 4
		if off+pixelBytes > len(body) {
			return nil, errors.New("media: truncated tile pixel data")
		}
		tiles = append(tiles, decodedTile{
			rect: rect,
			data: body[off : off+pixelBytes],
		})
		off += pixelBytes
	}
	if off != len(body) {
		return nil, fmt.Errorf("media: unexpected trailing tile bytes (%d)", len(body)-off)
	}
	return tiles, nil
}

func compositeTileIntoRef(ref tileFrameView, tile decodedTile) {
	rowBytes := tile.rect.w * 4
	for dy := range tile.rect.h {
		dstOff := (tile.rect.y0+dy)*ref.stride + tile.rect.x0*4
		srcOff := dy * rowBytes
		copy(ref.data[dstOff:dstOff+rowBytes], tile.data[srcOff:srcOff+rowBytes])
	}
}
