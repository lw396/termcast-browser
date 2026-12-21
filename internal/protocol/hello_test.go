package protocol

import (
	json "encoding/json/v2"
	"slices"
	"strings"
	"testing"
)

func TestHelloRoundTrip(t *testing.T) {
	t.Run("ClientHello", testClientHelloRoundTrip)
	t.Run("ClientHelloQuality", testClientHelloQualityRoundTrip)
	t.Run("IdleLossless", testIdleLosslessRoundTrip)
	t.Run("TileDiff", testTileDiffRoundTrip)
	t.Run("NetworkFeedback", testNetworkFeedbackRoundTrip)
	t.Run("ServerHello", testServerHelloRoundTrip)
	t.Run("QUICBootstrap", testQUICBootstrapRoundTrip)
	t.Run("Phase1Compatibility", testPhase1HelloCompatibility)
}

func testClientHelloQualityRoundTrip(t *testing.T) {
	empty := ClientHello{Version: Version, Codecs: []string{"h264"}}
	rawEmpty, err := empty.Marshal()
	if err != nil {
		t.Fatalf("Marshal(empty quality) error = %v", err)
	}
	if strings.Contains(string(rawEmpty), `"quality"`) {
		t.Fatalf("expected empty quality to be omitted from %s", rawEmpty)
	}

	withQuality := ClientHello{Version: Version, Codecs: []string{"h264"}, Quality: "high"}
	raw, err := withQuality.Marshal()
	if err != nil {
		t.Fatalf("Marshal(high quality) error = %v", err)
	}
	if !strings.Contains(string(raw), `"quality":"high"`) {
		t.Fatalf("wire JSON %s missing quality:high", raw)
	}
	got, err := UnmarshalClientHello(raw)
	if err != nil {
		t.Fatalf("UnmarshalClientHello() error = %v", err)
	}
	if got.Quality != "high" {
		t.Fatalf("got Quality = %q, want high", got.Quality)
	}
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
	if strings.Contains(string(raw), `"quic"`) {
		t.Fatalf("expected quic=false to be omitted from %s", raw)
	}
	got, err := UnmarshalClientHello(raw)
	if err != nil {
		t.Fatalf("UnmarshalClientHello() error = %v", err)
	}
	if got.Version != orig.Version || got.Viewport != orig.Viewport || got.QUIC != orig.QUIC {
		t.Fatalf("got = %+v, want %+v", got, orig)
	}
	if !slices.Equal(got.Codecs, orig.Codecs) {
		t.Fatalf("Codecs = %v, want %v", got.Codecs, orig.Codecs)
	}
}

func testServerHelloRoundTrip(t *testing.T) {
	orig := ServerHello{
		Version: Version,
		Codec:   "h264",
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(raw), `"quic"`) {
		t.Fatalf("expected nil quic bootstrap to be omitted from %s", raw)
	}
	got, err := UnmarshalServerHello(raw)
	if err != nil {
		t.Fatalf("UnmarshalServerHello() error = %v", err)
	}
	if got != orig {
		t.Fatalf("got = %+v, want %+v", got, orig)
	}
}

func testQUICBootstrapRoundTrip(t *testing.T) {
	client := ClientHello{
		Version: Version,
		Codecs:  []string{"h264"},
		QUIC:    true,
	}
	rawClient, err := client.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal() error = %v", err)
	}
	gotClient, err := UnmarshalClientHello(rawClient)
	if err != nil {
		t.Fatalf("UnmarshalClientHello() error = %v", err)
	}
	if !gotClient.QUIC {
		t.Fatalf("got ClientHello.QUIC = false, want true")
	}

	server := ServerHello{
		Version: Version,
		Codec:   "h264",
		QUIC: &QUICBootstrap{
			Addrs:      []string{"100.64.0.10:9223", "192.168.1.5:9223"},
			Port:       9223,
			SPKISHA256: "abcdef0123456789",
			Token:      "one-time-token",
		},
	}
	rawServer, err := server.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal() error = %v", err)
	}
	gotServer, err := UnmarshalServerHello(rawServer)
	if err != nil {
		t.Fatalf("UnmarshalServerHello() error = %v", err)
	}
	if gotServer.QUIC == nil {
		t.Fatalf("got ServerHello.QUIC = nil, want %+v", server.QUIC)
	}
	if !slices.Equal(gotServer.QUIC.Addrs, server.QUIC.Addrs) ||
		gotServer.QUIC.Port != server.QUIC.Port ||
		gotServer.QUIC.SPKISHA256 != server.QUIC.SPKISHA256 ||
		gotServer.QUIC.Token != server.QUIC.Token {
		t.Fatalf("got ServerHello.QUIC = %+v, want %+v", gotServer.QUIC, server.QUIC)
	}
}

func testPhase1HelloCompatibility(t *testing.T) {
	type phase1ClientHello struct {
		Version  int      `json:"version"`
		Viewport Viewport `json:"viewport,omitzero"`
		Codecs   []string `json:"codecs,omitempty"`
	}
	type phase1ServerHello struct {
		Version int    `json:"version"`
		Codec   string `json:"codec,omitempty"`
		Error   string `json:"error,omitempty"`
	}

	p2ClientRaw, err := (ClientHello{Version: Version, Codecs: []string{"h264"}, QUIC: true, Quality: "high", IdleLossless: true, TileDiff: true, NetworkFeedback: true}).Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var p1Client phase1ClientHello
	if err := json.Unmarshal(p2ClientRaw, &p1Client); err != nil {
		t.Fatalf("Phase 1 unmarshal of Phase 2 ClientHello failed: %v", err)
	}
	if p1Client.Version != Version || !slices.Equal(p1Client.Codecs, []string{"h264"}) {
		t.Fatalf("p1Client = %+v", p1Client)
	}

	p2ServerRaw, err := (ServerHello{
		Version:         Version,
		Codec:           "h264",
		IdleLossless:    true,
		TileDiff:        true,
		NetworkFeedback: true,
		QUIC:            &QUICBootstrap{Addrs: []string{"127.0.0.1:9223"}, Port: 9223, SPKISHA256: "abc", Token: "tok"},
	}).Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var p1Server phase1ServerHello
	if err := json.Unmarshal(p2ServerRaw, &p1Server); err != nil {
		t.Fatalf("Phase 1 unmarshal of Phase 2 ServerHello failed: %v", err)
	}
	if p1Server.Version != Version || p1Server.Codec != "h264" {
		t.Fatalf("p1Server = %+v", p1Server)
	}
}

func testIdleLosslessRoundTrip(t *testing.T) {
	chFalse := ClientHello{Version: Version, Codecs: []string{"h264"}}
	rawFalse, err := chFalse.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawFalse), `"idle_lossless"`) {
		t.Fatalf("expected idle_lossless=false to be omitted from %s", rawFalse)
	}

	chTrue := ClientHello{Version: Version, Codecs: []string{"h264"}, IdleLossless: true}
	rawTrue, err := chTrue.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(true) error = %v", err)
	}
	if !strings.Contains(string(rawTrue), `"idle_lossless":true`) {
		t.Fatalf("wire JSON %s missing idle_lossless:true", rawTrue)
	}
	gotClient, err := UnmarshalClientHello(rawTrue)
	if err != nil || !gotClient.IdleLossless {
		t.Fatalf("UnmarshalClientHello() = (%+v, %v), want IdleLossless=true", gotClient, err)
	}

	shFalse := ServerHello{Version: Version, Codec: "h264"}
	rawSHFalse, err := shFalse.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawSHFalse), `"idle_lossless"`) {
		t.Fatalf("expected idle_lossless=false to be omitted from %s", rawSHFalse)
	}

	shTrue := ServerHello{Version: Version, Codec: "h264", IdleLossless: true}
	rawSHTrue, err := shTrue.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(true) error = %v", err)
	}
	gotServer, err := UnmarshalServerHello(rawSHTrue)
	if err != nil || !gotServer.IdleLossless {
		t.Fatalf("UnmarshalServerHello() = (%+v, %v), want IdleLossless=true", gotServer, err)
	}
}

func testTileDiffRoundTrip(t *testing.T) {
	chFalse := ClientHello{Version: Version, Codecs: []string{"h264"}}
	rawFalse, err := chFalse.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawFalse), `"tile_diff"`) {
		t.Fatalf("expected tile_diff=false to be omitted from %s", rawFalse)
	}

	chTrue := ClientHello{Version: Version, Codecs: []string{"h264"}, IdleLossless: true, TileDiff: true}
	rawTrue, err := chTrue.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(true) error = %v", err)
	}
	if !strings.Contains(string(rawTrue), `"tile_diff":true`) {
		t.Fatalf("wire JSON %s missing tile_diff:true", rawTrue)
	}
	gotClient, err := UnmarshalClientHello(rawTrue)
	if err != nil || !gotClient.TileDiff {
		t.Fatalf("UnmarshalClientHello() = (%+v, %v), want TileDiff=true", gotClient, err)
	}

	shFalse := ServerHello{Version: Version, Codec: "h264"}
	rawSHFalse, err := shFalse.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawSHFalse), `"tile_diff"`) {
		t.Fatalf("expected tile_diff=false to be omitted from %s", rawSHFalse)
	}

	shTrue := ServerHello{Version: Version, Codec: "h264", IdleLossless: true, TileDiff: true}
	rawSHTrue, err := shTrue.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(true) error = %v", err)
	}
	gotServer, err := UnmarshalServerHello(rawSHTrue)
	if err != nil || !gotServer.TileDiff {
		t.Fatalf("UnmarshalServerHello() = (%+v, %v), want TileDiff=true", gotServer, err)
	}
}

func testNetworkFeedbackRoundTrip(t *testing.T) {
	chFalse := ClientHello{Version: Version, Codecs: []string{"h264"}}
	rawFalse, err := chFalse.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawFalse), `"network_feedback"`) {
		t.Fatalf("expected network_feedback=false to be omitted from %s", rawFalse)
	}

	chTrue := ClientHello{Version: Version, Codecs: []string{"h264"}, NetworkFeedback: true}
	rawTrue, err := chTrue.Marshal()
	if err != nil {
		t.Fatalf("ClientHello.Marshal(true) error = %v", err)
	}
	if !strings.Contains(string(rawTrue), `"network_feedback":true`) {
		t.Fatalf("wire JSON %s missing network_feedback:true", rawTrue)
	}
	gotClient, err := UnmarshalClientHello(rawTrue)
	if err != nil || !gotClient.NetworkFeedback {
		t.Fatalf("UnmarshalClientHello() = (%+v, %v), want NetworkFeedback=true", gotClient, err)
	}

	shFalse := ServerHello{Version: Version, Codec: "h264"}
	rawSHFalse, err := shFalse.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(false) error = %v", err)
	}
	if strings.Contains(string(rawSHFalse), `"network_feedback"`) {
		t.Fatalf("expected network_feedback=false to be omitted from %s", rawSHFalse)
	}

	shTrue := ServerHello{Version: Version, Codec: "h264", NetworkFeedback: true}
	rawSHTrue, err := shTrue.Marshal()
	if err != nil {
		t.Fatalf("ServerHello.Marshal(true) error = %v", err)
	}
	gotServer, err := UnmarshalServerHello(rawSHTrue)
	if err != nil || !gotServer.NetworkFeedback {
		t.Fatalf("UnmarshalServerHello() = (%+v, %v), want NetworkFeedback=true", gotServer, err)
	}
}
