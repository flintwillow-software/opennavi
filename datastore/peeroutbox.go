package datastore

import (
	"errors"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
)

// ErrOutboxNotFound is returned when a peer-outbox operation names an id the
// owning sender has no pending message for. Backends wrap it so callers can
// errors.Is against the sentinel, like ErrTodoNotFound and ErrNoteNotFound.
var ErrOutboxNotFound = errors.New("datastore: peer outbox entry not found")

// PeerOutboxRecord is one pending peer message: the sealed envelope a sender
// is holding until the recipient acknowledges it.
//
// The record is deliberately opaque apart from the routing facts. Sealed is
// the signed-then-sealed envelope VERBATIM — a resend must reuse the same
// bytes, the same ID, and the same Seq, because the receiver dedupes by id
// and orders by seq; re-sealing on the way out would change the message the
// receiver already knows how to recognise (ADR 0059 decision 3, ADR 0046
// decision 7).
//
// There is no From field: the owning sender is the first parameter of every
// method, exactly as ToolState scopes on the navi id. That is what keeps two
// senders sharing one backend from seeing each other's mail.
type PeerOutboxRecord struct {
	// ID is the envelope id, stable across resends. It is the per-message
	// key: peer_outbox/<id>.
	ID string
	// To is the recipient principal the message is addressed to.
	To principal.Ref
	// Sealed is the envelope as it will go on the wire, stored verbatim.
	Sealed []byte
	// Seq is the sender's per-recipient sequence number for this message.
	Seq uint64
	// SentAt is when the sender first staged the message; LoadPending orders
	// by it (oldest first).
	SentAt time.Time
	// ExpiresAt is the sender-set outer bound on retry (ADR 0046 decision 6):
	// past this instant the message is given up on. The store carries it, it
	// does not interpret it — expiry policy belongs to the peer link.
	ExpiresAt time.Time
}

// PeerOutbox is the durable peer outbox aggregate view: the messages a navi
// has sent but not yet had acknowledged, held until they can be resent or
// expire.
//
// It is a NEW aggregate rather than an extension of tool state (ADR 0046
// decision 7, ADR 0059 decision 3) for a reason the key space makes concrete:
// tool state is a replacement aggregate staged on ONE key per navi, and the
// ordered writer coalesces by key and replaces — so an outbox message hung on
// it would collapse into the last one written. Here each message is its own
// key, `peer_outbox/<id>`, so distinct messages never coalesce.
//
// Per-sender scoping is part of the interface: from is the first parameter of
// every method and implementations MUST scope all reads and writes to that
// identity.
//
// The view is mechanism, not policy. It stores and returns; it does not drop
// expired records, retry, or dedupe. The peer link decides what is due.
type PeerOutbox interface {
	// SavePending stores one message under key peer_outbox/<id>, replacing a
	// record with the same id (a resend of the same message is idempotent).
	SavePending(from principal.Ref, rec PeerOutboxRecord) error
	// RemovePending deletes the message with the given id; an unknown id
	// returns ErrOutboxNotFound (wrapped), never a silent success.
	RemovePending(from principal.Ref, id string) error
	// LoadPending returns the sender's pending messages, oldest SentAt
	// first. An empty outbox is an empty slice and no error.
	LoadPending(from principal.Ref) ([]PeerOutboxRecord, error)
	// SaveSeqHighWater records the highest sequence number the sender has
	// used with a peer, under key peer_outbox/seq/<peer>. Replace semantics
	// is CORRECT here — a high-water mark is latest-wins, unlike a message.
	SaveSeqHighWater(from principal.Ref, peer principal.Ref, seq uint64) error
	// LoadSeqHighWater returns the sender's per-peer high-water marks, keyed
	// by the peer's reference string.
	LoadSeqHighWater(from principal.Ref) (map[string]uint64, error)
}
