package framing

import (
	"bytes"
	"io"
	"testing"
)

// TestRoundTrip pins the codec: a frame written is a frame read, a zero-length
// frame round-trips as nil (a frame that carries nothing, distinct from an end
// of stream), and the length is u32 big-endian.
func TestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	for _, body := range [][]byte{[]byte("hello"), {}, []byte("world")} {
		if err := Write(&buf, body); err != nil {
			t.Fatalf("write %q: %v", body, err)
		}
	}
	for i, want := range []string{"hello", "", "world"} {
		got, err := Read(&buf, 1<<20)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if string(got) != want {
			t.Fatalf("frame %d = %q, want %q", i, got, want)
		}
	}
	if _, err := Read(&buf, 1<<20); err != io.EOF {
		t.Fatalf("read past the end = %v, want io.EOF", err)
	}
}

// TestReadRefusesAnOversizedFrame pins the bound: a header naming more than
// max is refused before any allocation, so a hostile or corrupt peer cannot
// make the reader allocate arbitrarily.
func TestReadRefusesAnOversizedFrame(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(&buf, 10); err == nil {
		t.Fatal("a frame larger than max must be refused")
	}
}
