package sqlite

import (
	"database/sql"
	"fmt"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// InboxStore implements the datastore.PeerInbox view on SQLite
// (migration 24): the durable peer inbox, in the same database as the
// thoughts and tool state. Per-receiver scoping is enforced here — every query
// is filtered on navi_id, so two receivers sharing one DB never see each
// other's dedup or ordering state.
//
// Two tables, one per key space: peer_inbox_seen is one row per seen id (the
// primary key (navi_id, id) is what stops the ordered writer's coalescing from
// collapsing the set — ADR 0071 decision 2), and peer_inbox_order is one row
// per peer for the ordering high-water mark.
type InboxStore struct {
	db *sql.DB
}

// NewInboxStore builds the peer-inbox store over an existing connection
// (migrations must already be applied via Open/OpenDB).
func NewInboxStore(db *sql.DB) (*InboxStore, error) {
	if err := migrate(db); err != nil {
		return nil, err
	}
	return &InboxStore{db: db}, nil
}

// SaveSeen upserts one seen-id row, keyed (navi_id, id). A re-save of the same
// id is idempotent, which is what at-least-once redelivery needs.
func (s *InboxStore) SaveSeen(owner principal.Ref, rec datastore.SeenID) error {
	_, err := s.db.Exec(`
		INSERT INTO peer_inbox_seen (navi_id, id, peer, seq)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(navi_id, id) DO UPDATE SET
			peer = excluded.peer,
			seq = excluded.seq`,
		owner.String(), rec.ID, rec.From.String(), rec.Seq)
	if err != nil {
		return fmt.Errorf("sqlite: save peer inbox seen %s/%s: %w", owner, rec.ID, err)
	}
	return nil
}

// RemoveSeen deletes one seen-id row; an unknown id is ErrInboxNotFound
// (wrapped), never a silent success.
func (s *InboxStore) RemoveSeen(owner principal.Ref, id string) error {
	res, err := s.db.Exec(`DELETE FROM peer_inbox_seen WHERE navi_id = ? AND id = ?`, owner.String(), id)
	if err != nil {
		return fmt.Errorf("sqlite: remove peer inbox seen %s/%s: %w", owner, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: remove peer inbox seen %s/%s: %w", owner, id, err)
	}
	if n == 0 {
		return notFoundInbox(owner, id)
	}
	return nil
}

// LoadSeen returns the receiver's seen ids, ordered by id.
func (s *InboxStore) LoadSeen(owner principal.Ref) ([]datastore.SeenID, error) {
	rows, err := s.db.Query(`
		SELECT id, peer, seq
		FROM peer_inbox_seen WHERE navi_id = ?
		ORDER BY id`, owner.String())
	if err != nil {
		return nil, fmt.Errorf("sqlite: load peer inbox seen %s: %w", owner, err)
	}
	defer rows.Close()

	out := []datastore.SeenID{}
	for rows.Next() {
		var (
			rec  datastore.SeenID
			peer string
		)
		if err := rows.Scan(&rec.ID, &peer, &rec.Seq); err != nil {
			return nil, fmt.Errorf("sqlite: scan peer inbox seen row: %w", err)
		}
		if peer != "" {
			from, err := principal.ParseLegacy(peer)
			if err != nil {
				return nil, fmt.Errorf("sqlite: peer inbox %s: sender: %w", rec.ID, err)
			}
			rec.From = from
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SaveOrderHighWater upserts one per-peer ordering mark, keyed (navi_id, peer).
// Replace semantics is correct for a high-water mark.
func (s *InboxStore) SaveOrderHighWater(owner, peer principal.Ref, seq uint64) error {
	_, err := s.db.Exec(`
		INSERT INTO peer_inbox_order (navi_id, peer, seq)
		VALUES (?, ?, ?)
		ON CONFLICT(navi_id, peer) DO UPDATE SET seq = excluded.seq`,
		owner.String(), peer.String(), seq)
	if err != nil {
		return fmt.Errorf("sqlite: save peer inbox order %s/%s: %w", owner, peer, err)
	}
	return nil
}

// LoadOrderHighWater returns the receiver's per-sender marks, keyed by peer
// reference string.
func (s *InboxStore) LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error) {
	rows, err := s.db.Query(`SELECT peer, seq FROM peer_inbox_order WHERE navi_id = ?`, owner.String())
	if err != nil {
		return nil, fmt.Errorf("sqlite: load peer inbox order %s: %w", owner, err)
	}
	defer rows.Close()

	out := map[string]uint64{}
	for rows.Next() {
		var peer string
		var seq uint64
		if err := rows.Scan(&peer, &seq); err != nil {
			return nil, fmt.Errorf("sqlite: scan peer inbox order: %w", err)
		}
		out[peer] = seq
	}
	return out, rows.Err()
}

func notFoundInbox(owner principal.Ref, id string) error {
	return fmt.Errorf("sqlite: peer inbox %s: %w (id %s)", owner, datastore.ErrInboxNotFound, id)
}
