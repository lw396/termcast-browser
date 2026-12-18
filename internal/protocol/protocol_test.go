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
