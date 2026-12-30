package datastore

import (
	"errors"
	"sync"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// ErrUnbound is returned by a view used before its handle was bound to an
// active backend. Assembly binds every claimed handle, so this is only
// reachable when a view is taken and used with no candidate to resolve to.
var ErrUnbound = errors.New("datastore: no active backend bound")

// Datastore is the stable handle a consumer holds. It is created at
// declaration and bound to the active backend at assembly, so a
// component's view survives a backend swap at runtime. Handles are views,
// not backends (ADR 0011 decision 4): the handle never names a concrete
// implementation and never leaks one to the consumer.
type Datastore struct {
	mu        sync.RWMutex
	backend   Backend
	thoughts  Thoughts
	toolState ToolState
	memory    Memory
	outbox    PeerOutbox
	inbox     PeerInbox
	writer    *Writer
	writerCfg WriterConfig
	claimed   bool
}

// NewDatastore returns an unbound handle. It takes no backend: which
// backend serves it is a runtime decision made at assembly.
func NewDatastore() *Datastore { return &Datastore{} }

// Bind resolves the handle to the active backend's views. Assembly calls
// it once, after Resolve and Open. It also builds the ordered writer and
// wraps the tool-state view in the RAM-first layer (NAVI-374): mutations
// land in memory and stage writes on the writer, which persists through the
// bound backend asynchronously — backend-agnostic (fs, sqlite, inmem).
func (d *Datastore) Bind(b Backend) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.backend = b
	w := NewWriter(d.writerCfg)
	w.SetBackend(b)
	d.writer = w
	d.thoughts = newThoughtsRAM(b.Thoughts(), w.Submit)
	d.memory = b.Memory()
	d.toolState = newToolStateRAM(b.ToolState(), w.Submit)
	d.outbox = b.Outbox()
	d.inbox = b.Inbox()
}

// SetWriterConfig configures the ordered writer. It must be called before
// Bind to take effect.
func (d *Datastore) SetWriterConfig(cfg WriterConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writerCfg = cfg
}

// Submit queues a write on the ordered writer and returns immediately; a
// slow backend never blocks the producer.
func (d *Datastore) Submit(op Write) {
	d.mu.RLock()
	w := d.writer
	d.mu.RUnlock()
	if w != nil {
		w.Submit(op)
	}
}

// SubmitSync queues a write and waits for it to be applied, ordered after
// everything queued before it. It is the durability path (park checkpoints,
// deletes).
func (d *Datastore) SubmitSync(op Write) error {
	d.mu.RLock()
	w := d.writer
	d.mu.RUnlock()
	if w == nil {
		return ErrUnbound
	}
	return w.SubmitSync(op)
}

// SubmitTranscript stages a thought's transcript for asynchronous
// persistence through the lazy-transcript layer (NAVI-377): the written
// body is materialized in RAM immediately — readers see it before the
// writer drains — and the write is queued on the ordered writer. Transcripts
// get no synchronous exception (ADR 0011 decision 6): a hard kill may lose
// the unflushed tail.
func (d *Datastore) SubmitTranscript(thoughtID string, entries []Entry) {
	d.mu.RLock()
	th := d.thoughts
	d.mu.RUnlock()
	if th != nil {
		th.SaveTranscript(thoughtID, entries)
	}
}

// StartWriter launches the ordered writer's drain goroutine, returning a
// stop function that drains once more. A no-op before Bind.
func (d *Datastore) StartWriter() func() {
	d.mu.RLock()
	w := d.writer
	d.mu.RUnlock()
	if w == nil {
		return func() {}
	}
	return w.Start()
}

// FlushWrites drains every pending write now and returns the first error.
// Tests and shutdown use it; the runtime relies on the writer's cadence.
func (d *Datastore) FlushWrites() error {
	d.mu.RLock()
	w := d.writer
	d.mu.RUnlock()
	if w == nil {
		return nil
	}
	return w.Flush()
}

// Bound reports whether a backend is bound.
func (d *Datastore) Bound() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.backend != nil
}

// Claimed reports whether any view has been requested from the handle.
// Assembly uses it to tell "no datastore is declared and nobody wants
// one" from "a consumer holds a handle that has nothing to bind to": the
// latter fails at Run.
func (d *Datastore) Claimed() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.claimed
}

// Thoughts returns the thought/transcript view. Calling it claims the
// handle.
func (d *Datastore) Thoughts() Thoughts {
	d.claim()
	return thoughtsHandle{d}
}

// Stateful returns the stateful tool state view. Calling it claims the
// handle. A tool factory takes this at construction:
//
//	todo.Tools(naviID, ds.Stateful())
func (d *Datastore) Stateful() ToolState {
	d.claim()
	return toolStateHandle{d}
}

// Memory returns the memory view. Calling it claims the handle.
func (d *Datastore) Memory() Memory {
	d.claim()
	return memoryHandle{d}
}

// Outbox returns the durable peer outbox view. Calling it claims the handle.
//
// Unlike tool state it is NOT wrapped in a RAM-first layer: the peer link
// already holds the pending messages in memory (it must, to retry them on its
// own cadence), so the view is the persistence mechanism beneath that
// in-memory queue rather than the read path (ADR 0046 decision 7).
func (d *Datastore) Outbox() PeerOutbox {
	d.claim()
	return peerOutboxHandle{d}
}

// Inbox returns the durable peer inbox view. Calling it claims the handle.
//
// Like the outbox it is NOT wrapped in a RAM-first layer: the peer link
// already holds the receiver's dedup and ordering state in memory (it must, to
// order on the hot path), so the view is the persistence mechanism beneath
// that state rather than the read path (ADR 0071).
func (d *Datastore) Inbox() PeerInbox {
	d.claim()
	return peerInboxHandle{d}
}

// VectorStore returns the active backend's optional vector index, or nil when
// it has none (ADR 0040 decision 7).
//
// It is discovered by assertion rather than declared as part of Backend,
// because a vector index is a capability a backend may add rather than
// something every backend must have — the in-memory and filesystem backends
// have no reason to implement one, and requiring it would turn "this backend
// cannot do vectors" into a compile error instead of a runtime question. A nil
// result is a supported configuration, not a failure: the archive is then
// keyword-only (decision 2).
func (d *Datastore) VectorStore() VectorStore {
	d.mu.RLock()
	b := d.backend
	d.mu.RUnlock()
	if b == nil {
		return nil
	}
	if vs, ok := b.(VectorStore); ok {
		return vs
	}
	// A backend that exposes vectors through its own accessor (sqlite does)
	// rather than by satisfying the interface directly.
	if p, ok := b.(interface{ VectorStore() VectorStore }); ok {
		return p.VectorStore()
	}
	return nil
}

// ResidentTranscripts reports how many transcript bodies the lazy-transcript
// layer currently holds: dirty writes awaiting the ordered writer, plus
// hydrated bodies still referenced by a reader. Detail nothing is touching
// is collectable (NAVI-377), so this stays near zero on an idle navi and
// never grows with the number of transcripts never accessed.
func (d *Datastore) ResidentTranscripts() int {
	d.mu.RLock()
	th := d.thoughts
	d.mu.RUnlock()
	ram, ok := th.(*thoughtsRAM)
	if !ok {
		return 0
	}
	return ram.ResidentTranscripts()
}

func (d *Datastore) claim() {
	d.mu.Lock()
	d.claimed = true
	d.mu.Unlock()
}

func (d *Datastore) thoughtsView() (Thoughts, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.thoughts == nil {
		return nil, ErrUnbound
	}
	return d.thoughts, nil
}

func (d *Datastore) toolStateView() (ToolState, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.toolState == nil {
		return nil, ErrUnbound
	}
	return d.toolState, nil
}

func (d *Datastore) outboxView() (PeerOutbox, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.outbox == nil {
		return nil, ErrUnbound
	}
	return d.outbox, nil
}

func (d *Datastore) inboxView() (PeerInbox, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.inbox == nil {
		return nil, ErrUnbound
	}
	return d.inbox, nil
}

func (d *Datastore) memoryView() (Memory, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.memory == nil {
		return nil, ErrUnbound
	}
	return d.memory, nil
}

// ── thought-row persistence (the queue's store adapter) ─────────────────
//
// These feed the ordered writer and read the bound backend. They do NOT
// claim the handle: a navi may run without a datastore (its thoughts then
// stay in memory), and only a component taking a view is a hard
// dependency. The queue's store adapter uses them (NAVI-374).

// SaveThought persists a thought row durably, ordered after queued work.
func (d *Datastore) SaveThought(t *thought.Thought) error {
	clone := t.Clone()
	return d.SubmitSync(Write{
		Aggregate: AggregateThoughts,
		Key:       "thoughts/" + clone.ID,
		Apply:     func(b Backend) error { return b.Thoughts().SaveThought(clone) },
	})
}

// EnqueueThought stages a thought-row write on the ordered writer. It
// returns immediately; the queue's flusher is a producer, not a writer.
func (d *Datastore) EnqueueThought(t *thought.Thought) {
	clone := t.Clone()
	d.Submit(Write{
		Aggregate: AggregateThoughts,
		Key:       "thoughts/" + clone.ID,
		Apply:     func(b Backend) error { return b.Thoughts().SaveThought(clone) },
	})
}

// LoadThoughts returns every persisted thought, or ErrUnbound before Bind.
func (d *Datastore) LoadThoughts() ([]*thought.Thought, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Thoughts().LoadThoughts()
}

// LoadThought returns one persisted thought, or ErrUnbound before Bind.
func (d *Datastore) LoadThought(id string) (*thought.Thought, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Thoughts().LoadThought(id)
}

// DeleteThought removes a thought row durably, ordered after queued work.
func (d *Datastore) DeleteThought(id string) error {
	return d.SubmitSync(Write{
		Aggregate: AggregateThoughts,
		Key:       "thoughts/" + id,
		Apply:     func(b Backend) error { return b.Thoughts().DeleteThought(id) },
	})
}

// ── peer-outbox persistence ─────────────────────────────────────────────
//
// These feed the ordered writer and read the bound backend, mirroring the
// thought-row helpers above. They do NOT claim the handle: a navi may run
// without a datastore, and its peer link then keeps today's memory-only
// behaviour (ADR 0011).
//
// The writer key for a message write is PER MESSAGE — peer_outbox/<id> — never
// one key for the whole outbox. The ordered writer coalesces by key and
// REPLACES, so a single key would collapse distinct pending messages into the
// last one written, losing mail (ADR 0046 decision 7).

// SaveOutboxRecord persists one pending peer message durably, ordered after
// queued work. It is the synchronous path because the loss of this one write
// loses a message the sender's Send already returned an id for.
func (d *Datastore) SaveOutboxRecord(from principal.Ref, rec PeerOutboxRecord) error {
	clone := cloneOutboxRecord(rec)
	return d.SubmitSync(Write{
		Aggregate: AggregatePeerOutbox,
		Key:       "peer_outbox/" + clone.ID,
		Apply:     func(b Backend) error { return b.Outbox().SavePending(from, clone) },
	})
}

// StageOutboxRecord stages a pending-message write on the ordered writer. It
// returns immediately: a lost write costs a redelivery the receiver dedupes by
// id, so it does not need the synchronous path.
func (d *Datastore) StageOutboxRecord(from principal.Ref, rec PeerOutboxRecord) {
	clone := cloneOutboxRecord(rec)
	d.Submit(Write{
		Aggregate: AggregatePeerOutbox,
		Key:       "peer_outbox/" + clone.ID,
		Apply:     func(b Backend) error { return b.Outbox().SavePending(from, clone) },
	})
}

// DeleteOutboxRecord removes a pending message (the ack path), staged on the
// ordered writer under the same per-message key.
func (d *Datastore) DeleteOutboxRecord(from principal.Ref, id string) {
	d.Submit(Write{
		Aggregate: AggregatePeerOutbox,
		Key:       "peer_outbox/" + id,
		Apply:     func(b Backend) error { return b.Outbox().RemovePending(from, id) },
	})
}

// StageOutboxSeq stages the sender's per-peer sequence high-water mark. The
// key is per peer, where replace semantics is correct: a mark is latest-wins.
func (d *Datastore) StageOutboxSeq(from, peer principal.Ref, seq uint64) {
	d.Submit(Write{
		Aggregate: AggregatePeerOutbox,
		Key:       "peer_outbox/seq/" + peer.String(),
		Apply:     func(b Backend) error { return b.Outbox().SaveSeqHighWater(from, peer, seq) },
	})
}

// LoadOutbox returns the sender's pending peer messages, oldest first, or
// ErrUnbound before Bind.
func (d *Datastore) LoadOutbox(from principal.Ref) ([]PeerOutboxRecord, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Outbox().LoadPending(from)
}

// LoadOutboxSeqs returns the sender's per-peer sequence high-water marks, keyed
// by peer reference string, or ErrUnbound before Bind.
func (d *Datastore) LoadOutboxSeqs(from principal.Ref) (map[string]uint64, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Outbox().LoadSeqHighWater(from)
}

// ── peer-inbox persistence (ADR 0071) ───────────────────────────────────
//
// These mirror the peer-outbox helpers: they feed the ordered writer and read
// the bound backend, and they do NOT claim the handle, so a navi that runs
// without a datastore keeps the memory-only receiver (ADR 0071 decision 7).
//
// The key spaces are the two the aggregate defines. A seen-id write is PER
// MESSAGE — peer_inbox/seen/<id> — because the ordered writer coalesces by key
// and REPLACES, so a single whole-set key would keep one id and lose the rest.
// The high-water mark is PER PEER — peer_inbox/order/<peer> — where replace
// semantics is correct (latest wins).

// SaveInboxSeen persists one processed envelope id synchronously, ordered
// after queued work. It is the synchronous path because the seen set is the
// receiver's dedup record and losing it costs a redelivery — which the
// deterministic inbound id absorbs, so the ASYNC StageInboxSeen is the
// delivery-path default.
func (d *Datastore) SaveInboxSeen(owner principal.Ref, rec SeenID) error {
	return d.SubmitSync(Write{
		Aggregate: AggregatePeerInbox,
		Key:       "peer_inbox/seen/" + rec.ID,
		Apply:     func(b Backend) error { return b.Inbox().SaveSeen(owner, rec) },
	})
}

// StageInboxSeen stages a seen-id write on the ordered writer. It returns
// immediately: a lost write costs a redelivery that collides on the
// deterministic inbound id, so it does not need the synchronous path.
func (d *Datastore) StageInboxSeen(owner principal.Ref, rec SeenID) {
	d.Submit(Write{
		Aggregate: AggregatePeerInbox,
		Key:       "peer_inbox/seen/" + rec.ID,
		Apply:     func(b Backend) error { return b.Inbox().SaveSeen(owner, rec) },
	})
}

// DeleteInboxSeen removes one seen id (the prune path), staged on the ordered
// writer under the same per-message key.
func (d *Datastore) DeleteInboxSeen(owner principal.Ref, id string) {
	d.Submit(Write{
		Aggregate: AggregatePeerInbox,
		Key:       "peer_inbox/seen/" + id,
		Apply:     func(b Backend) error { return b.Inbox().RemoveSeen(owner, id) },
	})
}

// SaveInboxOrder persists the receiver's per-sender ordering high-water mark
// SYNCHRONOUSLY, ordered after queued work. The mark is the restart seam that
// fixes the permanent-gap defect, so it takes the durability path: it is
// written only at delivery (ADR 0071 decision 6), never speculatively.
func (d *Datastore) SaveInboxOrder(owner, peer principal.Ref, seq uint64) error {
	return d.SubmitSync(Write{
		Aggregate: AggregatePeerInbox,
		Key:       "peer_inbox/order/" + peer.String(),
		Apply:     func(b Backend) error { return b.Inbox().SaveOrderHighWater(owner, peer, seq) },
	})
}

// StageInboxOrder stages the per-sender high-water mark on the ordered writer.
// The key is per peer, where replace semantics is correct.
func (d *Datastore) StageInboxOrder(owner, peer principal.Ref, seq uint64) {
	d.Submit(Write{
		Aggregate: AggregatePeerInbox,
		Key:       "peer_inbox/order/" + peer.String(),
		Apply:     func(b Backend) error { return b.Inbox().SaveOrderHighWater(owner, peer, seq) },
	})
}

// LoadInboxSeen returns the receiver's seen ids, or ErrUnbound before Bind.
func (d *Datastore) LoadInboxSeen(owner principal.Ref) ([]SeenID, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Inbox().LoadSeen(owner)
}

// LoadInboxOrder returns the receiver's per-sender high-water marks, keyed by
// peer reference string, or ErrUnbound before Bind.
func (d *Datastore) LoadInboxOrder(owner principal.Ref) (map[string]uint64, error) {
	d.mu.RLock()
	backend := d.backend
	d.mu.RUnlock()
	if backend == nil {
		return nil, ErrUnbound
	}
	return backend.Inbox().LoadOrderHighWater(owner)
}

// cloneOutboxRecord copies a record so a backend never aliases caller memory:
// the sealed envelope is the caller's to reuse, and a later mutation of it
// must not rewrite what is stored.
func cloneOutboxRecord(rec PeerOutboxRecord) PeerOutboxRecord {
	if rec.Sealed != nil {
		rec.Sealed = append([]byte(nil), rec.Sealed...)
	}
	return rec
}

// ── view proxies ────────────────────────────────────────────────────────
//
// A view is handed out at declaration, before the active backend is
// known, so each call resolves through the handle. That indirection is
// what lets the same view keep working after a backend swap.

type thoughtsHandle struct{ d *Datastore }

func (h thoughtsHandle) SaveThought(t *thought.Thought) error {
	v, err := h.d.thoughtsView()
	if err != nil {
		return err
	}
	return v.SaveThought(t)
}

func (h thoughtsHandle) LoadThoughts() ([]*thought.Thought, error) {
	v, err := h.d.thoughtsView()
	if err != nil {
		return nil, err
	}
	return v.LoadThoughts()
}

func (h thoughtsHandle) LoadThought(id string) (*thought.Thought, error) {
	v, err := h.d.thoughtsView()
	if err != nil {
		return nil, err
	}
	return v.LoadThought(id)
}

func (h thoughtsHandle) DeleteThought(id string) error {
	v, err := h.d.thoughtsView()
	if err != nil {
		return err
	}
	return v.DeleteThought(id)
}

func (h thoughtsHandle) SaveTranscript(thoughtID string, entries []Entry) error {
	v, err := h.d.thoughtsView()
	if err != nil {
		return err
	}
	return v.SaveTranscript(thoughtID, entries)
}

func (h thoughtsHandle) LoadTranscript(thoughtID string) ([]Entry, error) {
	v, err := h.d.thoughtsView()
	if err != nil {
		return nil, err
	}
	return v.LoadTranscript(thoughtID)
}

func (h thoughtsHandle) TranscriptInfo(thoughtID string) (TranscriptInfo, error) {
	v, err := h.d.thoughtsView()
	if err != nil {
		return TranscriptInfo{}, err
	}
	return v.TranscriptInfo(thoughtID)
}

func (h thoughtsHandle) TranscriptInfos() ([]TranscriptInfo, error) {
	v, err := h.d.thoughtsView()
	if err != nil {
		return nil, err
	}
	return v.TranscriptInfos()
}

func (h thoughtsHandle) DeleteTranscript(thoughtID string) error {
	v, err := h.d.thoughtsView()
	if err != nil {
		return err
	}
	return v.DeleteTranscript(thoughtID)
}

type toolStateHandle struct{ d *Datastore }

func (h toolStateHandle) ListTodos(naviID string, status TodoStatus, limit int) ([]Todo, error) {
	v, err := h.d.toolStateView()
	if err != nil {
		return nil, err
	}
	return v.ListTodos(naviID, status, limit)
}

func (h toolStateHandle) ReplaceTodos(naviID string, items []Todo) ([]Todo, error) {
	v, err := h.d.toolStateView()
	if err != nil {
		return nil, err
	}
	return v.ReplaceTodos(naviID, items)
}

func (h toolStateHandle) UpdateTodos(naviID string, updates []TodoUpdate) ([]Todo, error) {
	v, err := h.d.toolStateView()
	if err != nil {
		return nil, err
	}
	return v.UpdateTodos(naviID, updates)
}

func (h toolStateHandle) ReadNotes(naviID string, q NoteQuery) ([]Note, error) {
	v, err := h.d.toolStateView()
	if err != nil {
		return nil, err
	}
	return v.ReadNotes(naviID, q)
}

func (h toolStateHandle) UpsertNote(naviID string, n Note) (Note, error) {
	v, err := h.d.toolStateView()
	if err != nil {
		return Note{}, err
	}
	return v.UpsertNote(naviID, n)
}

func (h toolStateHandle) RemoveNote(naviID, id string) error {
	v, err := h.d.toolStateView()
	if err != nil {
		return err
	}
	return v.RemoveNote(naviID, id)
}

type peerOutboxHandle struct{ d *Datastore }

func (h peerOutboxHandle) SavePending(from principal.Ref, rec PeerOutboxRecord) error {
	v, err := h.d.outboxView()
	if err != nil {
		return err
	}
	return v.SavePending(from, rec)
}

func (h peerOutboxHandle) RemovePending(from principal.Ref, id string) error {
	v, err := h.d.outboxView()
	if err != nil {
		return err
	}
	return v.RemovePending(from, id)
}

func (h peerOutboxHandle) LoadPending(from principal.Ref) ([]PeerOutboxRecord, error) {
	v, err := h.d.outboxView()
	if err != nil {
		return nil, err
	}
	return v.LoadPending(from)
}

func (h peerOutboxHandle) SaveSeqHighWater(from, peer principal.Ref, seq uint64) error {
	v, err := h.d.outboxView()
	if err != nil {
		return err
	}
	return v.SaveSeqHighWater(from, peer, seq)
}

func (h peerOutboxHandle) LoadSeqHighWater(from principal.Ref) (map[string]uint64, error) {
	v, err := h.d.outboxView()
	if err != nil {
		return nil, err
	}
	return v.LoadSeqHighWater(from)
}

type peerInboxHandle struct{ d *Datastore }

func (h peerInboxHandle) SaveSeen(owner principal.Ref, rec SeenID) error {
	v, err := h.d.inboxView()
	if err != nil {
		return err
	}
	return v.SaveSeen(owner, rec)
}

func (h peerInboxHandle) RemoveSeen(owner principal.Ref, id string) error {
	v, err := h.d.inboxView()
	if err != nil {
		return err
	}
	return v.RemoveSeen(owner, id)
}

func (h peerInboxHandle) LoadSeen(owner principal.Ref) ([]SeenID, error) {
	v, err := h.d.inboxView()
	if err != nil {
		return nil, err
	}
	return v.LoadSeen(owner)
}

func (h peerInboxHandle) SaveOrderHighWater(owner, peer principal.Ref, seq uint64) error {
	v, err := h.d.inboxView()
	if err != nil {
		return err
	}
	return v.SaveOrderHighWater(owner, peer, seq)
}

func (h peerInboxHandle) LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error) {
	v, err := h.d.inboxView()
	if err != nil {
		return nil, err
	}
	return v.LoadOrderHighWater(owner)
}

type memoryHandle struct{ d *Datastore }

func (h memoryHandle) Remember(rec MemoryRecord) (MemoryRecord, error) {
	v, err := h.d.memoryView()
	if err != nil {
		return MemoryRecord{}, err
	}
	return v.Remember(rec)
}

func (h memoryHandle) Recall(q RecallQuery) ([]MemoryRecord, error) {
	v, err := h.d.memoryView()
	if err != nil {
		return nil, err
	}
	return v.Recall(q)
}

func (h memoryHandle) Forget(id string) error {
	v, err := h.d.memoryView()
	if err != nil {
		return err
	}
	return v.Forget(id)
}
