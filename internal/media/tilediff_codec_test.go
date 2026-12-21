package media

import (
	"encoding/binary"
	"testing"
)

func TestTilePacketHeaderValidationRejectsMalformedInputs(t *testing.T) {
	validHeader := func() []byte {
		buf := make([]byte, tileHeaderSize)
		copy(buf[0:4], tilePacketMagic[:])
		buf[4] = tilePacketVersion
		buf[5] = tileFlagZlib
		binary.BigEndian.PutUint16(buf[6:8], 128)
		binary.BigEndian.PutUint16(buf[8:10], 128)
		binary.BigEndian.PutUint16(buf[10:12], 64)
		binary.BigEndian.PutUint16(buf[12:14], 1)
		return buf
	}

	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{name: "short", mutate: func(b []byte) []byte { return b[:6] }},
		{name: "bad magic", mutate: func(b []byte) []byte { b[0] = 'X'; return b }},
		{name: "bad version", mutate: func(b []byte) []byte { b[4] = 99; return b }},
		{name: "bad flags", mutate: func(b []byte) []byte { b[5] = 0x80; return b }},
		{name: "zero width", mutate: func(b []byte) []byte { binary.BigEndian.PutUint16(b[6:8], 0); return b }},
		{name: "small tile size", mutate: func(b []byte) []byte { binary.BigEndian.PutUint16(b[10:12], 4); return b }},
		{name: "excess tile count", mutate: func(b []byte) []byte { binary.BigEndian.PutUint16(b[12:14], 5); return b }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseTileHeader(tc.mutate(validHeader())); err == nil {
				t.Fatalf("parseTileHeader(%s) error = nil, want error", tc.name)
			}
		})
	}
}

func TestTileBodyParsingRejectsOutOfBoundsAndTrailingBytes(t *testing.T) {
	hdr := tilePacketHeader{width: 64, height: 64, tileSize: 64, tileCount: 1}
	pixelLen := 64 * 64 * 4

	outOfBounds := make([]byte, tileCoordHeaderSize+pixelLen)
	binary.BigEndian.PutUint16(outOfBounds[0:2], 1)
	if _, err := parseTilesFromBody(hdr, outOfBounds); err == nil {
		t.Fatal("parseTilesFromBody(out-of-bounds coord) error = nil, want error")
	}

	trailing := make([]byte, tileCoordHeaderSize+pixelLen+1)
	if _, err := parseTilesFromBody(hdr, trailing); err == nil {
		t.Fatal("parseTilesFromBody(trailing bytes) error = nil, want error")
	}

	truncated := make([]byte, tileCoordHeaderSize+pixelLen-1)
	if _, err := parseTilesFromBody(hdr, truncated); err == nil {
		t.Fatal("parseTilesFromBody(truncated pixels) error = nil, want error")
	}
}
