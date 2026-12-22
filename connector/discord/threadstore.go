package discord

import (
	"database/sql"
	"fmt"
	"sync"
	"time"
)

// ── the persisted thread→thought mapping (NAVI-726 d6) ──────────────────
//
// A Discord conversation arrives as a sequence of MESSAGES, but the work it
// represents is ONE thread: the first message opens it, later messages continue
// it, and /end closes it. This store is the mapping from a thread's identity to
// the thought carrying that conversation, and it is deliberately NOT the
// seen-set next door: the seen-set dedupes redelivered MESSAGES and is keyed on
// the message id, while this store remembers the CONVERSATION and is keyed on
// the subscription together with the thread. Collapsing the two would make the second message of a thread look
// like a duplicate of the first.
//
// Like the seen-set it is a SQLite table shared with the navi's session DB when
// a state store is wired, and an in-memory map otherwise. The difference in
// consequence is worth stating: without a state store, a restart forgets which
// thought carries a thread, and the deterministic thought id is again the
// backstop (the reopened row is remembered only as long as the process).

// The two states a thread row can be in. threadClosed is written by /end, via
// CloseAwaiting; it is what makes the NEXT message in the thread start a fresh
// conversation instead of routing into a finished thought.
const (
	threadOpen   = "open"
	threadClosed = "closed"
)

// threadDB is the slice of *sql.DB this store uses. It is an interface so the
// store can be exercised without a real database; the concrete *sql.DB
// satisfies it.
type threadDB interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// threadRow is what the store knows about one thread. Status is the row's own
// state, not the thought's: a row can say "open" while the thought has moved on
// for an unrelated reason, which is a state this connector does not try to
// reconcile (there is no idle sweep in stage 2 — NAVI-726 defers it).
type threadRow struct {
	ThoughtID string
	Status    string
}

// threadStore maps (subscription, guild, channel, thread) to the thought
// carrying that conversation.
type threadStore struct {
	db  threadDB
	mu  sync.Mutex
	mem map[string]threadRow
}

func newThreadStore(db threadDB) (*threadStore, error) {
	s := &threadStore{db: db, mem: map[string]threadRow{}}
	if db != nil {
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS discord_thread_thoughts (
			subscription TEXT NOT NULL,
			guild_id TEXT NOT NULL,
			channel_id TEXT NOT NULL,
			thread_id TEXT NOT NULL,
			thought_id TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			status TEXT NOT NULL,
			closed_at DATETIME,
			PRIMARY KEY (subscription, guild_id, channel_id, thread_id)
		)`); err != nil {
			return nil, fmt.Errorf("discord: create discord_thread_thoughts: %w", err)
		}
	}
	return s, nil
}

// threadKey is the in-memory key. The subscription comes first, so the same
// (guild, channel, thread) reached by two subscriptions is two conversations.
// NUL separates the parts so that a guild, channel and thread id containing a
// space (or any other printable byte) cannot collide with a different quad.
func threadKey(sub, guild, channel, thread string) string {
	return sub + "\x00" + guild + "\x00" + channel + "\x00" + thread
}

// threadThought reports the thought carrying a thread and whether the store
// knows it. A read failure reports false, exactly as the seen-set's has does: an
// unreadable mapping means the deterministic thought id has to do the
// deduping, not that the message should be dropped. A nil store (no Start) is
// simply an empty one.
func (s *threadStore) threadThought(sub, guild, channel, thread string) (threadRow, bool) {
	if s == nil {
		return threadRow{}, false
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		row, ok := s.mem[threadKey(sub, guild, channel, thread)]
		return row, ok
	}
	var row threadRow
	err := s.db.QueryRow(
		`SELECT thought_id, status FROM discord_thread_thoughts WHERE subscription = ? AND guild_id = ? AND channel_id = ? AND thread_id = ?`,
		sub, guild, channel, thread).Scan(&row.ThoughtID, &row.Status)
	if err != nil {
		return threadRow{}, false
	}
	return row, true
}

// putThreadThought records (or re-points) the thought carrying a thread and
// marks the thread open. A write failure is swallowed, for the seen-set's
// reason: the deterministic id still collides on the queue, so the worst case is
// a repeat that is refused rather than a duplicate thought.
func (s *threadStore) putThreadThought(sub, guild, channel, thread, thoughtID string, at time.Time) {
	if s == nil {
		return
	}
	if s.db == nil {
		s.mu.Lock()
		s.mem[threadKey(sub, guild, channel, thread)] = threadRow{ThoughtID: thoughtID, Status: threadOpen}
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(`INSERT INTO discord_thread_thoughts (subscription, guild_id, channel_id, thread_id, thought_id, created_at, status, closed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
		ON CONFLICT (subscription, guild_id, channel_id, thread_id)
		DO UPDATE SET thought_id = excluded.thought_id, created_at = excluded.created_at, status = excluded.status, closed_at = NULL`,
		sub, guild, channel, thread, thoughtID, at.UTC().Format(time.RFC3339Nano), threadOpen)
}

// closeThreadThought marks a thread closed after its thought was closed. The
// write failure is swallowed for the same reason putThreadThought's is: the
// worst case is that the next message routes into a thought that is already
// finished, which RouteMessage refuses rather than corrupting anything.
func (s *threadStore) closeThreadThought(sub, guild, channel, thread string, at time.Time) {
	if s == nil {
		return
	}
	if s.db == nil {
		s.mu.Lock()
		if row, ok := s.mem[threadKey(sub, guild, channel, thread)]; ok {
			row.Status = threadClosed
			s.mem[threadKey(sub, guild, channel, thread)] = row
		}
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(
		`UPDATE discord_thread_thoughts SET status = ?, closed_at = ? WHERE subscription = ? AND guild_id = ? AND channel_id = ? AND thread_id = ?`,
		threadClosed, at.UTC().Format(time.RFC3339Nano), sub, guild, channel, thread)
}
