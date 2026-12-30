package inmem

import (
	"sort"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// The reference backend keeps the peer inbox as two maps keyed by the owning
// receiver, mirroring the contract's two key spaces: one entry per seen
// envelope id (so the set stays a set), one entry per peer for the ordering
// high-water mark. The per-id map is what keeps distinct ids distinct — a
// single entry per receiver would collapse them (ADR 0071 decision 2).

type inbox struct{ b *Backend }

func (i inbox) SaveSeen(owner principal.Ref, rec datastore.SeenID) error {
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	if i.b.inboxSeen[owner] == nil {
		i.b.inboxSeen[owner] = map[string]datastore.SeenID{}
	}
	i.b.inboxSeen[owner][rec.ID] = rec
	return nil
}

func (i inbox) RemoveSeen(owner principal.Ref, id string) error {
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	seen := i.b.inboxSeen[owner]
	if _, ok := seen[id]; !ok {
		return notFoundInbox(owner, id)
	}
	delete(seen, id)
	return nil
}

func (i inbox) LoadSeen(owner principal.Ref) ([]datastore.SeenID, error) {
	i.b.mu.RLock()
	defer i.b.mu.RUnlock()
	out := make([]datastore.SeenID, 0, len(i.b.inboxSeen[owner]))
	for _, rec := range i.b.inboxSeen[owner] {
		out = append(out, rec)
	}
	// Id order, so the result is stable rather than map-iteration dependent.
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (i inbox) SaveOrderHighWater(owner, peer principal.Ref, seq uint64) error {
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	if i.b.inboxOrder[owner] == nil {
		i.b.inboxOrder[owner] = map[string]uint64{}
	}
	i.b.inboxOrder[owner][peer.String()] = seq
	return nil
}

func (i inbox) LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error) {
	i.b.mu.RLock()
	defer i.b.mu.RUnlock()
	out := make(map[string]uint64, len(i.b.inboxOrder[owner]))
	for peer, seq := range i.b.inboxOrder[owner] {
		out[peer] = seq
	}
	return out, nil
}
