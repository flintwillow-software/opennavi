package rendezvous

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

// The codec's contract: the register and query frames round-trip, the bounds
// are enforced BEFORE allocation, and a truncated answer is an error rather
// than an empty result.

func TestRegisterFrameRoundTrips(t *testing.T) {
	reg := Registration{
		Name:   "demo",
		Scopes: []string{"team/alpha", "fleet"},
		TTL:    time.Hour,
		Record: []byte(`{"r":{"v":1},"sig":"opaque"}`),
	}
	var buf bytes.Buffer
	if err := WriteRegister(&buf, reg); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The verb comes first, then the body.
	verb, err := buf.ReadByte()
	if err != nil {
		t.Fatalf("verb: %v", err)
	}
	if verb != VerbRegister {
		t.Fatalf("verb = %#x", verb)
	}
	got, err := ReadRegisterBody(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Name != reg.Name || got.TTL != reg.TTL || !bytes.Equal(got.Record, reg.Record) {
		t.Fatalf("round-trip lost facts: %+v", got)
	}
	if len(got.Scopes) != 2 || got.Scopes[0] != "team/alpha" || got.Scopes[1] != "fleet" {
		t.Fatalf("scopes = %v", got.Scopes)
	}
}

func TestRegisterAckRoundTrips(t *testing.T) {
	for _, stored := range []bool{true, false} {
		var buf bytes.Buffer
		if err := WriteAck(&buf, stored); err != nil {
			t.Fatalf("write ack: %v", err)
		}
		got, err := ReadAck(&buf)
		if err != nil {
			t.Fatalf("read ack: %v", err)
		}
		if got != stored {
			t.Fatalf("ack = %v, want %v", got, stored)
		}
	}
	// An unknown ack is an error: a publisher that cannot tell whether it is
	// listed has not registered.
	var buf bytes.Buffer
	if err := WriteFrame(&buf, []byte{0x7f}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadAck(&buf); !errors.Is(err, ErrMalformedFrame) {
		t.Fatalf("an unknown ack read as success (err = %v)", err)
	}
}

func TestQueryRoundTripsAndEndsOnTheMarker(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteQuery(&buf, "team/alpha", "demo"); err != nil {
		t.Fatalf("write query: %v", err)
	}
	if _, err := buf.ReadByte(); err != nil {
		t.Fatalf("verb: %v", err)
	}
	scope, name, err := ReadQueryBody(&buf)
	if err != nil {
		t.Fatalf("read query: %v", err)
	}
	if scope != "team/alpha" || name != "demo" {
		t.Fatalf("query = %q %q", scope, name)
	}

	// An answer is records then the empty end marker.
	var answer bytes.Buffer
	if err := WriteFrame(&answer, []byte("record-1")); err != nil {
		t.Fatalf("write record: %v", err)
	}
	if err := WriteFrame(&answer, []byte("record-2")); err != nil {
		t.Fatalf("write record: %v", err)
	}
	if err := WriteEnd(&answer); err != nil {
		t.Fatalf("write end: %v", err)
	}
	records, err := ReadRecords(&answer)
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	if len(records) != 2 || string(records[0]) != "record-1" || string(records[1]) != "record-2" {
		t.Fatalf("records = %q", records)
	}

	// A truncated answer (no end marker) is an error, not an empty result.
	var truncated bytes.Buffer
	if err := WriteFrame(&truncated, []byte("record-1")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadRecords(&truncated); err == nil {
		t.Fatal("a truncated answer read as complete")
	}
}

func TestBoundsAreEnforcedBeforeAllocation(t *testing.T) {
	// An announced oversize frame is refused from its header alone, so a
	// hostile peer cannot make the reader allocate.
	var buf bytes.Buffer
	head := []byte{0x00, 0x00, 0x40, 0x01} // 16385 bytes, one past MaxRecordSize
	buf.Write(head)
	if _, err := ReadFrame(&buf); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("an oversize frame was read (err = %v)", err)
	}

	// Writing an oversize body is refused too.
	if err := WriteFrame(io.Discard, make([]byte, MaxRecordSize+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("an oversize body was written (err = %v)", err)
	}

	// More scopes than allowed is refused before any element is read.
	var list bytes.Buffer
	list.Write([]byte{0x00, 0x41}) // 65 scopes, one past MaxScopes
	if _, err := ReadStringList(&list); !errors.Is(err, ErrTooManyScopes) {
		t.Fatalf("too many scopes were read (err = %v)", err)
	}
	if err := WriteStringList(io.Discard, make([]string, MaxScopes+1)); !errors.Is(err, ErrTooManyScopes) {
		t.Fatalf("too many scopes were written (err = %v)", err)
	}
}

func TestRegistrationValidateRefusesWhatARelayCannotHold(t *testing.T) {
	base := Registration{Name: "demo", TTL: time.Hour, Record: []byte("blob")}
	if err := base.Validate(); err != nil {
		t.Fatalf("a legal registration was refused: %v", err)
	}
	cases := map[string]Registration{
		"no name":         {TTL: time.Hour, Record: []byte("blob")},
		"no record":       {Name: "demo", TTL: time.Hour},
		"ttl too short":   {Name: "demo", TTL: time.Second, Record: []byte("blob")},
		"ttl too long":    {Name: "demo", TTL: 48 * time.Hour, Record: []byte("blob")},
		"record too big":  {Name: "demo", TTL: time.Hour, Record: make([]byte, MaxRecordSize+1)},
		"too many scopes": {Name: "demo", TTL: time.Hour, Record: []byte("blob"), Scopes: make([]string, MaxScopes+1)},
	}
	for name, reg := range cases {
		if err := reg.Validate(); err == nil {
			t.Fatalf("%s: a registration the relay cannot hold validated", name)
		}
	}
}

func TestEmptyNameAndScopeAreLegalQueryLabels(t *testing.T) {
	// An empty name means "every name in the scope" and an empty scope means
	// "everything the relay holds" — both are legal, and the codec must carry
	// them rather than treat an empty frame as a terminator.
	var buf bytes.Buffer
	if err := WriteQuery(&buf, "", ""); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := buf.ReadByte(); err != nil {
		t.Fatalf("verb: %v", err)
	}
	scope, name, err := ReadQueryBody(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if scope != "" || name != "" {
		t.Fatalf("query = %q %q", scope, name)
	}
}
