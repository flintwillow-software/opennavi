package externalbackend

import (
	"fmt"
	"sort"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// The outbox view: two maps keyed by the owning sender — one entry per message
// id (so distinct messages stay distinct), one entry per peer for the sequence
// high-water mark.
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
	if _, ok := o.b.outboxMsgs[from][id]; !ok {
		return errOutboxNotFound(from, id)
	}
	delete(o.b.outboxMsgs[from], id)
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

func errOutboxNotFound(from principal.Ref, id string) error {
	return fmt.Errorf("external-backend: peer outbox %s: %w (id %s)", from, datastore.ErrOutboxNotFound, id)
}
