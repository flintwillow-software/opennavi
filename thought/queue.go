package thought

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SlotExhaustionPolicy determines what happens when all slots are full
type SlotExhaustionPolicy string

const (
	PolicyBlock  SlotExhaustionPolicy = "block"  // block until a slot frees
	PolicyReject SlotExhaustionPolicy = "reject" // reject with an error
	PolicyQueue  SlotExhaustionPolicy = "queue"  // queue indefinitely (unbounded pending)
)

// Slot is one unit of processing capacity.
type Slot struct {
	ID        string
	WorkerID  string
	ThoughtID string
	Reserved  bool // reserved for high-priority thoughts
	// Foreground marks a slot held for the binary run's interactive
	// thought: only foreground-tagged thoughts may claim it during
	// ordinary scheduling, so interactive work never starves behind
	// daemon backlog. Foreground thoughts may still use open slots.
	// The one exception is a strictly-higher-priority non-foreground
	// PREEMPTOR claiming the foreground slot its victim vacated for that
	// one run (ADR 0050 decision 7), so preemption still applies to
	// foreground thoughts like everything else (same priority rules).
	Foreground bool
}

// reservedSlotBand is the capacity policy for reserved slots: thoughts at
// this priority or above (numerically lower) may occupy a slot reserved by
// Config.PrioritySlots. It is deliberately NOT the preemption rule and NOT
// a statement about urgency ordering — ADR 0035 removed the fixed
// preemption threshold in favour of strictly-higher-wins, and the two must
// not be re-linked. Reserved slots are a scarce-capacity reservation; the
// scheduler orders work by derived rank (urgency asc, then chain bonus asc,
// then arrival asc, then id asc; ADR 0055) and preempts by the strictly-lower
// rule regardless of this band.
const reservedSlotBand = 3

// Config configures a Queue.
type Config struct {
	MaxConcurrent int
	PrioritySlots int
	// ForegroundSlots reserves capacity for the binary run's
	// interactive thought: foreground-tagged thoughts claim these first
	// (they may also use open slots), and non-foreground thoughts never
	// claim them during ordinary scheduling. The only exception is a
	// non-foreground preemptor claiming the slot its foreground victim
	// vacated, for that run only (ADR 0050 decision 7). Same
	// priority/preemption rules as every other slot. Disjoint from
	// PrioritySlots.
	ForegroundSlots int
	// ReconcileInterval is the store-reconcile cadence (NAVI-336):
	// the loop adopts externally-persisted thoughts (navi enqueue from
	// another process) so external doors reach a running navi. Zero →
	// default 1s; negative disables the loop (embedded/tested queues
	// with no external writers).
	ReconcileInterval time.Duration
	// FlushInterval is the dirty-set flusher cadence (NAVI-338
	// memory-first persistence): mutations mark thoughts dirty
	// in-memory; the flusher persists them on this cadence outside
	// q.mu. Zero → default 250ms; negative keeps the legacy
	// synchronous write-through (no flusher). Durability-critical
	// writes (park checkpoint, adoption claims, delete) stay
	// synchronous regardless.
	FlushInterval  time.Duration
	SlotExhaustion SlotExhaustionPolicy
	// MaxChainStages bounds how many thoughts one lineage may contain
	// (NAVI-730). Zero means no cap (the SDK default; the composition or a
	// deployment opts in). A context-budget pivot parks a thought and queues
	// a dependent continuation, which is a stage of the same lineage, so a
	// long piece of work can grow its chain without bound — one live chain
	// reached 106 stages in a day. The count is over every thought in the
	// lineage (pending, running, paused, terminal), so a completed stage
	// still counts: the cap is on how much work one lineage may represent.
	MaxChainStages int
}

// Queue is a priority queue with bounded capacity.
// Persistent state lives in a Store; the queue itself is the in-memory
// scheduler over it.
type Queue struct {
	cfg Config
	mu  sync.Mutex

	pending  []*Thought // priority-sorted, awaiting a slot + worker
	running  []*Thought // claimed by workers, in flight
	paused   []*Thought
	awaiting []*Thought // conversations waiting for input: dormant, no slot (ADR 0050)
	terminal []*Thought // complete/cancelled: kept for inspection, not scheduled
	slots    []Slot

	// ranks holds each pending thought's DERIVED scheduling rank (NAVI-708,
	// ADR 0055). It is recomputed from the locked snapshot at the top of
	// every sortPending and consumed only by the pending comparator, so no
	// call site has to know about it. Deliberately not a field on Thought:
	// never persisted, never editable, not clone or serializer state.
	// Guarded by q.mu.
	ranks map[string]rank

	// unconsumedInput marks running conversations that received input during
	// their turn (ADR 0050 decision 5). It is deliberately in-memory only: the
	// message itself is appended to Context and persisted, so a crash mid-turn
	// recovers the thought as pending with the message in Context (the flag is
	// consumed by the turn-end decision and cleared at claim). Guarded by q.mu.
	unconsumedInput map[string]bool

	store Store

	// assemble is the creation-time context assembler (ADR 0013 decision
	// 2), installed by the composition root via SetAssembler. The queue
	// cannot assemble itself — the content is navi-specific (compiled
	// skills, short-term memory) — so this is a seam, like Store.
	//
	// It is read outside q.mu (the assembler reads the navi's compiled
	// skills and in-RAM memory, never the queue, so holding q.mu across it
	// would be a lock-order trap). It is therefore guarded by its own
	// atomic rather than q.mu: the reconcile loop reads it on its own
	// goroutine, so "set before serving begins" is not by itself enough to
	// make the read safe — the race detector found exactly that once
	// adoption began assembling (NAVI-613 follow-up).
	assemble atomic.Pointer[func(*Thought) error]

	// steeringRouter delivers messages to a running thought's agent
	// (running-path); invoked OUTSIDE q.mu — implementations
	// must not re-enter the queue. Wired by the runtime (NAVI-320).
	steeringRouter SteeringRouter

	// turnStopper aborts a running thought's in-flight inference (the
	// active-cancel/stop gesture, ADR 0050 decision 10); invoked OUTSIDE
	// q.mu like the steering router. Wired by the runtime.
	turnStopper TurnStopper

	// pendingSteers collects victims marked for steering during a
	// preemption, so the steering bridge can be invoked after q.mu is
	// released (the router is injected code and must not run under the
	// lock). Guarded by q.mu; drained by deliverSteers on every
	// preemption-emitting path.
	pendingSteers []string

	// preemptClaims is the narrow claim-path exemption from the foreground
	// slot reservation (ADR 0050 decision 7): a non-foreground thought that
	// preempted a foreground victim may claim the one foreground slot that
	// victim vacated, for that run only. Maps preemptor thought ID → the
	// vacated slot ID. Recorded when the victim actually parks (the moment
	// the slot is vacated), consumed by the preemptor's claim in Dequeue,
	// and dropped when the slot is taken by someone else or the preemptor
	// leaves the queue. Guarded by q.mu. Deliberately NOT in findSlotFor —
	// widening that would let any non-foreground thought claim reserved
	// capacity and the reservation would stop being a reservation.
	preemptClaims map[string]string

	// reconcile loop lifecycle (NAVI-336): reconcileStop guards the
	// single loop per queue (StartReconcile is idempotent).
	reconcileMu   sync.Mutex
	reconcileStop chan struct{}

	// dirty-set flusher (NAVI-338 memory-first): mutations mark
	// thoughts dirty under q.mu (zero I/O in the critical section);
	// the flusher goroutine persists them outside the lock.
	// dirty/dirtyIDs are guarded by q.mu.
	dirty     map[string]*Thought
	dirtyIDs  map[string]*Thought
	flushMu   sync.Mutex
	flushStop chan struct{}

	eventsMu sync.Mutex
	handlers []func(Event)

	// deferWake is the single re-armed timer for the nearest pending
	// DeferUntil (NAVI-755). Dequeue skips a thought until its not-before
	// time, but nothing re-checks when that time passes: a deferred thought
	// would sit pending until some unrelated queue activity woke the pool.
	// The timer fires at the nearest due time and emits EventDeferDue so the
	// execution pool wakes for it — event-driven, no polling tick (ADR 0019
	// decision 5). Re-armed after every transition that can change the
	// nearest due time (enqueue, adopt, resume, retry, cancel, delete).
	// Guarded by q.mu.
	deferWake *time.Timer

	// deferGen invalidates in-flight timer callbacks: every re-arm bumps
	// the generation with q.mu held, and the callback drops itself unless
	// the generation still matches. That makes a stale timer (cancelled,
	// moved, or replaced) unable to emit EventDeferDue for nothing. Guarded
	// by q.mu.
	deferGen uint64
}

// Store persists queue state. The SQLite implementation
// (store/sqlite, migration v3) and an in-memory implementation
// live alongside; the queue persists through this interface rather than
// inventing a parallel storage layer.
type Store interface {
	SaveThought(t *Thought) error
	LoadThoughts() ([]*Thought, error)
	LoadThought(id string) (*Thought, error)
	DeleteThought(id string) error
}

// NewQueue builds a queue with the given config and persistence, and
// performs crash recovery: previously-running thoughts
// return to pending for re-acquisition.
func NewQueue(cfg Config, store Store) (*Queue, error) {
	if cfg.MaxConcurrent <= 0 {
		return nil, fmt.Errorf("thought: max_concurrent must be > 0")
	}
	if cfg.PrioritySlots < 0 || cfg.PrioritySlots > cfg.MaxConcurrent {
		return nil, fmt.Errorf("thought: priority_slots must be in [0, max_concurrent]")
	}
	if cfg.ForegroundSlots < 0 || cfg.ForegroundSlots > cfg.MaxConcurrent {
		return nil, fmt.Errorf("thought: foreground_slots must be in [0, max_concurrent]")
	}
	if cfg.ForegroundSlots+cfg.PrioritySlots > cfg.MaxConcurrent {
		return nil, fmt.Errorf("thought: foreground_slots + priority_slots must be <= max_concurrent")
	}
	if cfg.SlotExhaustion == "" {
		cfg.SlotExhaustion = PolicyQueue
	}

	slots := make([]Slot, cfg.MaxConcurrent)
	for i := range slots {
		slots[i] = Slot{
			ID:       fmt.Sprintf("slot-%d", i+1),
			Reserved: i < cfg.PrioritySlots, // priority thoughts fill reserved slots first
			// Foreground reservation: carved from the tail of
			// the slot pool, disjoint from the priority-reserved head.
			Foreground: i >= cfg.MaxConcurrent-cfg.ForegroundSlots,
		}
	}

	q := &Queue{
		cfg: cfg, slots: slots, store: store,
		dirty:           make(map[string]*Thought),
		dirtyIDs:        make(map[string]*Thought),
		unconsumedInput: make(map[string]bool),
		preemptClaims:   make(map[string]string),
		ranks:           make(map[string]rank),
	}
	if err := q.recover(); err != nil {
		return nil, err
	}
	return q, nil
}

// recover implements crash recovery: persisted thoughts are
// reloaded; running ones return to pending (they need re-acquisition).
func (q *Queue) recover() error {
	if q.store == nil {
		return nil
	}
	all, err := q.store.LoadThoughts()
	if err != nil {
		return fmt.Errorf("thought: crash recovery: %w", err)
	}
	for _, t := range all {
		switch t.Status {
		case ThoughtRunning:
			t.Status = ThoughtPending
			t.SlotID = ""
			t.WorkerID = ""
			q.pending = append(q.pending, t)
		case ThoughtPaused:
			// A park the runtime made when shutting down (ParkInterrupted)
			// is resumed: the process that stamped it is gone. A deliberate
			// park survives a restart — the queue must not resurrect work
			// someone stopped (ADR 0035 decision 8, NAVI-727).
			if t.ParkReason == ParkInterrupted {
				t.Status = ThoughtPending
				t.SlotID = ""
				t.WorkerID = ""
				t.ParkReason = ""
				t.PreemptedBy = ""
				t.ParkNote = ""
				q.pending = append(q.pending, t)
				break
			}
			t.SlotID = ""
			t.WorkerID = ""
			q.paused = append(q.paused, t)
		case ThoughtPending, ThoughtFailed:
			q.pending = append(q.pending, t)
		case ThoughtAwaitingInput:
			// A conversation waiting for the user is adopted dormant
			// (ADR 0050 decision 8): it holds no slot and is not claimable
			// — never resurrected as pending work by crash recovery.
			t.SlotID = ""
			t.WorkerID = ""
			q.awaiting = append(q.awaiting, t)
		case ThoughtComplete, ThoughtCancelled:
			// Terminal: not scheduled; GetThought falls back to the
			// store for these.
			q.terminal = append(q.terminal, t)
		}
	}
	q.sortPending()
	// A dependency that is already terminal-but-unsatisfied (failed or
	// cancelled) can never release its dependents, so the recovered graph
	// is settled: those dependents are failed rather than left blocked
	// forever. Unresolvable ids stay blocked and surface through
	// blocked_by.
	var evts []Event
	q.settlePendingDependents(&evts)
	// A recovered thought may carry a DeferUntil (NAVI-755): arm the due
	// wake for the nearest one so the pool claims it when its time comes.
	q.mu.Lock()
	q.rearmDeferWakeLocked()
	q.mu.Unlock()
	q.emit(evts)
	return nil
}

// Recover loads persisted thoughts into the queue. NewQueue calls the
// private recover once at construction; the runtime calls Recover again at
// assemble, after a late-bound store (the navi's datastore adapter) is
// ready, so work persisted in a previous process is adopted. It is
// idempotent: thoughts already known to the queue are skipped, so calling
// it more than once adopts nothing new.
func (q *Queue) Recover() {
	q.reconcileOnce()
}

// rank is a thought's derived scheduling rank (NAVI-708, ADR 0055). It is
// computed by the queue from the locked snapshot and is deliberately NOT a
// field on Thought: a rank is never persisted and never editable, and keeping
// it off the struct makes that structural rather than a discipline (Thought
// has Clone and a store serializer, either of which could drift).
//
// The order is urgency, then the chain bonus, then arrival, then id. id is
// last and is unique, so the order is total and sort.Slice's outcome does not
// depend on the input permutation.
type rank struct {
	urgency    int       // the thought's declared urgency (EffectivePriority)
	chainBonus int       // 0 = half-done chain, 1 = fresh peer (ADR 0055 decision 2)
	arrival    time.Time // the thought's already-stamped CreatedAt
	id         string    // total-order tiebreak
}

// less reports whether r sorts before o.
func (r rank) less(o rank) bool {
	if r.urgency != o.urgency {
		return r.urgency < o.urgency
	}
	if r.chainBonus != o.chainBonus {
		return r.chainBonus < o.chainBonus
	}
	if !r.arrival.Equal(o.arrival) {
		return r.arrival.Before(o.arrival)
	}
	return r.id < o.id
}

// lineageRoot names the thought a chain belongs to: the first entry of the
// lineage, or the thought itself when it heads its own chain.
func lineageRoot(t *Thought) string {
	if len(t.Lineage) > 0 {
		return t.Lineage[0]
	}
	return t.ID
}

// checkChainCapLocked refuses a thought whose lineage is already at the
// configured stage cap (NAVI-730). The cap is on the count of thoughts in one
// lineage — every state, so a completed stage still counts: the cap bounds how
// much work one lineage may represent, not how deep a single dependency edge
// may go. Caller holds q.mu; the event is appended to evts for emit after
// unlock (an ordinary enqueue error is returned alongside it, so a refused
// enqueue is visible both to the caller and to an event observer).
func (q *Queue) checkChainCapLocked(t *Thought, evts *[]Event) error {
	if q.cfg.MaxChainStages <= 0 {
		return nil
	}
	root := lineageRoot(t)
	stages := 0
	for _, list := range [][]*Thought{q.pending, q.running, q.paused, q.awaiting, q.terminal} {
		for _, m := range list {
			if m.ID != t.ID && lineageRoot(m) == root {
				stages++
			}
		}
	}
	if stages < q.cfg.MaxChainStages {
		return nil
	}
	collect(evts, EventChainCapped, t.ID, fmt.Sprintf("root=%s stages=%d cap=%d", root, stages, q.cfg.MaxChainStages))
	return fmt.Errorf("thought: enqueue %s: %w (lineage %s has %d stages, cap %d)",
		t.ID, ErrChainCapped, root, stages, q.cfg.MaxChainStages)
}

// rebalanceLocked recomputes q.ranks from the locked snapshot (NAVI-708,
// ADR 0055). It is PURE over that snapshot: it reads pending/running/paused,
// writes only q.ranks, and performs no I/O, no clock read and no Priority
// write. Being a deterministic function of the snapshot is what makes it
// idempotent under concurrent enqueues: the enqueue path holds q.mu, so each
// recompute starts from a settled snapshot and there is no incremental delta
// that can be lost.
//
// The chain bonus is the whole rebalance: a pending thought whose lineage root
// has any live member — the running or paused root itself counts (`live` is
// keyed by root), as does a sibling — is ranked ahead of a fresh peer at the
// same urgency. Everything else is ADR 0035's ordering
// (urgency, then arrival).
func (q *Queue) rebalanceLocked() {
	// live counts members in a live state per lineage root. A pending thought
	// is never counted, so a non-zero count for its root means a live member of
	// that lineage — the root itself or a sibling — is running or paused.
	live := make(map[string]int, len(q.running)+len(q.paused))
	for _, t := range q.running {
		// A cancelled thought is kept in q.running (terminal, for inspection) but
		// is not live: counting it would keep its lineage bonus at 0 forever.
		if t.Status != ThoughtRunning && t.Status != ThoughtPaused {
			continue
		}
		live[lineageRoot(t)]++
	}
	for _, t := range q.paused {
		if t.Status != ThoughtRunning && t.Status != ThoughtPaused {
			continue
		}
		live[lineageRoot(t)]++
	}

	// A fresh map each time, so ids that left pending do not accumulate.
	ranks := make(map[string]rank, len(q.pending))
	for _, t := range q.pending {
		bonus := 1
		if live[lineageRoot(t)] > 0 {
			bonus = 0
		}
		ranks[t.ID] = rank{
			urgency:    t.EffectivePriority(),
			chainBonus: bonus,
			arrival:    t.CreatedAt,
			id:         t.ID,
		}
	}
	q.ranks = ranks
}

// sortPending orders the pending queue by the derived rank (urgency, then the
// chain bonus, then arrival; ADR 0055, extending ADR 0035 decision 4). The
// arrival tiebreak is EXPLICIT rather than an accident of sort.SliceStable
// preserving insertion order: the guarantee has to hold in every path, and
// insertion order does not survive a restart or a resume. A thought's position
// among equals is its arrival time, so a thought touched recently (a status
// change, a retry, a metadata write) is not promoted over one queued earlier
// and never touched, and a resumed thought keeps its original arrival position
// within its band rather than re-appending behind newer work.
//
// rebalanceLocked runs here rather than at each call site, so every ordering
// path — enqueue, bump, resume, respond, retry, adoption — gets the derived
// ranking for free and none of them can forget it. sort.Slice (not
// SliceStable) is correct: the comparator is a total order on the rank, so
// there is no implicit insertion-order rule left to pin.
func (q *Queue) sortPending() {
	q.rebalanceLocked()
	sort.Slice(q.pending, func(i, j int) bool {
		a, b := q.pending[i], q.pending[j]
		return q.ranks[a.ID].less(q.ranks[b.ID])
	})
}

// ── dependencies ────────────────────────────────────────────────────────
//
// A thought may name the thoughts it waits for (Thought.DependsOn,
// NAVI-378). The edges are validated at the door, persisted with the
// row, and honored here: Dequeue will not claim a thought until every
// dependency has reached "complete". Priority cannot express ordering
// once more than one worker runs, and a paused dependency is not
// complete — so preempting a chain's head parks the whole chain, as it
// should. "Blocked" is derived from these edges for display; it is never
// a lifecycle status.

// depsSatisfied reports whether every dependency of t has completed.
// Only "complete" satisfies: a failed, cancelled, paused, or running
// dependency leaves the dependent blocked. An id the queue cannot
// resolve is unsatisfied too — an unresolvable dependency never releases
// its dependent. Caller holds q.mu.
func (q *Queue) depsSatisfied(t *Thought) bool {
	for _, dep := range t.DependsOn {
		d, ok := q.findByID(dep)
		if !ok || d.Status != ThoughtComplete {
			return false
		}
	}
	return true
}

// depGraph is the dependency graph a validation runs against: the live
// queue graph with an optional candidate overlay of proposed edge sets.
// Batch Update and InsertBetween validate against a candidate carrying
// every proposed edge, so a cycle only the combination closes is caught
// (ADR 0051 decision 3) and no observer can see a half-applied graph.
// Caller holds q.mu.
type depGraph struct {
	q        *Queue
	proposed map[string][]string // id -> candidate DependsOn (presence overrides stored)
}

// edges resolves id's dependency set in the candidate graph, or ok=false
// when the id is not known.
func (g depGraph) edges(id string) ([]string, bool) {
	if deps, ok := g.proposed[id]; ok {
		return deps, true
	}
	d, ok := g.q.findByID(id)
	if !ok {
		return nil, false
	}
	return d.DependsOn, true
}

// validateDeps is the dependency door check: every id must already be
// known (a successor is enqueued after its predecessor), a thought may
// not depend on itself, and the edge may not close a cycle. Caller holds
// q.mu.
func (q *Queue) validateDeps(t *Thought) error {
	return q.validateDepsIn(depGraph{q: q}, t.ID, t.DependsOn)
}

// validateDepsIn is the one dependency validator: it checks deps for the
// thought id against g. Enqueue runs it against the live graph, Update
// and InsertBetween against a candidate overlay (ADR 0051 decision 4 — no
// second copy of the door rules). Caller holds q.mu.
func (q *Queue) validateDepsIn(g depGraph, id string, deps []string) error {
	for _, dep := range deps {
		if dep == id {
			return fmt.Errorf("thought: %s: depends_on %q: a thought cannot depend on itself", id, dep)
		}
		if _, ok := g.edges(dep); !ok {
			return fmt.Errorf("thought: %s: depends_on %q: %w (a successor is enqueued after its predecessor)", id, dep, ErrThoughtNotFound)
		}
	}
	if dep, ok := q.dependsOnCycleIn(g, id, deps); ok {
		return fmt.Errorf("thought: %s: depends_on %q would create a dependency cycle", id, dep)
	}
	return nil
}

// dependsOnCycle walks the dependency graph from t's edges and reports the
// id that closes a cycle back to t. The door rule above (ids must already
// exist) makes a cycle unreachable for ordinary in-process enqueues —
// nothing can already point at a brand-new thought — but a row adopted
// from an external writer may point at an id that is not enqueued yet, and
// enqueueing that id would close the loop. The same guard now runs on
// every rewire, so a mutation cannot close a cycle either. Caller holds
// q.mu.
func (q *Queue) dependsOnCycle(t *Thought) (string, bool) {
	return q.dependsOnCycleIn(depGraph{q: q}, t.ID, t.DependsOn)
}

// dependsOnCycleIn walks g from deps looking for id, returning the direct
// dependency through which the walk closes back on id.
func (q *Queue) dependsOnCycleIn(g depGraph, id string, deps []string) (string, bool) {
	visited := map[string]bool{}
	var walk func(cur string) bool
	walk = func(cur string) bool {
		if cur == id {
			return true
		}
		if visited[cur] {
			return false
		}
		visited[cur] = true
		next, ok := g.edges(cur)
		if !ok {
			return false
		}
		for _, dep := range next {
			if walk(dep) {
				return true
			}
		}
		return false
	}
	for _, dep := range deps {
		if walk(dep) {
			return dep, true
		}
	}
	return "", false
}

// failDependents propagates a dead dependency: a pending thought whose
// dependency failed, was cancelled, or was removed can never become
// claimable, so it is failed too, transitively — a whole chain behind
// one failure is surfaced instead of hanging silently. Each dependent's
// EventFailed detail names the dependency that killed it, and Retry
// re-applies the gate, so retrying the dependency first is the recovery.
// Caller holds q.mu.
func (q *Queue) failDependents(id, cause string, evts *[]Event) {
	q.propagateFailure(map[string]string{id: cause}, evts)
}

// settlePendingDependents fails pending thoughts whose dependency is
// already terminal-but-unsatisfied (failed or cancelled). It is the
// load/adoption pass: recover and reconcile call it so a restart cannot
// keep a dependent blocked on a dependency that can never complete.
// Caller holds q.mu (or holds the queue exclusively, as recover does).
func (q *Queue) settlePendingDependents(evts *[]Event) {
	seeds := map[string]string{}
	for _, list := range [][]*Thought{q.pending, q.running, q.paused, q.awaiting, q.terminal} {
		for _, t := range list {
			switch t.Status {
			case ThoughtFailed, ThoughtCancelled:
				seeds[t.ID] = string(t.Status)
			}
		}
	}
	q.propagateFailure(seeds, evts)
}

// propagateFailure fails (transitively) the pending thoughts that depend
// on any id in seeds, each with a detail naming the dependency and its
// cause. Caller holds q.mu.
func (q *Queue) propagateFailure(seeds map[string]string, evts *[]Event) {
	if len(seeds) == 0 {
		return
	}
	dead := make([]string, 0, len(seeds))
	handled := make(map[string]bool, len(seeds))
	for id := range seeds {
		dead = append(dead, id)
		handled[id] = true
	}
	for len(dead) > 0 {
		d := dead[0]
		dead = dead[1:]
		cause := seeds[d]
		for _, t := range q.pending {
			if t.Status != ThoughtPending || handled[t.ID] || !dependsOn(t, d) {
				continue
			}
			if err := t.Transition(ThoughtFailed); err != nil {
				continue
			}
			handled[t.ID] = true
			seeds[t.ID] = "failed"
			collect(evts, EventFailed, t.ID, fmt.Sprintf("blocked by dependency %s (%s)", d, cause))
			q.markDirty(t)
			dead = append(dead, t.ID)
		}
	}
}

// dependsOn reports whether t waits on id.
func dependsOn(t *Thought, id string) bool {
	for _, dep := range t.DependsOn {
		if dep == id {
			return true
		}
	}
	return false
}

// ── events ───────────────────────────────────────────────────────────────

// OnEvent registers an observer for queue events.
func (q *Queue) OnEvent(fn func(Event)) {
	q.eventsMu.Lock()
	defer q.eventsMu.Unlock()
	q.handlers = append(q.handlers, fn)
}

// Enqueue adds a thought to the pending queue (priority-sorted). With
// PolicyReject and no slot available (including via preemption), it
// returns an error immediately; with PolicyQueue/PolicyBlock the
// thought waits for a worker to claim it. High-priority thoughts
// preempt lower-priority running thoughts when no slot is free.
//
// The deferral parameter arrives on the thought itself:
// when t.DeferUntil is set, the thought is queued — and persisted —
// immediately but is not claimable by the pool until the not-before
// time passes (durable state). Self-scheduled thoughts
// (Metadata origin `self`/`tool`) have their priority clamped to the
// conservative band — a navi cannot enqueue its own work ahead
// of external work by default.
// SetAssembler installs the creation-time context assembler (ADR 0013
// decision 2). Enqueue calls it outside q.mu once the thought is validated,
// so a thought carries its assembled context and a thought that cannot be
// assembled is rejected at the door rather than mid-run. Set it before
// serving begins; with no assembler, Enqueue schedules as before.
func (q *Queue) SetAssembler(fn func(*Thought) error) {
	if fn == nil {
		q.assemble.Store(nil)
		return
	}
	q.assemble.Store(&fn)
}

// assembler returns the installed assembler, or nil. Safe to call from any
// goroutine, including while SetAssembler runs.
func (q *Queue) assembler() func(*Thought) error {
	if p := q.assemble.Load(); p != nil {
		return *p
	}
	return nil
}

func (q *Queue) Enqueue(t *Thought) error {
	if t.ID == "" {
		return fmt.Errorf("thought: enqueue requires an ID")
	}
	// A zero status means "a new thought": the caller is constructing
	// work to schedule, not asserting a lifecycle state, and making them
	// restate the queue's entry condition is a trap rather than a check.
	// Anything else must be pending — enqueueing a running or completed
	// thought is still an invalid transition.
	if t.Status == "" {
		t.Status = ThoughtPending
	}
	if t.Status != ThoughtPending {
		return fmt.Errorf("%w: enqueue requires pending status, got %s", ErrInvalidTransition, t.Status)
	}
	// A conversation is a foreground thought (ADR 0050 decisions 1 and 9):
	// normalize the role to Foreground here, at the creation door, so the
	// interactive lane (foreground slots, reservation) follows automatically
	// however the thought was built.
	if t.IsConversation() {
		t.Foreground = true
	}
	if origin, ok := t.Metadata["origin"]; ok && (origin == OriginSelf || origin == OriginTool) {
		t.Priority = t.EffectiveSelfPriority()
	}

	// Context assembly at the door (ADR 0013 decision 2). Runs outside q.mu:
	// the assembler reads the navi's compiled skills and in-RAM memory, never
	// the queue.
	if assemble := q.assembler(); assemble != nil {
		if err := assemble(t); err != nil {
			return fmt.Errorf("thought: enqueue %s: assemble: %w", t.ID, err)
		}
	}

	// Events collected under lock, emitted after unlock — OnEvent
	// handlers may re-enter the queue (reading a thought, for
	// example), which would deadlock if emit ran under q.mu.
	var evts []Event

	q.mu.Lock()
	if _, exists := q.findByID(t.ID); exists {
		q.mu.Unlock()
		return fmt.Errorf("thought: %w %s", ErrDuplicateID, t.ID)
	}
	if err := q.validateDeps(t); err != nil {
		q.mu.Unlock()
		return err
	}
	if err := q.checkChainCapLocked(t, &evts); err != nil {
		// Emit the refusal event after unlock so an observer sees the cap
		// bite even though the enqueue returned an error (NAVI-730).
		q.mu.Unlock()
		q.emit(evts)
		return err
	}

	steers, err := q.enqueueLocked(t, &evts)
	if err != nil {
		q.mu.Unlock()
		return err
	}
	// A newly enqueued thought may carry a DeferUntil nearer than any
	// pending one (NAVI-755): re-arm under the same lock hold.
	q.rearmDeferWakeLocked()
	q.mu.Unlock()

	q.emit(evts)
	// Steering runs outside the lock (ADR 0035 decision 3): the bridge is
	// injected code. A steered victim keeps running until it chooses to
	// park, so this is a delivery, not a state transition.
	q.deliverSteers(steers)
	return nil
}

// enqueueLocked commits a thought that has already passed the door checks
// (unique id, pending status, validateDeps): stamps timestamps, applies
// the reject policy and preemption, appends to pending, collects
// EventEnqueued, and dirty-marks it. InsertBetween composes it with a
// rewire under one q.mu hold (ADR 0051 decision 6). Returns the steering
// deliveries to run after unlock; an error leaves the queue untouched.
// Caller holds q.mu.
func (q *Queue) enqueueLocked(t *Thought, evts *[]Event) ([]string, error) {
	// Arrival time is the queue's tiebreak (ADR 0035 decision 4), so a
	// thought that arrives without one would tie with every other
	// unstamped arrival at the zero time. Stamp it here, at the door,
	// where "arrival" actually means something.
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}

	// Reject policy: reject when NO slot is immediately available and
	// the thought can't preempt one.
	if q.cfg.SlotExhaustion == PolicyReject && q.findSlotFor(t) == "" && q.preemptCandidate(t) == "" {
		return nil, fmt.Errorf("thought: all slots full (policy: reject)")
	}

	// Preemption: a high-priority thought with no free slot pauses the
	// lowest-priority running thought, freeing a slot for the next
	// claim. Paused thoughts resume via Resume.
	t.UpdatedAt = time.Now().UTC()
	q.pending = append(q.pending, t)
	q.sortPending()
	// Preemption only applies to claimable thoughts — a blocked one
	// (unsatisfied dependencies) cannot execute yet, so it must not preempt
	// anything. Without this check, an implicit-dep child at p1 would park
	// its own parent at p4 (NAVI-657).
	if q.findSlotFor(t) == "" && q.depsSatisfied(t) {
		if victim := q.preemptCandidate(t); victim != "" {
			q.preempt(victim, t, evts)
		}
	}
	collect(evts, EventEnqueued, t.ID, fmt.Sprintf("priority %d", t.EffectivePriority()))
	// NAVI-338 memory-first: mark dirty (in-memory, zero I/O in the
	// critical section); the flusher persists outside the lock.
	q.markDirty(t)
	steers := q.pendingSteers
	q.pendingSteers = nil
	return steers, nil
}

// Dequeue claims the highest-priority pending thought that is DUE and
// for which a slot is available, transitions it to running, and
// allocates the slot. Deferred thoughts are
// skipped until their not-before time passes — a deferred entry never
// blocks a due thought of any priority. Returns ok=false when nothing
// is claimable.
func (q *Queue) Dequeue() (*Thought, bool) {
	var evts []Event
	now := time.Now().UTC()

	q.mu.Lock()
	for i, t := range q.pending {
		if !t.Due(now) {
			continue // deferred: not claimable until defer_until passes
		}
		if !q.depsSatisfied(t) {
			continue // blocked: a dependency has not completed yet
		}
		slotID := q.findSlotFor(t)
		if slotID == "" {
			// ADR 0050 decision 7: a non-foreground preemptor may claim
			// the foreground slot its victim vacated, this run only.
			slotID = q.preemptClaimSlotFor(t)
		}
		if slotID == "" {
			continue
		}
		if err := t.Transition(ThoughtRunning); err != nil {
			continue
		}
		// A claimed turn consumes whatever input is already in Context, so
		// any stale unconsumed mark from a prior interrupted turn is cleared
		// here; only input that arrives AFTER the claim is unconsumed.
		delete(q.unconsumedInput, t.ID)
		// The preemption claim exemption is spent on this claim: a later
		// resume of the same thought is ordinary scheduling again.
		delete(q.preemptClaims, t.ID)
		q.claimSlot(t, slotID)
		q.pending = append(q.pending[:i], q.pending[i+1:]...)
		q.running = append(q.running, t)
		// A claim moved this thought out of pending and into the live set: the
		// remaining members of its lineage must be re-ranked now, or a sibling
		// keeps a stale bonus until some unrelated ordering path runs.
		q.sortPending()
		collect(&evts, EventStarted, t.ID, fmt.Sprintf("slot %s", slotID))
		// NAVI-338 memory-first: claim state change marks dirty (the
		// flusher persists outside the lock).
		q.markDirty(t)
		// Copy-in/copy-out: the worker/runner gets a Clone and owns it
		// until the thought reaches a terminal state. Runner mutations
		// (Checkpoint, and anything else) never race with external
		// GetThought readers — they work on the clone; the worker merges
		// the checkpoint back via Pause on cancellation/preemption.
		// Mutations to other fields (LogPath, Result, ...) are
		// isolated to the clone and discarded.
		claimed := t.Clone()
		q.mu.Unlock()

		// Emit outside q.mu — OnEvent handlers may re-enter the queue.
		q.emit(evts)

		return claimed, true
	}
	q.mu.Unlock()
	return nil, false
}

// BumpPriority changes a thought's priority and re-sorts the queue.
func (q *Queue) BumpPriority(id string, newPriority int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.lookup(id)
	if err != nil {
		return err
	}
	t.Priority = newPriority
	t.UpdatedAt = time.Now().UTC()
	q.sortPending()
	// NAVI-338: dirty mark (flusher persists outside the lock).
	q.markDirty(t)
	return nil
}

// Pause stops a running thought and frees its slot. The
// checkpoint passed here (typically the runner's snapshot) is stored
// on the thought for resume. Workers also use Pause to honour a
// preemption request — it clears the PreemptRequested flag.
// Pause parks a thought, recording no checkpoint.
//
// This is the form components get through ThoughtSystem: parking is a
// control action, and a connector has no business constructing the
// agent's serialized state. The checkpointed variant lives on the
// concrete type, where only the runtime can reach it.
func (q *Queue) Pause(id string) error { return q.PauseWithCheckpoint(id, nil) }

// PauseWithCheckpoint parks a thought and records the checkpoint the
// runner snapshotted, so a resumed thought continues rather than
// restarts (NAVI-338: the checkpoint is on disk at park time).
//
// A park through this path is DELIBERATE unless the thought already carries
// a preemption mark: a worker parking a preempted victim goes through
// ParkWithHandoff, which stamps the reason. This form is what a component or
// the park tool uses to stop work on purpose — and a deliberate park is
// never auto-resumed (ADR 0035 decision 8).
func (q *Queue) PauseWithCheckpoint(id string, checkpoint []byte) error {
	return q.park(id, checkpoint, "", false, "")
}

// ParkWithReason parks a thought deliberately and records the stated reason
// (ADR 0036 decision 5), so "I decided to come back to this" is recorded
// rather than inferred from a bare `paused`. It is the park a thought or an
// operator chooses — never auto-resumed (ADR 0035 decision 8) — and it takes
// no checkpoint, because the caller parking deliberately is not the runner
// mid-run (the runner's park goes through ParkWithHandoff).
func (q *Queue) ParkWithReason(id, reason string) error {
	return q.park(id, nil, ParkDeliberate, false, reason)
}

// ParkWithHandoff parks a thought and writes the runtime-synthesised handoff
// note (ADR 0035 decision 3). It is the path a preemption takes, on BOTH
// bands: a p0 cancel and a p1+ steer both land here, so the resume guarantee
// — "a resumed thought is never contextless" — holds uniformly rather than
// depending on how the interruption happened.
//
// The note is synthesised from what the runtime already has (prompt,
// context, the result reached) with NO model call, so p0 keeps its
// immediacy. It is a FLOOR: a thought that wrote its own handoff while it
// could (ADR 0037 decision 10) is better served by its own words, and the
// note does not overwrite a HandoffNote the thought already set.
//
// reason stamps ParkReason; it defaults to ParkPreempted because the only
// callers are the preemption paths. A park through the deliberate path
// (PauseWithCheckpoint) keeps whatever reason the thought already carries.
func (q *Queue) ParkWithHandoff(id string, checkpoint []byte, reason ParkReason) error {
	if reason == "" {
		reason = ParkPreempted
	}
	return q.park(id, checkpoint, reason, true, "")
}

// park is the one park path (ADR 0035 decision 3): it stamps the reason, so
// a preemption park is distinguishable from a deliberate one (ADR 0035
// decision 8), writes the handoff floor when withNote is set, records the
// stated reason when one is given, and persists the checkpoint synchronously.
func (q *Queue) park(id string, checkpoint []byte, reason ParkReason, withNote bool, note string) error {
	var evts []Event

	q.mu.Lock()
	err := q.parkLocked(id, checkpoint, reason, withNote, note, &evts)
	q.mu.Unlock()

	q.emit(evts)
	return err
}

// parkLocked is the parked transition shared by the public park forms and
// Queue.Update's lifecycle dispatch, so the transition matrix and the
// durability-critical synchronous write stay in one place. Caller holds
// q.mu; events are collected for emission after unlock.
//
// A park NEVER rewrites a live preemption edge (NAVI-949). When the thought
// carries ParkPreempted with a PreemptedBy that is still live — i.e. the
// preemptor named by the edge has not reached a terminal state — the edge is
// what the arrival stamped on the victim, not a choice the parking caller is
// making, and it is the only thing that lets resumeVictimsOf release the
// thought when the preemptor finishes. A steered victim that obeys its steer
// instruction by parking itself (`thoughts_update` pause + reason) must
// therefore keep ParkPreempted; the stated reason lands in ParkNote, which is
// where a stated reason belongs. Without this, the obedient path was the
// stranded one: parkLocked overwrote ParkPreempted with ParkDeliberate,
// IsPreemptionPark() went false, and the victim sat paused until someone
// resumed it by hand.
//
// The guard is deliberately narrow. A park with no live edge — no PreemptedBy,
// a preemptor already complete/failed/cancelled/awaiting_input (a dormant
// conversation has released its hold, ADR 0050 decision 7), or one that no
// longer exists — is an unambiguous choice and stamps its own reason as before:
// a deliberate pause is never auto-resumed (ADR 0035 decision 8), whatever
// stale fields a record carries. ParkInterrupted is the one park that
// supersedes a pending preemption (the shutdown itself resumes the victim, so
// the release edge is stale and is cleared).
func (q *Queue) parkLocked(id string, checkpoint []byte, reason ParkReason, withNote bool, note string, evts *[]Event) error {
	t, idx := q.findRunning(id)
	if t == nil {
		return fmt.Errorf("thought: %s: %w (not running)", id, ErrThoughtNotFound)
	}
	t.Checkpoint = checkpoint
	preemptionEdge := q.hasLivePreemptionEdgeLocked(t)
	if reason != "" {
		// Keep the preemption reason while the edge is live, whatever reason
		// the parking caller supplied: the edge, not the call, decides whether
		// the queue releases this thought when the preemptor finishes. A
		// shutdown park supersedes the edge instead (see above).
		if reason == ParkInterrupted {
			t.ParkReason = reason
			t.PreemptedBy = ""
		} else if !preemptionEdge {
			t.ParkReason = reason
		}
	} else if t.ParkReason == "" {
		// No reason supplied and none carried: this is a deliberate park.
		t.ParkReason = ParkDeliberate
	}
	if withNote || preemptionEdge {
		// The handoff floor is guaranteed on BOTH preemption paths (ADR 0035
		// decision 3: a resumed thought is never contextless). A victim that
		// parked itself while steered is a preemption park too, so it gets the
		// floor the pool-parked victim would have had when it is resumed.
		q.applyHandoffFloor(t, reason)
	}
	if note != "" {
		t.ParkNote = note
	}
	if err := t.Transition(ThoughtPaused); err != nil {
		return err
	}
	delete(q.unconsumedInput, id)
	q.freeSlot(id)
	// A preemption park that vacates a foreground slot grants the
	// non-foreground preemptor a one-run claim exemption for that slot
	// (ADR 0050 decision 7). Recorded at the park — the moment the slot is
	// actually freed — so the exemption exists only for the vacated slot,
	// only while the preemptor is pending, and only for a preemption park.
	if t.IsPreemptionPark() && t.SlotID != "" {
		if slot := q.slotBy(t.SlotID); slot != nil && slot.Foreground {
			if by, ok := q.findByID(t.PreemptedBy); ok && by.Status == ThoughtPending && !by.Foreground {
				q.preemptClaims[by.ID] = t.SlotID
			}
		}
	}
	t.SlotID = ""
	t.WorkerID = ""
	t.PreemptRequested = false
	t.SteerRequested = false
	q.running = append(q.running[:idx], q.running[idx+1:]...)
	q.paused = append(q.paused, t)
	// DURABILITY-CRITICAL (NAVI-338): park-with-checkpoint is the
	// kill-and-lose promise — the checkpoint MUST be on disk at park
	// time. Synchronous write, then emit.
	if err := q.syncSave(t); err != nil {
		return err
	}
	collect(evts, EventPaused, id, string(t.ParkReason))
	// A park blocks every dependent that waits on it (ADR 0015 decision 3:
	// a paused dependency is not complete). Surface that at park time
	// (NAVI-709): a deliberate park never resumes on its own, so a chain
	// whose predecessor parked is dead until the graph is rewired. The
	// event names the stranded dependents so the deadlock is observable
	// instead of silent; the preemption path resumes the victim and the
	// event is still honest (they ARE blocked while it is parked).
	if dep := q.pendingDependentsLocked(id); len(dep) > 0 {
		collect(evts, EventDependentsBlocked, id, "["+strings.Join(dep, " ")+"]")
	}
	return nil
}

// hasLivePreemptionEdgeLocked reports whether t is running under a live
// preemption edge: Queue.preempt stamped ParkPreempted and a PreemptedBy, and
// the thought named by PreemptedBy exists and still HOLDS the edge. Caller
// holds q.mu.
//
// "Holds the edge" excludes every state the queue treats as having released a
// preemption hold: complete, cancelled, and failed are terminal; an
// awaiting_input conversation went dormant at EndTurn and released its hold
// there (ADR 0050 decision 7 — EndTurn calls resumeVictimsOf when the
// conversation comes to rest), so it must not keep a steered victim
// auto-resumable through an idle chat. A PreemptedBy naming nothing is a
// dangling string. None of those is a preemption still owed a resume, so a
// park on top of one is a plain park.
//
// This mirrors IsPreemptionPark()'s structural test, with the extra
// live-preemptor check keeping a stale record from being kept alive.
func (q *Queue) hasLivePreemptionEdgeLocked(t *Thought) bool {
	if t == nil || t.ParkReason != ParkPreempted || t.PreemptedBy == "" {
		return false
	}
	by, ok := q.findByID(t.PreemptedBy)
	if !ok {
		return false
	}
	switch by.Status {
	case ThoughtComplete, ThoughtCancelled, ThoughtFailed, ThoughtAwaitingInput:
		return false
	}
	return true
}

// pendingDependentsLocked returns the ids of non-terminal thoughts whose
// DependsOn names id — pending, paused, and awaiting_input alike (an awaiting
// conversation's dependents are blocked the same way: it is not complete).
// Caller holds q.mu.
func (q *Queue) pendingDependentsLocked(id string) []string {
	var out []string
	for _, list := range [][]*Thought{q.pending, q.paused, q.awaiting} {
		for _, t := range list {
			for _, dep := range t.DependsOn {
				if dep == id {
					out = append(out, t.ID)
					break
				}
			}
		}
	}
	// Deterministic order: the event detail must not depend on slice order.
	slices.Sort(out)
	return out
}

// applyHandoffFloor writes the mechanical handoff note when the thought has
// not written one of its own. Caller holds q.mu. No model call: this is the
// whole point of the floor — it must land even when the victim was mid-step
// and could not respond. reason names the cause in the note, so a shutdown
// park does not tell the resumed thought it was preempted by urgent work. A
// steered victim that parked itself keeps its ParkPreempted edge (NAVI-949)
// and gets this same floor with reason ParkDeliberate (the caller's reason),
// which writes the "more urgent work" wording — correct, because the edge that
// survived IS the recorded interruption the victim will resume from.
func (q *Queue) applyHandoffFloor(t *Thought, reason ParkReason) {
	if t.HandoffNote != "" {
		return // the thought's own handoff is the ceiling; do not clobber it
	}
	var b strings.Builder
	if reason == ParkInterrupted {
		b.WriteString("Handoff (synthesised at park time): the navi shut down while this thought was running; it resumes from its checkpoint.\n")
	} else {
		b.WriteString("Handoff (synthesised at park time): this thought was interrupted by more urgent work.\n")
	}
	if t.PreemptedBy != "" {
		fmt.Fprintf(&b, "Interrupted by thought %s.\n", t.PreemptedBy)
	}
	if t.Prompt != "" {
		fmt.Fprintf(&b, "Task: %s\n", t.Prompt)
	}
	if t.Context != "" {
		fmt.Fprintf(&b, "Context it was given: %s\n", t.Context)
	}
	if t.Result != "" {
		fmt.Fprintf(&b, "Result reached before parking: %s\n", t.Result)
	}
	b.WriteString("Resume from the checkpoint and continue; this note is the mechanical floor, not a summary of progress.")
	t.HandoffNote = b.String()
}

// Resume moves a paused thought back to pending (it re-acquires a slot
// via the normal scheduling path).
func (q *Queue) Resume(id string) error {
	var evts []Event

	q.mu.Lock()
	err := q.resumeLocked(id, &evts)
	if err == nil {
		// A resumed thought rejoins pending (possibly with a DeferUntil)
		// and may become the nearest due time (NAVI-755).
		q.rearmDeferWakeLocked()
	}
	q.mu.Unlock()

	q.emit(evts)
	return err
}

// resumeLocked is the paused → pending path shared by Resume and
// Queue.Update's lifecycle dispatch. Caller holds q.mu.
func (q *Queue) resumeLocked(id string, evts *[]Event) error {
	t, idx := q.findIn(q.paused, id)
	if t == nil {
		return fmt.Errorf("thought: %s: %w (not paused)", id, ErrThoughtNotFound)
	}
	if err := t.Transition(ThoughtPending); err != nil {
		return err
	}
	q.paused = append(q.paused[:idx], q.paused[idx+1:]...)
	q.pending = append(q.pending, t)
	// The park is over: its reason (which now gates restart recovery for
	// ParkInterrupted), release edge and stated note all belonged to it, so
	// a thought that parks again records a fresh one. Leaving a stale
	// ParkInterrupted here would let a later deliberate pause be resurrected
	// on restart; a stale PreemptedBy would keep a dead release edge.
	t.ParkReason = ""
	t.PreemptedBy = ""
	t.ParkNote = ""
	t.PreemptRequested = false
	t.SteerRequested = false
	q.sortPending()
	// NAVI-338: dirty mark.
	q.markDirty(t)
	collect(evts, EventResumed, id, "")
	return nil
}

// Cancel a pending or paused thought (running thoughts must
// be paused/failed first). A cancelled thought can never complete, so
// its dependents are failed with a detail naming the dependency.
func (q *Queue) Cancel(id string) error {
	var evts []Event

	q.mu.Lock()
	err := q.cancelLocked(id, &evts)
	if err == nil {
		// A cancelled deferred thought must stop waking the pool
		// (NAVI-755): the timer is re-armed for the new nearest due time.
		q.rearmDeferWakeLocked()
	}
	q.mu.Unlock()
	q.emit(evts)
	return err
}

// cancelLocked is the pending/paused → cancelled path shared by Cancel and
// Queue.Update's lifecycle dispatch. Caller holds q.mu.
func (q *Queue) cancelLocked(id string, evts *[]Event) error {
	if t, idx := q.findRunning(id); t != nil {
		_ = idx // running thoughts cancel via Pause first
		return fmt.Errorf("thought: %s is running — pause it before cancelling", id)
	}
	if t, idx := q.findIn(q.pending, id); t != nil {
		if err := t.Transition(ThoughtCancelled); err != nil {
			return err
		}
		q.pending = append(q.pending[:idx], q.pending[idx+1:]...)
		q.running = append(q.running, t) // terminal: kept for inspection
		delete(q.preemptClaims, id)
		collect(evts, EventCancelled, id, "")
		// NAVI-338: dirty mark.
		q.markDirty(t)
		q.failDependents(id, "cancelled", evts)
		return nil
	}
	if t, idx := q.findIn(q.paused, id); t != nil {
		if err := t.Transition(ThoughtCancelled); err != nil {
			return err
		}
		q.paused = append(q.paused[:idx], q.paused[idx+1:]...)
		q.running = append(q.running, t)
		collect(evts, EventCancelled, id, "")
		// NAVI-338: dirty mark.
		q.markDirty(t)
		q.failDependents(id, "cancelled", evts)
		// A cancelled thought can never complete, so any victim it parked
		// would be stranded with a dangling PreemptedBy. Cancellation is a
		// terminal state, so it releases them exactly as a completion does.
		q.resumeVictimsOf(id, evts)
		return nil
	}
	if t, _ := q.findIn(q.awaiting, id); t != nil {
		// ADR 0050 decision 8: awaiting_input is a conversation waiting for
		// the user, not cancelled work; cancelling it is not its close path.
		return fmt.Errorf("%w: thought %s: awaiting_input cannot be cancelled (close the conversation instead)", ErrInvalidTransition, id)
	}
	return fmt.Errorf("thought: %s: %w", id, ErrThoughtNotFound)
}

// Complete marks a running thought complete (called by the worker).
// Complete marks a running thought complete and records its completion
// message. result is the runner's reported outcome; it is persisted so a
// thought's output is readable from the queue itself rather than only
// from its session transcript.
func (q *Queue) Complete(id string, result string) error {
	var evts []Event

	q.mu.Lock()
	t, idx := q.findRunning(id)
	if t == nil {
		q.mu.Unlock()
		return fmt.Errorf("thought: %s: %w (not running)", id, ErrThoughtNotFound)
	}
	if err := t.Transition(ThoughtComplete); err != nil {
		q.mu.Unlock()
		return err
	}
	t.Result = result
	delete(q.unconsumedInput, id)
	q.freeSlot(id)
	t.SlotID = ""
	t.WorkerID = ""
	t.PreemptRequested = false
	t.SteerRequested = false
	q.running = append(q.running[:idx], q.running[idx+1:]...)
	q.terminal = append(q.terminal, t)
	// NAVI-338: dirty mark.
	q.markDirty(t)
	collect(&evts, EventCompleted, id, "")
	// ADR 0035 decision 7: the preemptor finished, so the victim it parked
	// comes back from its checkpoint.
	q.resumeVictimsOf(id, &evts)
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// CloseAwaiting explicitly ends an awaiting conversation (ADR 0050 decision
// 10). It is the portal's "mark complete" gesture: validate that the thought
// is in awaiting_input (the lifecycle error names the state otherwise),
// transition it to complete — never cancelled — move it from q.awaiting to
// q.terminal, stamp Metadata[MetadataClosedBy] with source (the portal the
// close came from), dirty-mark it, and emit EventCompleted (detail closed) so
// the normal post-thought pipeline — planclose (ADR 0016), cleanup (ADR 0039),
// attribution (ADR 0027) — and the object surface observe a normal completion.
//
// The awaiting state holds no slot, so there is no slot to free and no worker
// to clear; the thought's Result stays as its last turn reported it. source is
// required: only a human-facing portal ends a conversation, and the record
// must say how it ended, so a blank source is rejected before any state
// changes. There is deliberately no idle sweep and no auto-close: a
// conversation stays in awaiting_input until a portal calls CloseAwaiting.
func (q *Queue) CloseAwaiting(id, source string) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return fmt.Errorf("thought: close awaiting %s: closed_by source is required", id)
	}
	var evts []Event

	q.mu.Lock()
	t, _, _, ok := q.locate(id)
	if !ok {
		q.mu.Unlock()
		return fmt.Errorf("thought: close awaiting %q: %w", id, ErrThoughtNotFound)
	}
	if t.Status != ThoughtAwaitingInput {
		err := fmt.Errorf("%w: thought %s: %s -> complete (CloseAwaiting requires awaiting_input)", ErrInvalidTransition, id, t.Status)
		q.mu.Unlock()
		return err
	}
	_, idx := q.findIn(q.awaiting, id)
	if idx < 0 {
		q.mu.Unlock()
		return fmt.Errorf("thought: close awaiting %s: awaiting_input thought not in the awaiting list", id)
	}
	if err := t.Transition(ThoughtComplete); err != nil {
		q.mu.Unlock()
		return err
	}
	q.awaiting = append(q.awaiting[:idx], q.awaiting[idx+1:]...)
	if t.Metadata == nil {
		t.Metadata = map[string]string{}
	}
	t.Metadata[MetadataClosedBy] = source
	q.terminal = append(q.terminal, t)
	delete(q.unconsumedInput, id)
	// NAVI-338: dirty mark.
	q.markDirty(t)
	collect(&evts, EventCompleted, id, DetailClosed)
	// ADR 0035 decision 7: a terminal thought releases any preemption victims
	// that still name it. Awaiting already released them at turn end, so this
	// is normally a no-op; it keeps the terminal path uniform with Complete.
	q.resumeVictimsOf(id, &evts)
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// EndTurn finishes a running thought's turn when the runner returns normally.
//
// For a one-shot thought it is Complete: the pre-conversation behaviour is
// unchanged. For a conversation (IsConversation) it is the turn-end decision
// of ADR 0050 decision 5: input that arrived mid-turn and is unconsumed
// returns the conversation to pending (auto-continue, no dormancy gap); with
// no new input the conversation becomes awaiting_input (dormant, holding no
// slot, waiting for Respond). Either way the slot is released and the thought
// leaves q.running.
//
// The unconsumed-input mark is consumed here atomically under q.mu, so input
// racing the turn-end boundary is never lost: either it is seen by this
// decision (→ pending) or it arrives after the transition (RouteMessage wakes
// the awaiting conversation).
//
// Entering awaiting_input with no unconsumed input opens the queue back up:
// the conversation gives up its preemption hold, so preemption-parked victims
// (PreemptedBy == this thought) are resumed like any finished preemptor's. An
// auto-continue (unconsumed input → pending) does NOT release them — the
// conversation is still continuing its work. Dependents stay blocked: an
// awaiting conversation is not complete.
func (q *Queue) EndTurn(id string, result string) error {
	q.mu.Lock()
	t, idx := q.findRunning(id)
	if t == nil {
		q.mu.Unlock()
		return fmt.Errorf("thought: %s: %w (not running)", id, ErrThoughtNotFound)
	}
	if !t.IsConversation() {
		q.mu.Unlock()
		return q.Complete(id, result)
	}

	unconsumed := q.unconsumedInput[id]
	delete(q.unconsumedInput, id)
	// The matrix only admits running→awaiting_input→pending for auto-continue
	// (ADR 0050 decision 2), so the conversation passes through awaiting_input
	// atomically without resting there. The outcome emits ONE event:
	// EventAwaitingInput when it rests dormant, EventResumed (detail
	// auto-continued) when it returns to pending — observers tracking the
	// lifecycle see the turn end without a phantom dormancy state.
	if err := t.Transition(ThoughtAwaitingInput); err != nil {
		q.mu.Unlock()
		return err
	}
	if unconsumed {
		if err := t.Transition(ThoughtPending); err != nil {
			q.mu.Unlock()
			return err
		}
	}
	t.Result = result
	// Any conversation turn ends with the slot released: awaiting_input (and
	// the pending auto-continue state between turns) holds no slot (ADR 0050
	// decision 3).
	q.freeSlot(id)
	t.SlotID = ""
	t.WorkerID = ""
	t.PreemptRequested = false
	t.SteerRequested = false
	q.running = append(q.running[:idx], q.running[idx+1:]...)
	var evts []Event
	if unconsumed {
		q.pending = append(q.pending, t)
		q.sortPending()
		collect(&evts, EventResumed, id, DetailAutoContinued)
	} else {
		q.awaiting = append(q.awaiting, t)
		collect(&evts, EventAwaitingInput, id, "")
		// Resting in awaiting_input releases the conversation's preemption
		// hold: parked victims resume to pending (and their EventResumed
		// also wakes the pool), while dependents remain blocked because
		// the conversation is not complete.
		q.resumeVictimsOf(id, &evts)
	}
	// NAVI-338: dirty mark.
	q.markDirty(t)
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// Respond wakes an awaiting conversation with a message (ADR 0050 decision 6).
//
// It validates that the thought is in awaiting_input (a lifecycle error naming
// the state otherwise), appends msg to Context on the existing newline
// boundary, transitions the thought to pending at its own priority — ordered by
// the derived-rank comparator (urgency asc, then chain bonus asc, then arrival
// asc, then id asc; ADR 0055), so the conversation keeps its arrival position
// within its band — dirty-marks it, and emits the wake
// (EventResumed) plus the delivery ack (EventMessageRouted) so observers wake
// a worker and portals see the delivery. There is no priority parameter in v1.
func (q *Queue) Respond(id, msg string) error {
	var evts []Event

	q.mu.Lock()
	t, _, idx, ok := q.locate(id)
	if !ok {
		q.mu.Unlock()
		err := fmt.Errorf("thought: respond %q: %w", id, ErrThoughtNotFound)
		q.emit(rejectedAck(id, PathNone, err))
		return err
	}
	if t.Status != ThoughtAwaitingInput {
		err := fmt.Errorf("%w: thought %s: %s -> pending (Respond requires awaiting_input)", ErrInvalidTransition, id, t.Status)
		q.mu.Unlock()
		q.emit(rejectedAck(id, PathNone, err))
		return err
	}
	if err := q.respondLocked(t, idx, msg, PathRespond, &evts); err != nil {
		q.mu.Unlock()
		q.emit(rejectedAck(id, PathRespond, err))
		return err
	}
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// respondLocked performs the awaiting_input → pending wake shared by Respond
// and RouteMessage's awaiting_input path. t is the thought at index idx in
// q.awaiting. Events are collected for the caller to emit after unlocking.
// Caller holds q.mu.
func (q *Queue) respondLocked(t *Thought, idx int, msg string, path DeliveryPath, evts *[]Event) error {
	t.AppendMessage(msg)
	if err := t.Transition(ThoughtPending); err != nil {
		return err
	}
	q.awaiting = append(q.awaiting[:idx], q.awaiting[idx+1:]...)
	q.pending = append(q.pending, t)
	q.sortPending()
	// NAVI-338: dirty mark.
	q.markDirty(t)
	collect(evts, EventResumed, t.ID, DetailResponded)
	*evts = append(*evts, routedAck(t.ID, path, Delivered))
	return nil
}

// Fail marks a running thought failed (called by the worker on error).
// Dependents are failed too (with a detail naming the dependency): a
// failed dependency can never release them, so hanging is not an option.
func (q *Queue) Fail(id string, detail string) error {
	var evts []Event

	q.mu.Lock()
	t, idx := q.findRunning(id)
	if t == nil {
		q.mu.Unlock()
		return fmt.Errorf("thought: %s: %w (not running)", id, ErrThoughtNotFound)
	}
	if err := t.Transition(ThoughtFailed); err != nil {
		q.mu.Unlock()
		return err
	}
	delete(q.unconsumedInput, id)
	q.freeSlot(id)
	t.SlotID = ""
	t.WorkerID = ""
	t.PreemptRequested = false
	// A steer is consumed by the run it was delivered to: a retried thought
	// must not be parked by a stale steer from a preemptor that is long
	// gone.
	t.SteerRequested = false
	q.running = append(q.running[:idx], q.running[idx+1:]...)
	q.pending = append(q.pending, t) // failed awaits Retry
	collect(&evts, EventFailed, id, detail)
	// NAVI-338: dirty mark.
	q.markDirty(t)
	q.failDependents(id, "failed", &evts)
	// A failed preemptor releases its victims (ADR 0035 decision 7): the
	// reason for the interruption is gone, and leaving them parked would
	// make a failed high-priority thought destroy the work it interrupted.
	q.resumeVictimsOf(id, &evts)
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// resumeVictimsOf releases the thoughts this one parked (ADR 0035
// decision 7): a preempted victim resumes automatically when its preemptor
// reaches a terminal state. The reason the interruption existed is gone
// once the preemptor is done — whether it completed, failed, or was
// cancelled — and leaving the victim parked would make a failed
// high-priority thought silently destroy the work it interrupted.
//
// Only a PREEMPTION park is released: a thought paused by an operator, by a
// thoughts_update, or by a deliberate shelf keeps ParkReason != preempted
// and stays paused, because the queue must not resurrect work someone chose
// to stop. A victim that was resumed and then preempted again by a newer
// arrival carries the newer PreemptedBy (latest wins), so it is released by
// that arrival rather than by this one — which is also why the release graph
// is acyclic: a preemptor must strictly outrank the victim it parks.
//
// Resuming releases a chain head, so a plan continues where it left off
// (ADR 0015). The resumed thought rejoins at its own priority with its
// original arrival time (ADR 0035 decision 9) — it does not jump the queue.
//
// Caller holds q.mu.
func (q *Queue) resumeVictimsOf(preemptorID string, evts *[]Event) {
	// The preemptor is done (or its victims are released), so any unspent
	// foreground claim exemption it held is void.
	delete(q.preemptClaims, preemptorID)
	for _, t := range append(append([]*Thought{}, q.paused...), q.pending...) {
		if t.PreemptedBy != preemptorID || !t.IsPreemptionPark() {
			continue
		}
		_, idx := q.findIn(q.paused, t.ID)
		if idx < 0 {
			continue
		}
		if err := t.Transition(ThoughtPending); err != nil {
			continue
		}
		t.ParkReason = ""
		t.PreemptedBy = ""
		t.ParkNote = ""
		q.paused = append(q.paused[:idx], q.paused[idx+1:]...)
		q.pending = append(q.pending, t)
		q.markDirty(t)
		collect(evts, EventResumed, t.ID, fmt.Sprintf("preemptor %s finished", preemptorID))
	}
	q.sortPending()
	// A resumed victim may carry a DeferUntil that becomes the nearest due
	// time (NAVI-755), so re-arm the defer wake for the new pending set.
	q.rearmDeferWakeLocked()
}

// clearVictimEdges drops dangling release edges before a thought record is
// removed: a victim whose preemptor was deleted can never be released by it,
// so the edge is cleared and the victim is resumed rather than stranded
// (ADR 0035 decision 7). Caller holds q.mu.
func (q *Queue) clearVictimEdges(preemptorID string, evts *[]Event) {
	delete(q.preemptClaims, preemptorID)
	for _, t := range append(append([]*Thought{}, q.paused...), q.pending...) {
		if t.PreemptedBy != preemptorID {
			continue
		}
		if t.IsPreemptionPark() {
			_, idx := q.findIn(q.paused, t.ID)
			if idx >= 0 {
				if err := t.Transition(ThoughtPending); err == nil {
					q.paused = append(q.paused[:idx], q.paused[idx+1:]...)
					q.pending = append(q.pending, t)
					collect(evts, EventResumed, t.ID, fmt.Sprintf("preemptor %s deleted", preemptorID))
				}
			}
		}
		t.ParkReason = ""
		t.PreemptedBy = ""
		t.ParkNote = ""
		q.markDirty(t)
	}
	q.sortPending()
}

// Config returns the queue's resolved configuration — the values it was
// built with after NewQueue normalised the defaults (SlotExhaustion is never
// empty). This is the effective config a read-only view (the navi_config
// object type, NAVI-705) reports; it is a value copy, so a caller cannot
// mutate the queue through it.
func (q *Queue) Config() Config {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.cfg
}

// GetThoughts returns all known thoughts.
func (q *Queue) GetThoughts() []*Thought {
	q.mu.Lock()
	defer q.mu.Unlock()
	all := make([]*Thought, 0, len(q.pending)+len(q.running)+len(q.paused)+len(q.awaiting)+len(q.terminal))
	all = append(all, q.pending...)
	all = append(all, q.running...)
	all = append(all, q.paused...)
	all = append(all, q.awaiting...)
	all = append(all, q.terminal...)
	out := make([]*Thought, len(all))
	for i, t := range all {
		out[i] = t.Clone()
	}
	return out
}

// NewestPersisted returns the newest timestamp among the thoughts the queue
// holds (UpdatedAt, CreatedAt, DeferUntil — max of the three over every
// thought). Zero when the queue has no thoughts. It is a read-only floor for
// the clock-plausibility check (NAVI-414): a wall clock earlier than a
// timestamp this navi wrote in its own past is implausible, and a deferred
// thought will never become due until the clock is corrected. It is NOT a
// lower bound for the forward case — a long power-off legitimately leaves now
// far ahead of the newest persisted timestamp.
func (q *Queue) NewestPersisted() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	var newest time.Time
	bump := func(t time.Time) {
		if t.After(newest) {
			newest = t
		}
	}
	for _, list := range [][]*Thought{q.pending, q.running, q.paused, q.awaiting, q.terminal} {
		for _, t := range list {
			bump(t.UpdatedAt)
			bump(t.CreatedAt)
			bump(t.DeferUntil)
		}
	}
	return newest
}

// GetThought returns a copy of a thought by ID. If the thought has
// already left memory (terminal), it is loaded from the store.
func (q *Queue) GetThought(id string) (*Thought, error) {
	q.mu.Lock()
	t, ok := q.findByID(id)
	if ok {
		cp := t.Clone()
		q.mu.Unlock()
		return cp, nil
	}
	q.mu.Unlock()

	if q.store != nil {
		return q.store.LoadThought(id)
	}
	return nil, fmt.Errorf("thought: %s: %w", id, ErrThoughtNotFound)
}

// PendingDependents returns the ids of thoughts that are waiting on id — the
// pending, paused or awaiting_input dependents whose DependsOn names it. A
// parked thought can
// never complete, so these are the thoughts a deliberate park strands
// (NAVI-709/NAVI-723): the queue does not release them, and this is how a
// runtime surfaces a mis-park rather than leaving it to be found in the
// database.
func (q *Queue) PendingDependents(id string) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []string
	for _, list := range [][]*Thought{q.pending, q.paused, q.awaiting} {
		for _, t := range list {
			for _, dep := range t.DependsOn {
				if dep == id {
					out = append(out, t.ID)
					break
				}
			}
		}
	}
	return out
}

// ── internals ────────────────────────────────────────────────────────────

// findSlotFor returns a free slot ID for the thought, preferring
// reserved slots for high-priority thoughts and never giving a reserved
// slot to a low-priority thought while a normal one might free up.
func (q *Queue) findSlotFor(t *Thought) string {
	// Reserved-slot eligibility is a capacity policy, unrelated to
	// preemption (see reservedSlotBand).
	high := t.EffectivePriority() <= reservedSlotBand
	var normalFree, foregroundFree string
	for _, s := range q.slots {
		if s.ThoughtID != "" {
			continue
		}
		if s.Foreground {
			// Foreground reservation: held for foreground
			// thoughts only — daemon backlog cannot starve the
			// interactive session, and a foreground thought prefers its
			// reserved slot over consuming shared capacity.
			if t.Foreground && foregroundFree == "" {
				foregroundFree = s.ID
			}
			continue
		}
		if s.Reserved {
			if high && normalFree == "" {
				normalFree = s.ID // priority thoughts fill reserved slots first
			}
			continue
		}
		if normalFree == "" {
			normalFree = s.ID
		}
	}
	// Foreground thoughts prefer their reserved slot, then normal
	// capacity (schedulable like any other).
	if t.Foreground && foregroundFree != "" {
		return foregroundFree
	}
	return normalFree
}

// preemptClaimSlotFor returns the vacated foreground slot a non-foreground
// preemptor may claim for this run (ADR 0050 decision 7). It is the narrow
// claim-path exemption from the foreground reservation: only a thought that
// preempted a foreground victim, only the slot that victim vacated, and only
// until that claim is made. findSlotFor itself is untouched, so ordinary
// scheduling never hands reserved capacity to non-foreground work.
// Caller holds q.mu.
func (q *Queue) preemptClaimSlotFor(t *Thought) string {
	if t.Foreground {
		return "" // findSlotFor already serves foreground thoughts
	}
	slotID, ok := q.preemptClaims[t.ID]
	if !ok {
		return ""
	}
	slot := q.slotBy(slotID)
	if slot == nil || !slot.Foreground || slot.ThoughtID != "" {
		return ""
	}
	return slotID
}

// preemptCandidate picks the running thought the given thought may preempt.
//
// The rule is strictly-higher-wins and nothing else (ADR 0035 decision 2):
// the pending thought must be strictly more urgent (numerically lower) than
// the victim. The old fixed HighPriorityThreshold gate is gone — it encoded
// "only genuinely urgent things interrupt", which is the wrong rule for a
// navi juggling a chaotic inbound stream where RELATIVE order is what keeps
// the work sane. A p5 arriving while a p7 runs now preempts.
//
// Equal priority never preempts: two equally urgent things do not outrank
// each other, and swapping a nearly-finished urgent task for a fresh one is
// strictly worse. What happens instead is decided by slots (ADR 0035
// decision 10): a p0 with a free slot runs alongside a running p0; with no
// free slot it queues behind.
//
// Slot-type rule (foreground reservation, ADR 0050 decision 7): a
// foreground-slot victim is NOT protected from a strictly-higher-priority
// non-foreground preemptor. The old guard skipped foreground victims for
// non-foreground preemptors because the freed slot seemed unclaimable; that
// is reversed — a p0 outage must not wait behind an interactive thought. The
// freed foreground slot is usable by the preemptor through a one-run claim
// exemption recorded at the victim's park (see preemptClaims), not by
// widening findSlotFor, so the reservation still holds for ordinary
// scheduling. The victim is chosen by the strict priority rule first: equal or
// lower priority never preempts. At an equal victim priority the choice is
// lexicographic — a strictly shallower chainDepth wins, compared inline in
// preferVictimOnTie — and slot type is only a strict secondary at equal depth
// (`preferNormalSlotVictim`).
func (q *Queue) preemptCandidate(t *Thought) string {
	victimID := ""
	victimPrio := 0
	for _, r := range q.running {
		if r.EffectivePriority() <= t.EffectivePriority() {
			continue // can only preempt strictly lower priority
		}
		if victimID == "" || r.EffectivePriority() > victimPrio ||
			(r.EffectivePriority() == victimPrio && q.preferVictimOnTie(t, r, victimID)) {
			victimID = r.ID
			victimPrio = r.EffectivePriority()
		}
	}
	return victimID
}

// chainDepth counts the transitive DependsOn predecessors of t that have
// reached ThoughtComplete — the chain work already invested behind t. A
// predecessor that is missing, or that is not complete (pending, running,
// paused, failed, cancelled), does not count and is not walked through: only
// completion satisfies a dependency (ADR 0015 decision 3). The graph is
// acyclic (validated at the door), and a visited set keeps a diamond from
// being counted twice. lookup resolves an id to its thought — pass
// q.findByID, which also finds completed thoughts in q.terminal. Caller
// holds q.mu. Read-only and side-effect free.
func chainDepth(t *Thought, lookup func(string) (*Thought, bool)) int {
	if t == nil || lookup == nil {
		return 0
	}
	seen := map[string]bool{t.ID: true}
	depth := 0
	var walk func(th *Thought)
	walk = func(th *Thought) {
		for _, dep := range th.DependsOn {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			d, ok := lookup(dep)
			if !ok || d.Status != ThoughtComplete {
				continue // not complete: no investment behind it, and no walk through it
			}
			depth++
			walk(d)
		}
	}
	walk(t)
	return depth
}

// preferVictimOnTie decides between two running victims of equal priority. The
// comparison is lexicographic: chain depth comes FIRST — a strictly shallower
// chainDepth wins. Parking a fresh head costs one warm-up; parking a mid-chain
// head discards the progress of predecessors that already completed. Both
// depths are computed once, here, and compared inline: keeping the comparison
// in this method leaves no parameter that exists only as a nil guard. Slot type
// is a strict secondary, consulted only at equal depth — equal depths fall
// through to preferNormalSlotVictim. A strictly higher-priority preemptor is
// unaffected either way (ADR 0035 decision 2). The guard below stays: the
// fallthrough dereferences t.Foreground with no nil check of its own. Caller
// holds q.mu.
func (q *Queue) preferVictimOnTie(t, candidate *Thought, currentID string) bool {
	if t == nil || candidate == nil || currentID == "" {
		return false
	}
	current, ok := q.findByID(currentID)
	if !ok {
		return false
	}
	candDepth := chainDepth(candidate, q.findByID)
	curDepth := chainDepth(current, q.findByID)
	if candDepth != curDepth {
		return candDepth < curDepth
	}
	return q.preferNormalSlotVictim(t, candidate, currentID)
}

// preferNormalSlotVictim breaks a tie between two equally-low-priority victims:
// a non-foreground preemptor prefers a victim on a normal slot, whose freed
// slot it can claim by ordinary scheduling, over one on a foreground slot
// (which it only reaches through the cross-lane claim exemption). It is a
// preference, not a guard — a foreground victim stays eligible either way.
// Caller holds q.mu.
func (q *Queue) preferNormalSlotVictim(t, candidate *Thought, currentID string) bool {
	if t.Foreground {
		return false
	}
	current, ok := q.findByID(currentID)
	if !ok {
		return false
	}
	candSlot := q.slotBy(candidate.SlotID)
	curSlot := q.slotBy(current.SlotID)
	candForeground := candSlot != nil && candSlot.Foreground
	curForeground := curSlot != nil && curSlot.Foreground
	return curForeground && !candForeground
}

// preempt makes a running victim yield to a strictly-higher-priority
// arrival. The WAY it yields depends on the preemptor's band (ADR 0035
// decision 3), and the two mechanisms are genuinely different:
//
//   - preemptor priority 0: CANCEL. The victim is stopped immediately —
//     PreemptRequested → the pool cancels its ctx → the runner snapshots
//     its checkpoint → the worker parks it. It does not reason about it and
//     does not choose, because nothing it is doing matters as much as
//     stopping. This is for an outage. The cost is an abrupt checkpoint that
//     may land mid-step.
//   - preemptor priority ≥1: STEER. The victim is TOLD to put its work down
//     at the turn boundary (RouteMessage → Agent.Steer) and parks at a point
//     it chooses, which is what makes the handoff better. Steering is
//     ADVISORY: it never sets PreemptRequested, because a steered victim that
//     is also cancelled is a p0 with a delay, and the handoff-quality
//     difference the ADR is built on would not exist.
//
// Both bands record PreemptedBy on the victim (the release edge for
// automatic resumption, ADR 0035 decision 7) and ParkReason = preempted. The
// handoff note is written at park time on both paths — by ParkWithHandoff —
// so the resume guarantee holds uniformly rather than depending on how the
// interruption happened.
//
// The caller holds q.mu; the steering router is invoked outside it.
func (q *Queue) preempt(victimID string, by *Thought, evts *[]Event) {
	t, ok := q.findByID(victimID)
	if !ok || t.Status != ThoughtRunning {
		return
	}
	// The release edge and the park reason are stamped for BOTH bands, so a
	// victim's park is legibly a preemption park however it yields, and the
	// queue knows what to resume when the preemptor finishes.
	if t.PreemptedBy != "" && t.PreemptedBy != by.ID {
		// Latest preemptor wins; any unspent claim exemption the previous
		// preemptor held is void.
		delete(q.preemptClaims, t.PreemptedBy)
	}
	t.PreemptedBy = by.ID
	t.ParkReason = ParkPreempted

	if by.EffectivePriority() == 0 {
		// Cancel: cooperative, but the victim does not cooperate in
		// choosing the stopping point. The pool cancels the run ctx; the
		// runner snapshots; the worker parks with the handoff floor.
		t.PreemptRequested = true
		q.markDirty(t)
		collect(evts, EventPreempted, victimID, fmt.Sprintf("cancelled by %s (priority 0)", by.ID))
		return
	}

	// Steer: mark the advisory request (no cancellation) and record the
	// event. The instruction is delivered through the routing bridge —
	// which runs OUTSIDE q.mu — so the caller emits a steer request and
	// the delivery happens after unlock (see emitSteers).
	t.SteerRequested = true
	q.markDirty(t)
	collect(evts, EventPreempted, victimID, fmt.Sprintf("steered by %s (priority %d)", by.ID, by.EffectivePriority()))
	q.pendingSteers = append(q.pendingSteers, victimID)
}

// SteerInstruction is the message delivered to a victim that a
// strictly-higher-priority thought preempts (ADR 0035 decision 3).
//
// It is deliberately SHORT: the procedure lives in the core thoughts skill
// (`skill.CoreThoughts`, the "Being interrupted" section), which is auto-loaded
// and therefore already in front of every thought. Repeating the procedure here
// would give two copies of the same instruction to keep in step, and the
// injected copy would be the one that drifted — a thought would then be told to
// park in terms its skill does not teach. This message states what is happening
// and points at the guidance; the guidance owns how to obey it.
//
// It must stay ACTIONABLE on its own terms: a steered thought that cannot tell
// it is being asked to yield keeps running while the more urgent work waits,
// which is worse than a cancellation.
const SteerInstruction = "More urgent work has arrived and this thought is being asked to yield. Put your work down at a natural stopping point — finish the step you are in, record what the next run needs, park this thought with a stated reason, and stop. You will be resumed from your checkpoint once the urgent work is done. See the 'Being interrupted' guidance in your core thoughts skill."

// deliverSteers invokes the steering bridge for each victim parked in the
// steering band. MUST be called without q.mu held: the router is injected
// code (the runtime's agent bridge) and must never run under the lock.
func (q *Queue) deliverSteers(ids []string) {
	if len(ids) == 0 {
		return
	}
	q.mu.Lock()
	router := q.steeringRouter
	q.mu.Unlock()
	if router == nil {
		return
	}
	for _, id := range ids {
		// A failed steer is not fatal: the victim keeps running, which is
		// the accepted guidance-failure mode (NAVI-582), not a reason to
		// cancel it.
		_ = router(id, SteerInstruction)
	}
}

// claimSlot moves a thought to running on the given slot. Caller holds mu.
func (q *Queue) claimSlot(t *Thought, slotID string) {
	for i, s := range q.slots {
		if s.ID == slotID && s.ThoughtID == "" {
			q.slots[i].ThoughtID = t.ID
			q.slots[i].WorkerID = fmt.Sprintf("worker-%s", strings.TrimPrefix(slotID, "slot-"))
			t.SlotID = slotID
			t.WorkerID = q.slots[i].WorkerID
			// A preemption claim exemption is for the vacated slot only;
			// once another thought holds that slot the exemption is dead.
			for id, sid := range q.preemptClaims {
				if sid == slotID && id != t.ID {
					delete(q.preemptClaims, id)
				}
			}
			break
		}
	}
}

// freeSlot releases the slot held by a thought.
func (q *Queue) freeSlot(thoughtID string) {
	for i, s := range q.slots {
		if s.ThoughtID == thoughtID {
			q.slots[i].ThoughtID = ""
			q.slots[i].WorkerID = ""
			return
		}
	}
}

func (q *Queue) findByID(id string) (*Thought, bool) {
	if t, _ := q.findIn(q.pending, id); t != nil {
		return t, true
	}
	if t, _ := q.findIn(q.running, id); t != nil {
		return t, true
	}
	if t, _ := q.findIn(q.paused, id); t != nil {
		return t, true
	}
	if t, _ := q.findIn(q.awaiting, id); t != nil {
		return t, true
	}
	if t, _ := q.findIn(q.terminal, id); t != nil {
		return t, true
	}
	return nil, false
}

func (q *Queue) lookup(id string) (*Thought, error) {
	if t, ok := q.findByID(id); ok {
		return t, nil
	}
	return nil, fmt.Errorf("thought: %s: %w", id, ErrThoughtNotFound)
}

func (q *Queue) findRunning(id string) (*Thought, int) {
	for i, t := range q.running {
		if t.ID == id && t.Status == ThoughtRunning {
			return t, i
		}
	}
	return nil, -1
}

func (q *Queue) findIn(list []*Thought, id string) (*Thought, int) {
	for i, t := range list {
		if t.ID == id {
			return t, i
		}
	}
	return nil, -1
}

// slotAvailableFor reports whether any slot could serve the thought
// right now.
func (q *Queue) slotAvailableFor(t *Thought) bool {
	return q.findSlotFor(t) != ""
}

func (q *Queue) save(t *Thought) error {
	if q.store == nil {
		return nil
	}
	return q.store.SaveThought(t)
}

// Retry returns a failed thought to the pending queue for
// re-acquisition (failed → pending).
func (q *Queue) Retry(id string) error {
	var evts []Event

	q.mu.Lock()
	err := q.retryLocked(id, &evts)
	if err == nil {
		// Retry puts the thought back in pending; its DeferUntil (if any)
		// must re-arm the wake timer (NAVI-755).
		q.rearmDeferWakeLocked()
	}
	q.mu.Unlock()

	q.emit(evts)
	return err
}

// retryLocked is the failed → pending path shared by Retry and
// Queue.Update's lifecycle dispatch. Caller holds q.mu.
func (q *Queue) retryLocked(id string, evts *[]Event) error {
	// Fail parks failed thoughts in q.pending: flip in place —
	// appending again would duplicate the entry (ghost thought).
	if t, _ := q.findIn(q.pending, id); t != nil {
		if t.Status != ThoughtFailed {
			return fmt.Errorf("thought: %s: %w: status %s is not failed", id, ErrInvalidTransition, t.Status)
		}
		if err := t.Retry(); err != nil {
			return err
		}
		q.sortPending()
		collect(evts, EventEnqueued, id, "retry")
		// NAVI-338: dirty mark.
		q.markDirty(t)
		return nil
	}

	// Coming from elsewhere (e.g. the terminal list): re-queue.
	t, err := q.lookup(id)
	if err != nil {
		return err
	}
	if err := t.Retry(); err != nil {
		return err
	}
	q.pending = append(q.pending, t)
	if _, idx := q.findIn(q.terminal, id); idx >= 0 {
		q.terminal = append(q.terminal[:idx], q.terminal[idx+1:]...)
	}
	q.sortPending()
	collect(evts, EventEnqueued, id, "retry")
	// NAVI-338: dirty mark.
	q.markDirty(t)
	return nil
}

// rearmDeferWakeLocked re-arms the single defer timer for the nearest
// pending DeferUntil (NAVI-755). It is called at the end of every transition
// that can change the set of deferred thoughts — enqueue, adopt, resume,
// retry, cancel, delete — so a moved deferral never fires at the stale time
// and a cancelled deferred thought wakes nothing. The generation bump
// invalidates any callback already in flight for the previous timer.
// Caller holds q.mu.
func (q *Queue) rearmDeferWakeLocked() {
	q.deferGen++
	if q.deferWake != nil {
		q.deferWake.Stop()
		q.deferWake = nil
	}
	next := q.nextDeferLocked()
	if next.IsZero() {
		return
	}
	gen := q.deferGen
	// A due time already in the past still needs a wake: the caller may
	// have enqueued a thought whose DeferUntil passed while it was being
	// built, and the pool may be asleep on n.dispatch.wake.
	delay := time.Until(next)
	if delay < 0 {
		delay = 0
	}
	// The callback captures only gen — never the timer — so re-arming
	// (which Stopped the previous timer) cannot race with a callback that
	// is already running: the generation check under q.mu retires it.
	q.deferWake = time.AfterFunc(delay, func() {
		q.deferWakeFired(gen)
	})
}

// nextDeferLocked returns the earliest DeferUntil among pending thoughts
// (Status pending and in q.pending) — including one already in the past, so
// the caller arms with delay 0 and the pool gets an EventDeferDue wake for
// it. A past-due pending thought can arise from an adopted or recovered
// row whose deferral lapsed while the navi was down; skipping it would
// leave it without a timer. Zero means there is nothing to wait for.
// Caller holds q.mu.
func (q *Queue) nextDeferLocked() time.Time {
	var nearest time.Time
	for _, t := range q.pending {
		if t.Status != ThoughtPending || t.DeferUntil.IsZero() {
			continue
		}
		if nearest.IsZero() || t.DeferUntil.Before(nearest) {
			nearest = t.DeferUntil
		}
	}
	return nearest
}

// deferWakeFired is the timer callback: if the generation still matches, the
// nearest due time is this timer's, and a thought is still due at that time,
// emit EventDeferDue so the execution pool drains the now-due thought.
func (q *Queue) deferWakeFired(gen uint64) {
	q.mu.Lock()
	if q.deferGen != gen {
		q.mu.Unlock()
		return // superseded: the timer was re-armed for a different due time
	}
	now := time.Now().UTC()
	ids := q.dueNowLocked(now)
	// Re-arm for the NEXT future DeferUntil before releasing the lock: a
	// queue holding two differently-deferred pending thoughts would
	// otherwise strand the later one — the timer is consumed by this wake
	// and nothing else would emit EventDeferDue for it (NAVI-755). The
	// re-arm bumps deferGen, which is fine: this callback's own generation
	// check has already passed.
	q.rearmDeferWakeLocked()
	q.mu.Unlock()
	for _, id := range ids {
		// One event per due thought so observers (and the pool) can key on
		// the id. The at-most-one-per-wake rule: a timer that fires at a
		// deferred thought's time emits for every thought whose deferral
		// is now due, so a second thought sharing the time is not skipped.
		q.emit([]Event{{Kind: EventDeferDue, ThoughtID: id, At: now}})
	}
}

// dueNowLocked returns the ids of pending thoughts whose DeferUntil has
// passed at now. Caller holds q.mu.
func (q *Queue) dueNowLocked(now time.Time) []string {
	var ids []string
	for _, t := range q.pending {
		if t.Status != ThoughtPending || t.DeferUntil.IsZero() {
			continue
		}
		if t.Due(now) {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// collect appends an event to the pending list (call under q.mu).
func collect(evts *[]Event, kind EventKind, thoughtID, detail string) {
	*evts = append(*evts, Event{Kind: kind, ThoughtID: thoughtID, Detail: detail, At: time.Now().UTC()})
}

// emit fans events out to registered observers. MUST be called without
// q.mu held — handlers may re-enter the queue (GetThought/GetThoughts),
// and a handler that does so while the emitting transition still holds
// q.mu deadlocks (NAVI-67). Every transition site follows the
// collect-under-lock / emit-after-unlock pattern: build the events in a
// local slice, release q.mu, then emit.
func (q *Queue) emit(evts []Event) {
	q.eventsMu.Lock()
	handlers := append([]func(Event){}, q.handlers...)
	q.eventsMu.Unlock()
	for _, fn := range handlers {
		for _, ev := range evts {
			fn(ev)
		}
	}
}

// Slots returns a snapshot of the queue's slots — diagnostic seam
// (foreground-reservation visibility for the binary-run entry and the
// health view).
func (q *Queue) Slots() []Slot {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Slot, len(q.slots))
	copy(out, q.slots)
	return out
}

// AppendContext appends a message to a thought's Context
// (context append): the queue owns the record — callers mutate through
// this method, never through GetThought clones (which the queue no
// longer controls). Persisted with the change.
func (q *Queue) AppendContext(id, msg string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.lookup(id)
	if err != nil {
		return err
	}
	t.AppendMessage(msg)
	// NAVI-338: dirty mark.
	q.markDirty(t)
	// NAVI-338: dirty mark.
	q.markDirty(t)
	return nil
}

// MergeMetadata merges key/value pairs into a thought's metadata, leaving keys
// not listed alone (ADR 0036 decision 5's "status or metadata adjustment", so a
// thought can tag why or where it shelved work). It refuses to touch the
// queue-owned tags: the origin tag (the safety rail which keeps self-scheduled
// work in the conservative band) and implicit_dep (the creator edge ADR 0051
// decision 7 keeps queue-owned). Neither is a thought's to rewrite.
func (q *Queue) MergeMetadata(id string, merge map[string]string) error {
	if len(merge) == 0 {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.lookup(id)
	if err != nil {
		return err
	}
	if err := checkWritableMetadata(id, merge); err != nil {
		return err
	}
	if t.Metadata == nil {
		t.Metadata = map[string]string{}
	}
	for k, v := range merge {
		t.Metadata[k] = v
	}
	t.UpdatedAt = time.Now().UTC()
	// NAVI-338: dirty mark.
	q.markDirty(t)
	return nil
}

// Delete removes a thought record entirely from the queue and its
// persistence. Lifecycle protection: a RUNNING thought
// cannot be deleted in place — it must be paused or cancelled first
// (the error names the constraint); terminal thoughts (complete/
// cancelled) stay queued for inspection rather than deleted here.
// Pending (including deferred) and paused thoughts are removable.
func (q *Queue) Delete(id string) error {
	var evts []Event

	q.mu.Lock()
	t, _, idx, ok := q.locate(id)
	if !ok {
		q.mu.Unlock()
		return fmt.Errorf("thought: delete %q: %w", id, ErrThoughtNotFound)
	}
	switch t.Status {
	case ThoughtRunning:
		q.mu.Unlock()
		return fmt.Errorf("thought: delete %s: %w (running — pause or cancel via the lifecycle first)", id, ErrThoughtProtected)
	case ThoughtComplete, ThoughtCancelled:
		q.mu.Unlock()
		return fmt.Errorf("thought: delete %s: %w (terminal record kept for inspection)", id, ErrThoughtProtected)
	case ThoughtPending:
		q.pending = append(q.pending[:idx], q.pending[idx+1:]...)
	case ThoughtPaused:
		q.paused = append(q.paused[:idx], q.paused[idx+1:]...)
	case ThoughtAwaitingInput:
		q.awaiting = append(q.awaiting[:idx], q.awaiting[idx+1:]...)
	default:
		q.mu.Unlock()
		return fmt.Errorf("thought: delete %s: %w (state %s)", id, ErrThoughtProtected, t.Status)
	}
	// Ack event with the PRIOR status (-style accounting:
	// metrics observers only see events — Detail names the gauge to
	// decrement). Deferred collect/emit: event leaves q.mu's scope.
	evts = append(evts, Event{
		Kind:      EventDeleted,
		ThoughtID: id,
		Detail:    string(t.Status),
		At:        time.Now().UTC(),
	})
	delete(q.unconsumedInput, id)
	delete(q.preemptClaims, id)
	// A removed thought can never complete, so its dependents are failed
	// rather than left blocked on a record that no longer exists.
	q.failDependents(id, "deleted", &evts)
	// A removed preemptor can never release its victims, so the dangling
	// edge is cleared and they are resumed rather than stranded.
	q.clearVictimEdges(id, &evts)
	// A removed deferred thought must stop waking the pool (NAVI-755).
	q.rearmDeferWakeLocked()
	if q.store != nil {
		if err := q.store.DeleteThought(id); err != nil {
			q.mu.Unlock()
			return fmt.Errorf("thought: delete %s: persist: %w", id, err)
		}
	}
	q.mu.Unlock()
	q.emit(evts)
	return nil
}

// The concrete runtime handle must satisfy the component interface, since
// components receive it narrowed to ThoughtSystem through Deps.
var _ ThoughtSystem = (*Queue)(nil)
