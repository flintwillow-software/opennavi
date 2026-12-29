package inmem

import (
	"sort"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// The reference backend keeps the peer outbox as two maps keyed by the owning
// sender, mirroring the contract's two key spaces: one entry per message id,
// one entry per peer for the sequence high-water mark. The per-message map is
// what makes distinct messages distinct — a single entry per sender would
// collapse them (ADR 0046 decision 7).

type outbox struct{ b *Backend }

func (o outbox) SavePending(from principal.Ref, rec datastore.PeerOutboxRecord) error {
	o.b.mu.Lock()
	defer o.b.mu.Unlock()
	if o.b.outboxMsgs[from] == nil {
		o.b.outboxMsgs[from] = map[string]datastore.PeerOutboxRecord{}
	}
	rec.Sealed = append([]byte(nil), rec.Sealed...)
	o.b.outboxMsgs[from][rec.ID] = rec
	return nil
}

func (o outbox) RemovePending(from principal.Ref, id string) error {
	o.b.mu.Lock()
	defer o.b.mu.Unlock()
	msgs := o.b.outboxMsgs[from]
	if _, ok := msgs[id]; !ok {
		return notFoundOutbox(from, id)
	}
	delete(msgs, id)
	return nil
}

func (o outbox) LoadPending(from principal.Ref) ([]datastore.PeerOutboxRecord, error) {
	o.b.mu.RLock()
	defer o.b.mu.RUnlock()
	out := make([]datastore.PeerOutboxRecord, 0, len(o.b.outboxMsgs[from]))
	for _, rec := range o.b.outboxMsgs[from] {
		rec.Sealed = append([]byte(nil), rec.Sealed...)
		out = append(out, rec)
	}
	// Oldest SentAt first, the order a resend wants. Ties (equal instants)
	// fall back to id so the order is stable rather than map-iteration
	// dependent.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].SentAt.Equal(out[j].SentAt) {
			return out[i].SentAt.Before(out[j].SentAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o outbox) SaveSeqHighWater(from, peer principal.Ref, seq uint64) error {
	o.b.mu.Lock()
	defer o.b.mu.Unlock()
	if o.b.outboxSeqs[from] == nil {
		o.b.outboxSeqs[from] = map[string]uint64{}
	}
	o.b.outboxSeqs[from][peer.String()] = seq
	return nil
}

func (o outbox) LoadSeqHighWater(from principal.Ref) (map[string]uint64, error) {
	o.b.mu.RLock()
	defer o.b.mu.RUnlock()
	out := make(map[string]uint64, len(o.b.outboxSeqs[from]))
	for peer, seq := range o.b.outboxSeqs[from] {
		out[peer] = seq
	}
	return out, nil
}
