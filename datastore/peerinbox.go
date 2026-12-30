package datastore

import (
	"errors"

	"github.com/flintwillow-software/opennavi/principal"
)

// ErrInboxNotFound is returned when a peer-inbox operation names an id the
// owning receiver has no seen record for. Backends wrap it so callers can
// errors.Is against the sentinel, like ErrOutboxNotFound and ErrTodoNotFound.
var ErrInboxNotFound = errors.New("datastore: peer inbox entry not found")

// SeenID is one envelope id the receiver has already processed: the dedup
// half of the receiver's state (ADR 0059 decision 2).
//
// The record is the id plus the routing facts that let the set be pruned
// against the sender's high-water mark (ADR 0071 decision 4): From names the
// sender the id belongs to and Seq is the sender's sequence for it, so a
// record at or below its sender's mark is redundant and may be dropped.
type SeenID struct {
	// ID is the envelope id, the per-message key: peer_inbox/seen/<id>.
	ID string
	// From is the sender the id belongs to.
	From principal.Ref
	// Seq is the sender's per-sender sequence number for this envelope.
	Seq uint64
}

// PeerInbox is the durable peer inbox aggregate view: the receiving half of
// the peer link's dedup and ordering state — the per-sender ordering
// high-water mark and the set of envelope ids already processed — held so a
// receiver restart RESUMES ordering instead of resetting it.
//
// It is a NEW aggregate rather than an extension of the peer outbox
// (ADR 0071 decision 1, mirroring ADR 0065 decision 4): the outbox is scoped
// on the SENDER and holds the outbound sealed envelope; the inbox is scoped on
// the RECEIVER and holds a mark plus a set of ids. Folding them would put two
// scopes on one view and let a backend claim outbox support while offering no
// durable inbox — the silent-absence failure this aggregate exists to prevent.
//
// The key space is two shapes, for the two kinds of state (ADR 0071
// decision 2):
//
//   - `peer_inbox/order/<peer>` — one key per peer, the highest sequence
//     delivered from that peer. Replace semantics is CORRECT here: a
//     high-water mark is latest-wins.
//   - `peer_inbox/seen/<id>` — one key per seen envelope id. This is the
//     per-message shape the outbox uses for a message: the ordered writer
//     coalesces BY KEY AND REPLACES, so a single whole-set key would collapse
//     distinct ids into the last one written. Per-id keys are what keep the
//     seen set a SET.
//
// Per-receiver scoping is part of the interface: owner is the first parameter
// of every method and implementations MUST scope all reads and writes to that
// identity, so two receivers sharing one backend never see each other's state.
//
// The view is mechanism, not policy. It stores and returns; it does not prune,
// order, or decide what has been delivered. The peer link decides that, and
// the high-water mark is a FLOOR it advances only at delivery (ADR 0071
// decision 6) — never a claim that a sequence was delivered.
type PeerInbox interface {
	// SaveSeen records one processed envelope id under key
	// peer_inbox/seen/<id>, replacing a record with the same id. A re-save of
	// the same id is idempotent, which is what at-least-once redelivery needs.
	SaveSeen(owner principal.Ref, rec SeenID) error
	// RemoveSeen deletes one seen id; an unknown id returns ErrInboxNotFound
	// (wrapped), never a silent success.
	RemoveSeen(owner principal.Ref, id string) error
	// LoadSeen returns the receiver's seen ids. An empty set is an empty slice
	// and no error.
	LoadSeen(owner principal.Ref) ([]SeenID, error)
	// SaveOrderHighWater records the highest sequence delivered from a peer,
	// under key peer_inbox/order/<peer>. Replace semantics is CORRECT: a
	// high-water mark is latest-wins.
	SaveOrderHighWater(owner principal.Ref, peer principal.Ref, seq uint64) error
	// LoadOrderHighWater returns the receiver's per-sender high-water marks,
	// keyed by the peer's reference string.
	LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error)
}
