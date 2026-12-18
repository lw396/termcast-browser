package protocol

import "testing"

func TestControlMessageRoundTrip(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeWorkspaceState,
		WorkspaceState: &WorkspaceState{
			FocusedPageID: "page-1",
			Pages: []PageSummary{
				{
					PageID: "page-1",
					Space:  "user",
					Kind:   WorkspaceUser,
					Title:  "Example",
					URL:    "https://example.com",
					Width:  1280,
					Height: 800,
				},
			},
		},
	}

	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}

	if got.Type != orig.Type {
		t.Fatalf("Type = %q, want %q", got.Type, orig.Type)
	}
	if got.WorkspaceState == nil || got.WorkspaceState.FocusedPageID != "page-1" {
		t.Fatalf("WorkspaceState = %+v, want FocusedPageID=page-1", got.WorkspaceState)
	}
	if len(got.WorkspaceState.Pages) != 1 || got.WorkspaceState.Pages[0] != orig.WorkspaceState.Pages[0] {
		t.Fatalf("Pages = %+v, want %+v", got.WorkspaceState.Pages, orig.WorkspaceState.Pages)
	}
}

func TestHelloRoundTrip(t *testing.T) {
	t.Run("ClientHello", func(t *testing.T) {
		orig := ClientHello{
			Version: Version,
			Viewport: Viewport{
				Width:             1440,
				Height:            900,
				DeviceScaleFactor: 2,
			},
			Codecs: []string{"h264", "vp8"},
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
	})

	t.Run("ServerHello", func(t *testing.T) {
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
	})
}
