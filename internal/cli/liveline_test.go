package cli

import (
	"bytes"
	"testing"
)

func TestLiveLineNonTerminalAppendsLines(t *testing.T) {
	var buf bytes.Buffer
	live := newLiveLine(&buf)
	live.Status("one")
	live.Status("two")
	if got, want := buf.String(), "one\ntwo\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestLiveLineTerminalRewritesAndPreservesOtherOutput(t *testing.T) {
	var buf bytes.Buffer
	live := &liveLine{w: &buf, tty: true}
	live.Status("one")
	live.Status("two")
	live.Write([]byte("other\n"))
	live.Status("three")
	want := "\r\x1b[2Kone\r\x1b[2Ktwo\nother\n\r\x1b[2Kthree"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
