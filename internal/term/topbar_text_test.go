package term_test

import (
	"bytes"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestTopBarURLNormalization(t *testing.T) {
	bar := term.NewTopBar(&bytes.Buffer{})

	cases := []struct {
		input string
		want  string
	}{
		{input: "http://127.0.0.1:9000/a", want: "http://127.0.0.1:9000/a"},
		{input: "127.0.0.1:8080/test", want: "http://127.0.0.1:8080/test"},
		{input: "localhost:3000", want: "http://localhost:3000"},
		{input: "about:blank", want: "about:blank"},
		{input: "golang.org", want: "https://golang.org"},
	}
	for _, tc := range cases {
		bar.SetFocus(term.FocusAddressBar)
		bar.InsertText(tc.input)
		res := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter"})
		if !res.Submitted || res.SubmitURL != tc.want {
			t.Fatalf("submit(%q) = %+v, want %q", tc.input, res, tc.want)
		}
	}
}
