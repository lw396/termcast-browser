package transport_test

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestServerHandshakeRejectsOversizedFrameHeader(t *testing.T) {
	var hdr [5]byte
	hdr[0] = 1
	binary.BigEndian.PutUint32(hdr[1:5], 65<<20)

	buf := bytes.NewBuffer(hdr[:])
	_, err := transport.ServerHandshake(t.Context(), buf, func(ch protocol.ClientHello) protocol.ServerHello {
		return protocol.ServerHello{Version: protocol.Version}
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("ServerHandshake(65MiB frame) error = %v, want exceeds limit", err)
	}
}
