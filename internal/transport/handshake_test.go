package transport

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestRawFramePayloadSizeLimit(t *testing.T) {
	var buf bytes.Buffer
	large := make([]byte, 20<<20)
	large[0] = 0x11
	large[len(large)-1] = 0x22

	if err := writeRawFrame(&buf, rawFrame{kind: frameTypeVideo, payload: large}); err != nil {
		t.Fatalf("writeRawFrame(20MiB) error = %v", err)
	}
	got, err := readRawFrame(&buf)
	if err != nil {
		t.Fatalf("readRawFrame(20MiB) error = %v", err)
	}
	if got.kind != frameTypeVideo || len(got.payload) != len(large) || got.payload[0] != 0x11 || got.payload[len(got.payload)-1] != 0x22 {
		t.Fatalf("round-trip large rawFrame mismatch: kind=%d len=%d", got.kind, len(got.payload))
	}

	var oversizedHdr [frameHeaderSize]byte
	oversizedHdr[0] = frameTypeVideo
	binary.BigEndian.PutUint32(oversizedHdr[1:frameHeaderSize], maxFramePayloadSize+1)
	if _, err := readRawFrame(bytes.NewReader(oversizedHdr[:])); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("readRawFrame(oversized) error = %v, want exceeds limit", err)
	}
}
