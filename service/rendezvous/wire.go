package rendezvous

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// This file is the rendezvous wire (ADR 0061 decision 1): a one-byte verb, then
// length-prefixed frames — the framing /navi/presence/1 and /navi/mailbox/1
// already speak, so the relay's three surfaces interoperate and an operator can
// debug one of them the way they debug the others.
//
//	register: 0x01 <u16 scopeCount>{<scope>} <u32 ttlSecs> <name> <record>
//	          -> submit ack: one frame, [0x01] = stored, [0x00] = refused
//	query:    0x02 <scope> <name>
//	          -> each matching record as one frame, then an empty frame (end)
//
// An empty <name> means "every name in the scope"; an empty <scope> means
// "everything the relay holds". The push is synchronous — the relay acks a
// stored record — exactly as presence is, so a publisher learns at once whether
// it is listed.
//
// The codec is transport-neutral (io.Writer / io.Reader), so the relay, the
// libp2p client, and a test over net.Pipe all speak the same bytes. The frame
// length is checked against a bound BEFORE the payload is allocated, so an
// announced oversize frame is refused rather than made the reader's memory
// problem.

// Verbs and ack values on the rendezvous wire.
const (
	// VerbRegister pushes a signed record (0x01, as presence's assert).
	VerbRegister byte = 0x01
	// VerbQuery asks for records by scope and name (0x02, as presence's query).
	VerbQuery byte = 0x02

	// AckStored is the submit ack for a stored registration.
	AckStored byte = 0x01
	// AckRefused is the submit ack for a registration the relay would not hold
	// (oversize, out-of-bounds TTL, too many scopes). The publisher may fix its
	// frame and retry; the stream stays open.
	AckRefused byte = 0x00
)

// Errors reported by the codec. Callers test with errors.Is.
var (
	// ErrFrameTooLarge is a frame whose announced length exceeds the bound.
	ErrFrameTooLarge = errors.New("rendezvous: frame exceeds the maximum size")
	// ErrMalformedFrame is a frame that is not decodable, or a verb the reader
	// does not speak.
	ErrMalformedFrame = errors.New("rendezvous: malformed frame")
	// ErrTooManyScopes is a registration declaring more scopes than MaxScopes.
	ErrTooManyScopes = errors.New("rendezvous: too many scopes")
)

// Registration is one decoded register frame: the labels the publisher declared
// in the clear BESIDE the record (name, scopes, TTL) and the opaque signed blob
// itself. It is what a relay indexes and stores, and what a client sends — the
// relay reads these fields and never the record.
type Registration struct {
	// Name is the service name the publisher declared, the relay's index key.
	Name string
	// Scopes are the scopes the publisher declared it publishes to. A record
	// registered to no scope is listed to nobody.
	Scopes []string
	// TTL is how long the relay should hold the record.
	TTL time.Duration
	// Record is the signed blob, byte for byte as the publisher made it.
	Record []byte
}

// Validate reports whether a registration is one a relay may hold. It checks
// the labels and the bounds, never the record's contents — the relay does not
// parse the blob (ADR 0061 decision 3).
func (r Registration) Validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("%w: a registration needs a service name", ErrMalformedFrame)
	}
	if len(r.Scopes) > MaxScopes {
		return fmt.Errorf("%w: %d exceeds %d", ErrTooManyScopes, len(r.Scopes), MaxScopes)
	}
	if r.TTL < MinTTL || r.TTL > MaxTTL {
		return fmt.Errorf("%w: TTL %s is outside [%s, %s]", ErrMalformedFrame, r.TTL, MinTTL, MaxTTL)
	}
	if len(r.Record) == 0 || len(r.Record) > MaxRecordSize {
		return fmt.Errorf("%w: record of %d bytes is outside (0, %d]", ErrFrameTooLarge, len(r.Record), MaxRecordSize)
	}
	return nil
}

// ── frames ──────────────────────────────────────────────────────────────

// WriteFrame writes one length-prefixed frame: a 4-byte big-endian length, then
// the bytes. A nil or empty body is a legal frame — it is the end marker.
func WriteFrame(w io.Writer, body []byte) error {
	if len(body) > MaxRecordSize {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(body), MaxRecordSize)
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(body)))
	if _, err := w.Write(head[:]); err != nil {
		return fmt.Errorf("rendezvous: write frame header: %w", err)
	}
	if len(body) == 0 {
		return nil
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("rendezvous: write frame body: %w", err)
	}
	return nil
}

// ReadFrame reads one length-prefixed frame. An io.EOF at a frame boundary is
// returned as io.EOF (a clean end of stream); a nil body is the end marker.
func ReadFrame(r io.Reader) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("rendezvous: read frame header: %w", err)
	}
	n := binary.BigEndian.Uint32(head[:])
	if int(n) > MaxRecordSize {
		return nil, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, n, MaxRecordSize)
	}
	if n == 0 {
		return nil, nil
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("rendezvous: read frame body: %w", err)
	}
	return body, nil
}

// WriteString writes a string as one frame.
func WriteString(w io.Writer, s string) error { return WriteFrame(w, []byte(s)) }

// ReadString reads one frame as a string.
func ReadString(r io.Reader) (string, error) {
	b, err := ReadFrame(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// WriteStringList writes a u16-prefixed list of frames, refusing more than
// MaxScopes before any byte is written.
func WriteStringList(w io.Writer, list []string) error {
	if len(list) > MaxScopes {
		return fmt.Errorf("%w: %d exceeds %d", ErrTooManyScopes, len(list), MaxScopes)
	}
	var head [2]byte
	binary.BigEndian.PutUint16(head[:], uint16(len(list)))
	if _, err := w.Write(head[:]); err != nil {
		return fmt.Errorf("rendezvous: write scope count: %w", err)
	}
	for _, s := range list {
		if err := WriteString(w, s); err != nil {
			return err
		}
	}
	return nil
}

// ReadStringList reads a u16-prefixed list of frames. A count beyond MaxScopes
// is refused before the elements are read.
func ReadStringList(r io.Reader) ([]string, error) {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, fmt.Errorf("rendezvous: read scope count: %w", err)
	}
	count := int(binary.BigEndian.Uint16(head[:]))
	if count > MaxScopes {
		return nil, fmt.Errorf("%w: %d exceeds %d", ErrTooManyScopes, count, MaxScopes)
	}
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		s, err := ReadString(r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ── register ────────────────────────────────────────────────────────────

// WriteRegister writes a register frame: the verb, the declared scope list, the
// TTL in seconds, the declared name, and the signed record.
func WriteRegister(w io.Writer, reg Registration) error {
	if err := reg.Validate(); err != nil {
		return err
	}
	if _, err := w.Write([]byte{VerbRegister}); err != nil {
		return fmt.Errorf("rendezvous: write verb: %w", err)
	}
	if err := WriteStringList(w, reg.Scopes); err != nil {
		return err
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(reg.TTL/time.Second))
	if _, err := w.Write(ttl[:]); err != nil {
		return fmt.Errorf("rendezvous: write ttl: %w", err)
	}
	if err := WriteString(w, reg.Name); err != nil {
		return err
	}
	return WriteFrame(w, reg.Record)
}

// ReadRegisterBody reads a register frame's body, the verb already consumed. It
// refuses a frame whose labels or bounds are outside what the relay holds, so a
// relay's handler can answer a refusal rather than drop the stream.
func ReadRegisterBody(r io.Reader) (Registration, error) {
	var reg Registration
	scopes, err := ReadStringList(r)
	if err != nil {
		return reg, err
	}
	var ttl [4]byte
	if _, err := io.ReadFull(r, ttl[:]); err != nil {
		return reg, fmt.Errorf("rendezvous: read ttl: %w", err)
	}
	reg.TTL = time.Duration(binary.BigEndian.Uint32(ttl[:])) * time.Second
	name, err := ReadString(r)
	if err != nil {
		return reg, err
	}
	rec, err := ReadFrame(r)
	if err != nil {
		return reg, err
	}
	reg.Name = name
	reg.Scopes = scopes
	reg.Record = rec
	return reg, reg.Validate()
}

// WriteAck writes the register submit ack: one frame, one byte.
func WriteAck(w io.Writer, stored bool) error {
	v := AckRefused
	if stored {
		v = AckStored
	}
	return WriteFrame(w, []byte{v})
}

// ReadAck reads a register submit ack and reports whether the relay stored the
// registration. A malformed ack is an error rather than a silent success: a
// publisher that cannot tell whether it is listed has not registered.
func ReadAck(r io.Reader) (bool, error) {
	body, err := ReadFrame(r)
	if err != nil {
		return false, err
	}
	if len(body) != 1 {
		return false, fmt.Errorf("%w: ack of %d bytes", ErrMalformedFrame, len(body))
	}
	switch body[0] {
	case AckStored:
		return true, nil
	case AckRefused:
		return false, nil
	default:
		return false, fmt.Errorf("%w: unknown ack %#x", ErrMalformedFrame, body[0])
	}
}

// ── query ───────────────────────────────────────────────────────────────

// WriteQuery writes a query frame: the verb, the scope, and the name. An empty
// name means every name in the scope; an empty scope means everything.
func WriteQuery(w io.Writer, scope, name string) error {
	if _, err := w.Write([]byte{VerbQuery}); err != nil {
		return fmt.Errorf("rendezvous: write verb: %w", err)
	}
	if err := WriteString(w, scope); err != nil {
		return err
	}
	return WriteString(w, name)
}

// ReadQueryBody reads a query frame's body, the verb already consumed.
func ReadQueryBody(r io.Reader) (scope, name string, err error) {
	scope, err = ReadString(r)
	if err != nil {
		return "", "", err
	}
	name, err = ReadString(r)
	if err != nil {
		return "", "", err
	}
	return scope, name, nil
}

// ReadRecords reads a query answer: records until the empty end marker. It is
// the whole answer, so a caller cannot mistake a truncated stream for an empty
// one — a missing end marker is an error.
func ReadRecords(r io.Reader) ([][]byte, error) {
	var out [][]byte
	for {
		body, err := ReadFrame(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("rendezvous: query answer ended without an end marker")
			}
			return nil, err
		}
		if len(body) == 0 {
			return out, nil
		}
		out = append(out, body)
	}
}

// WriteEnd writes the empty end marker that terminates a query answer.
func WriteEnd(w io.Writer) error { return WriteFrame(w, nil) }

// RegistrationFor builds the register frame a publisher sends from a signed
// record: the name, scope list, and TTL it declares IN THE CLEAR beside the
// blob, plus the blob itself. The labels are taken from the record the
// publisher built (never from the blob, which the relay will not parse), and
// the TTL is derived from the record's own absolute expiry so the window the
// relay holds cannot disagree with the window the record claims.
func RegistrationFor(rec ServiceRecord, blob SignedRecord, now time.Time) (Registration, error) {
	if err := rec.Validate(); err != nil {
		return Registration{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	reg := Registration{
		Name:   strings.TrimSpace(rec.Name),
		Scopes: append([]string(nil), rec.Scopes...),
		TTL:    rec.ExpiresAt.Sub(now.UTC()),
		Record: append([]byte(nil), blob...),
	}
	if err := reg.Validate(); err != nil {
		return Registration{}, err
	}
	return reg, nil
}
