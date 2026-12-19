package protocol

import "testing"

func TestHelloRoundTrip(t *testing.T) {
	t.Run("ClientHello", testClientHelloRoundTrip)
	t.Run("ServerHello", testServerHelloRoundTrip)
}

func testClientHelloRoundTrip(t *testing.T) {
	orig := ClientHello{
		Version:  Version,
		Viewport: Viewport{Width: 1440, Height: 900, DeviceScaleFactor: 2},
		Codecs:   []string{"h264", "vp8"},
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	got, err := UnmarshalClientHello(raw)
	if err != nil {
		t.Fatalf("UnmarshalClientHello() error = %v", err)
	}
	if got.Version != orig.Version || got.Viewport != orig.Viewport {
		t.Fatalf("got = %+v, want %+v", got, orig)
	}
	if len(got.Codecs) != 2 || got.Codecs[0] != "h264" || got.Codecs[1] != "vp8" {
		t.Fatalf("Codecs = %v, want %v", got.Codecs, orig.Codecs)
	}
}

func testServerHelloRoundTrip(t *testing.T) {
	orig := ServerHello{
		Version: Version,
		Codec:   "h264",
		QUIC: &QUICHint{
			Addrs:        []string{"10.0.0.1:9443"},
			CertSHA256:   "abc123",
			OneTimeToken: "tok-1",
		},
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	got, err := UnmarshalServerHello(raw)
	if err != nil {
		t.Fatalf("UnmarshalServerHello() error = %v", err)
	}
	if got.Version != orig.Version || got.Codec != orig.Codec || got.Error != "" {
		t.Fatalf("got = %+v, want %+v", got, orig)
	}
	if got.QUIC == nil || got.QUIC.CertSHA256 != "abc123" || got.QUIC.OneTimeToken != "tok-1" {
		t.Fatalf("QUIC = %+v, want %+v", got.QUIC, orig.QUIC)
	}
}
