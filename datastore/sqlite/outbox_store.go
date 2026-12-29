package sqlite

import (
	"database/sql"
	"fmt"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// OutboxStore implements the datastore.PeerOutbox view on SQLite
// (migration 23): the durable peer outbox, in the same database as the
// thoughts and tool state. Per-sender scoping is enforced here — every query
// is filtered on navi_id, so two senders sharing one DB never see each other's
// mail.
//
// Two tables, one per key space: peer_outbox is one row per message (the
// primary key (navi_id, id) is what stops the ordered writer's coalescing from
// collapsing distinct messages — ADR 0046 decision 7), and peer_outbox_seq is
// one row per peer for the sequence high-water mark.
type OutboxStore struct {
	db *sql.DB
}

// NewOutboxStore builds the peer-outbox store over an existing connection
// (migrations must already be applied via Open/OpenDB).
func NewOutboxStore(db *sql.DB) (*OutboxStore, error) {
	if err := migrate(db); err != nil {
		return nil, err
	}
	return &OutboxStore{db: db}, nil
}

// SavePending upserts one message row, keyed (navi_id, id). Sealed bytes are
// stored as-is: they are already ciphertext sealed to the recipient.
func (s *OutboxStore) SavePending(from principal.Ref, rec datastore.PeerOutboxRecord) error {
	_, err := s.db.Exec(`
		INSERT INTO peer_outbox (navi_id, id, peer, seq, sealed, sent_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(navi_id, id) DO UPDATE SET
			peer = excluded.peer,
			seq = excluded.seq,
			sealed = excluded.sealed,
			sent_at = excluded.sent_at,
			expires_at = excluded.expires_at`,
		from.String(), rec.ID, rec.To.String(), rec.Seq, rec.Sealed,
		formatTime(rec.SentAt), formatTime(rec.ExpiresAt))
	if err != nil {
		return fmt.Errorf("sqlite: save peer outbox %s/%s: %w", from, rec.ID, err)
	}
	return nil
}

// RemovePending deletes one message row; an unknown id is ErrOutboxNotFound
// (wrapped), never a silent success.
func (s *OutboxStore) RemovePending(from principal.Ref, id string) error {
	res, err := s.db.Exec(`DELETE FROM peer_outbox WHERE navi_id = ? AND id = ?`, from.String(), id)
	if err != nil {
		return fmt.Errorf("sqlite: remove peer outbox %s/%s: %w", from, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: remove peer outbox %s/%s: %w", from, id, err)
	}
	if n == 0 {
		return notFoundOutbox(from, id)
	}
	return nil
}

// LoadPending returns the sender's pending messages, oldest sent_at first.
func (s *OutboxStore) LoadPending(from principal.Ref) ([]datastore.PeerOutboxRecord, error) {
	rows, err := s.db.Query(`
		SELECT id, peer, seq, sealed, sent_at, expires_at
		FROM peer_outbox WHERE navi_id = ?
		ORDER BY sent_at, id`, from.String())
	if err != nil {
		return nil, fmt.Errorf("sqlite: load peer outbox %s: %w", from, err)
	}
	defer rows.Close()

	out := []datastore.PeerOutboxRecord{}
	for rows.Next() {
		rec, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanOutbox(rows *sql.Rows) (datastore.PeerOutboxRecord, error) {
	var (
		rec                 datastore.PeerOutboxRecord
		to, sentAt, expires string
	)
	if err := rows.Scan(&rec.ID, &to, &rec.Seq, &rec.Sealed, &sentAt, &expires); err != nil {
		return datastore.PeerOutboxRecord{}, fmt.Errorf("sqlite: scan peer outbox row: %w", err)
	}
	parsedTo, err := principal.ParseLegacy(to)
	if err != nil {
		return datastore.PeerOutboxRecord{}, fmt.Errorf("sqlite: peer outbox %s: recipient: %w", rec.ID, err)
	}
	rec.To = parsedTo
	if rec.SentAt, err = parseTime(sentAt); err != nil {
		return datastore.PeerOutboxRecord{}, err
	}
	if rec.ExpiresAt, err = parseTime(expires); err != nil {
		return datastore.PeerOutboxRecord{}, err
	}
	return rec, nil
}

// SaveSeqHighWater upserts one per-peer mark, keyed (navi_id, peer). Replace
// semantics is correct for a high-water mark.
func (s *OutboxStore) SaveSeqHighWater(from, peer principal.Ref, seq uint64) error {
	_, err := s.db.Exec(`
		INSERT INTO peer_outbox_seq (navi_id, peer, seq)
		VALUES (?, ?, ?)
		ON CONFLICT(navi_id, peer) DO UPDATE SET seq = excluded.seq`,
		from.String(), peer.String(), seq)
	if err != nil {
		return fmt.Errorf("sqlite: save peer outbox seq %s/%s: %w", from, peer, err)
	}
	return nil
}

// LoadSeqHighWater returns the sender's per-peer marks, keyed by peer
// reference string.
func (s *OutboxStore) LoadSeqHighWater(from principal.Ref) (map[string]uint64, error) {
	rows, err := s.db.Query(`SELECT peer, seq FROM peer_outbox_seq WHERE navi_id = ?`, from.String())
	if err != nil {
		return nil, fmt.Errorf("sqlite: load peer outbox seq %s: %w", from, err)
	}
	defer rows.Close()

	out := map[string]uint64{}
	for rows.Next() {
		var peer string
		var seq uint64
		if err := rows.Scan(&peer, &seq); err != nil {
			return nil, fmt.Errorf("sqlite: scan peer outbox seq: %w", err)
		}
		out[peer] = seq
	}
	return out, rows.Err()
}

func notFoundOutbox(from principal.Ref, id string) error {
	return fmt.Errorf("sqlite: peer outbox %s: %w (id %s)", from, datastore.ErrOutboxNotFound, id)
}
