package thought

import (
	"fmt"
	"strings"
	"time"
)

// ── the graph mutation seam (ADR 0051) ────────────────────────────────
//
// Queue.Update is the one update surface for a thought's operational
// fields: dependencies, priority, content (prompt/context), metadata and a
// lifecycle action. One entry is a single edit; several are a batch
// validated against the candidate graph and applied all-or-nothing under
// one q.mu hold. UpdateDependencies is the dependency-only convenience and
// InsertBetween composes an enqueue with a rewire in one critical section.
//
// The queue is the only writer (ADR 0051 decision 1): callers reach these
// methods through the concrete *Queue, never by assigning fields on a
// record. Complete and cancelled records are immutable; pending, running,
// paused, failed (and an awaiting conversation) remain editable.

// ThoughtAction names a lifecycle action carried by a ThoughtUpdate
// (ADR 0051 decision 2). Each action is dispatched to the existing
// transition path, so the lifecycle matrix still governs:
//
//	pause  — running → paused (park, recording the optional Reason)
//	resume — paused → pending
//	cancel — pending/paused → cancelled (running must pause first)
//	retry  — failed → pending (reopen)
type ThoughtAction string

// Lifecycle actions a ThoughtUpdate may carry.
const (
	ActionPause  ThoughtAction = "pause"
	ActionResume ThoughtAction = "resume"
	ActionCancel ThoughtAction = "cancel"
	ActionRetry  ThoughtAction = "retry"
)

// ThoughtUpdate names one thought and the operational fields to change.
// Each field is optional so an omitted field is left alone. A nil field is
// omitted; DependsOn distinguishes nil (leave the edges) from an empty
// non-nil slice (clear the explicit edges). Metadata is merged (key by
// key); ContextAppend appends on the newline boundary, and an empty string
// is a no-op.
//
// DependsOn replaces only the EXPLICIT dependency set: the queue re-adds
// the creator edge named by MetadataImplicitDep and never writes that tag
// (ADR 0051 decision 7).
type ThoughtUpdate struct {
	// ID names the thought to edit (required).
	ID string
	// DependsOn is the whole replacement explicit dependency set: nil
	// leaves it untouched, an empty slice clears it. Validated with the
	// door's own checks (unknown ids, self-dependency, cycles).
	DependsOn []string
	// Priority replaces the priority when non-nil (0 is a valid p0).
	Priority *int
	// Action applies a lifecycle transition after the field edits, through
	// the existing park/resume/cancel/retry paths.
	Action ThoughtAction
	// Reason is the stated park reason; valid only with ActionPause.
	Reason string
	// Prompt replaces the prompt when non-nil.
	Prompt *string
	// Context replaces the context when non-nil.
	Context *string
	// ContextAppend appends to the context when non-empty.
	ContextAppend string
	// Metadata is merged into the thought's metadata. The queue-owned keys
	// origin and implicit_dep are refused (not writable).
	Metadata map[string]string
}

// Update applies one or more thought updates under a single q.mu hold.
//
// Every entry is validated before any live record is touched, with the
// dependency checks evaluated against the candidate graph as it would be
// with all entries applied: a cycle only the combination closes is caught,
// duplicate ids and unknown ids are refused, and complete/cancelled
// records are immutable. A rejected entry leaves the whole batch
// unchanged; when every entry passes, the changes commit atomically and
// dead-dependency settling runs against the committed graph (ADR 0015
// decision 4). Field edits emit EventGraphChanged after unlock; lifecycle
// actions emit their own lifecycle events through the existing paths.
func (q *Queue) Update(updates ...ThoughtUpdate) error {
	if len(updates) == 0 {
		return nil
	}

	var evts []Event
	q.mu.Lock()

	// ── validation phase: nothing live is touched yet ──────────────────
	seen := make(map[string]bool, len(updates))
	targets := make([]*Thought, len(updates))
	for i, u := range updates {
		if u.ID == "" {
			q.mu.Unlock()
			return fmt.Errorf("thought: update: entry %d: id is required", i)
		}
		if seen[u.ID] {
			q.mu.Unlock()
			return fmt.Errorf("thought: update: duplicate id %q in batch", u.ID)
		}
		seen[u.ID] = true
		t, ok := q.findByID(u.ID)
		if !ok {
			q.mu.Unlock()
			return fmt.Errorf("thought: update %s: %w", u.ID, ErrThoughtNotFound)
		}
		if !updatableStatus(t.Status) {
			q.mu.Unlock()
			return fmt.Errorf("thought: update %s: %w (status %s is immutable)", u.ID, ErrInvalidTransition, t.Status)
		}
		if err := checkWritableMetadata(u.ID, u.Metadata); err != nil {
			q.mu.Unlock()
			return err
		}
		if err := checkUpdateAction(t, u); err != nil {
			q.mu.Unlock()
			return err
		}
		targets[i] = t
	}

	// Build the candidate graph: every entry's proposed effective
	// dependency set. The door's own validator checks each proposed edge
	// set against this overlay, so a cycle only the combination closes is
	// caught (ADR 0051 decisions 3 and 4).
	proposed := make(map[string][]string, len(updates))
	for i, u := range updates {
		if u.DependsOn == nil {
			continue
		}
		proposed[u.ID] = effectiveDeps(u.DependsOn, implicitDepOf(targets[i]))
	}
	view := depGraph{q: q, proposed: proposed}
	for _, u := range updates {
		if u.DependsOn == nil {
			continue
		}
		if err := q.validateDepsIn(view, u.ID, proposed[u.ID]); err != nil {
			q.mu.Unlock()
			return err
		}
	}

	// ── commit phase: every entry passed; apply under the same hold ────
	depsChanged := false
	priorityChanged := false
	now := time.Now().UTC()
	for i, u := range updates {
		t := targets[i]
		var parts []string
		if u.DependsOn != nil {
			effective := proposed[u.ID]
			t.DependsOn = effective
			depsChanged = true
			parts = append(parts, fmt.Sprintf("depends_on=[%s]", strings.Join(effective, " ")))
		}
		if u.Priority != nil {
			t.Priority = *u.Priority
			priorityChanged = true
			parts = append(parts, fmt.Sprintf("priority=%d", *u.Priority))
		}
		if u.Prompt != nil {
			t.Prompt = *u.Prompt
			parts = append(parts, "prompt")
		}
		if u.Context != nil {
			t.Context = *u.Context
			parts = append(parts, "context")
		}
		if u.ContextAppend != "" {
			t.AppendMessage(u.ContextAppend)
			parts = append(parts, "context_append")
		}
		if len(u.Metadata) > 0 {
			if t.Metadata == nil {
				t.Metadata = map[string]string{}
			}
			for k, v := range u.Metadata {
				t.Metadata[k] = v
			}
			parts = append(parts, "metadata")
		}
		if len(parts) > 0 {
			t.UpdatedAt = now
			q.markDirty(t)
			collect(&evts, EventGraphChanged, t.ID, strings.Join(parts, ", "))
		}
		if u.Action != "" {
			if err := q.applyLifecycleLocked(t, u, &evts); err != nil {
				// Pre-validation makes an error here exceptional (the park
				// path's synchronous store write can fail); surface it.
				q.mu.Unlock()
				q.emit(evts)
				return err
			}
		}
	}
	if priorityChanged {
		q.sortPending()
	}
	if depsChanged {
		// Dead-dependency settling runs against the committed graph
		// (ADR 0015 decision 4): a new edge to a thought that already
		// failed or was cancelled fails the pending dependent rather than
		// leaving it blocked forever.
		q.settlePendingDependents(&evts)
	}
	// A batch may have paused, resumed, retried or cancelled a deferred
	// thought (NAVI-755): re-arm the defer wake for the new pending set.
	// The bump invalidates any callback in flight.
	q.rearmDeferWakeLocked()
	q.mu.Unlock()

	q.emit(evts)
	return nil
}

// UpdateDependencies replaces a thought's explicit dependency set through
// the Update seam (ADR 0051 decision 2): the same door validation, state
// eligibility, implicit creator-edge preservation and EventGraphChanged.
// A nil set is the whole replacement cleared, matching an empty slice.
func (q *Queue) UpdateDependencies(id string, dependsOn []string) error {
	if dependsOn == nil {
		dependsOn = []string{}
	}
	return q.Update(ThoughtUpdate{ID: id, DependsOn: dependsOn})
}

// InsertBetween places newThought between the upstream and downstreamID in
// one critical section (ADR 0051 decision 6).
//
// The split upstream set is newThought.DependsOn when the caller set it,
// and downstreamID's current explicit dependency set when it is empty (the
// implicit creator edge stays with the downstream and is never inherited
// as an explicit edge). The new thought passes the ordinary door checks
// (unique id, pending status, validateDeps). downstreamID's explicit set is
// then rewritten so every occurrence of the split ids is replaced by
// newThought.ID (deduplicated), validated as a candidate edge set, and its
// state must be eligible. A downstream that does not depend on any split id
// has nothing to insert between, so the call is refused.
//
// Both records change under one q.mu hold, so no observer sees the
// half-graph; both are marked dirty, and after unlock the call emits
// EventEnqueued for the new thought plus EventGraphChanged for the
// downstream.
func (q *Queue) InsertBetween(downstreamID string, newThought *Thought) error {
	if newThought == nil {
		return fmt.Errorf("thought: insert-between: new thought is required")
	}
	if newThought.ID == "" {
		return fmt.Errorf("thought: enqueue requires an ID")
	}
	if newThought.Status == "" {
		newThought.Status = ThoughtPending
	}
	if newThought.Status != ThoughtPending {
		return fmt.Errorf("%w: enqueue requires pending status, got %s", ErrInvalidTransition, newThought.Status)
	}
	if newThought.IsConversation() {
		newThought.Foreground = true
	}
	if origin, ok := newThought.Metadata[MetadataOrigin]; ok && (origin == OriginSelf || origin == OriginTool) {
		newThought.Priority = newThought.EffectiveSelfPriority()
	}
	// Context assembly at the door (ADR 0013 decision 2), outside q.mu.
	if assemble := q.assembler(); assemble != nil {
		if err := assemble(newThought); err != nil {
			return fmt.Errorf("thought: enqueue %s: assemble: %w", newThought.ID, err)
		}
	}

	var evts []Event
	q.mu.Lock()

	if _, exists := q.findByID(newThought.ID); exists {
		q.mu.Unlock()
		return fmt.Errorf("thought: %w %s", ErrDuplicateID, newThought.ID)
	}
	downstream, ok := q.findByID(downstreamID)
	if !ok {
		q.mu.Unlock()
		return fmt.Errorf("thought: insert-between %s: %w", downstreamID, ErrThoughtNotFound)
	}
	if !updatableStatus(downstream.Status) {
		q.mu.Unlock()
		return fmt.Errorf("thought: insert-between %s: %w (status %s is immutable)", downstreamID, ErrInvalidTransition, downstream.Status)
	}

	explicit := explicitDepsOf(downstream)
	var split []string
	if len(newThought.DependsOn) > 0 {
		split = append([]string(nil), newThought.DependsOn...)
	} else {
		split = explicit
	}
	if len(split) == 0 {
		q.mu.Unlock()
		return fmt.Errorf("thought: insert-between %s: nothing to insert between (no upstream dependencies)", downstreamID)
	}
	if len(newThought.DependsOn) == 0 {
		// The new stage waits on the upstream it is inserted after.
		newThought.DependsOn = append([]string(nil), split...)
	}

	splitSet := make(map[string]bool, len(split))
	for _, id := range split {
		splitSet[id] = true
	}
	matched := false
	rewired := make([]string, 0, len(explicit)+1)
	seen := make(map[string]bool, len(explicit)+1)
	for _, dep := range explicit {
		if splitSet[dep] {
			matched = true
			dep = newThought.ID
		}
		if seen[dep] {
			continue
		}
		seen[dep] = true
		rewired = append(rewired, dep)
	}
	if !matched {
		q.mu.Unlock()
		return fmt.Errorf("thought: insert-between %s: downstream does not depend on any of the split upstream ids", downstreamID)
	}

	// The new thought passes the ordinary door checks against the live
	// graph, then the downstream's rewritten set is validated against the
	// candidate carrying both proposed edge sets.
	if err := q.validateDepsIn(depGraph{q: q}, newThought.ID, newThought.DependsOn); err != nil {
		q.mu.Unlock()
		return err
	}
	downstreamEff := effectiveDeps(rewired, implicitDepOf(downstream))
	candidate := depGraph{q: q, proposed: map[string][]string{
		newThought.ID: newThought.DependsOn,
		downstream.ID: downstreamEff,
	}}
	if err := q.validateDepsIn(candidate, downstream.ID, downstreamEff); err != nil {
		q.mu.Unlock()
		return err
	}

	steers, err := q.enqueueLocked(newThought, &evts)
	if err != nil {
		q.mu.Unlock()
		return err
	}
	downstream.DependsOn = downstreamEff
	downstream.UpdatedAt = time.Now().UTC()
	q.markDirty(downstream)
	collect(&evts, EventGraphChanged, downstream.ID, fmt.Sprintf("depends_on=[%s]", strings.Join(downstreamEff, " ")))
	// The inserted stage may carry a DeferUntil nearer than any pending
	// thought (NAVI-755): re-arm the defer wake under the same lock hold.
	q.rearmDeferWakeLocked()
	q.mu.Unlock()

	q.emit(evts)
	q.deliverSteers(steers)
	return nil
}

// ── helpers ───────────────────────────────────────────────────────────

// updatableStatus reports whether a thought's operational fields may be
// edited: every state except a finished record (ADR 0051 decision 5).
func updatableStatus(s ThoughtStatus) bool {
	return s != ThoughtComplete && s != ThoughtCancelled
}

// checkWritableMetadata refuses the queue-owned metadata keys: origin
// (the priority safety rail) and implicit_dep (the creator scheduling
// edge). Same rule for MergeMetadata and Update's Metadata merge.
func checkWritableMetadata(id string, merge map[string]string) error {
	for _, key := range []string{MetadataOrigin, MetadataImplicitDep} {
		if _, ok := merge[key]; ok {
			return fmt.Errorf("thought: %s: metadata %q is not writable", id, key)
		}
	}
	return nil
}

// implicitDepOf returns the creator id named by the implicit-edge tag, or
// "" when the thought has none.
func implicitDepOf(t *Thought) string {
	if t == nil || t.Metadata == nil {
		return ""
	}
	return t.Metadata[MetadataImplicitDep]
}

// effectiveDeps returns the dependency set the queue stores and validates:
// the explicit ids (deduplicated, order preserved) plus the queue-owned
// implicit creator edge when one is tagged.
func effectiveDeps(explicit []string, implicit string) []string {
	seen := make(map[string]bool, len(explicit)+1)
	out := make([]string, 0, len(explicit)+1)
	for _, dep := range explicit {
		if seen[dep] {
			continue
		}
		seen[dep] = true
		out = append(out, dep)
	}
	if implicit != "" && !seen[implicit] {
		out = append(out, implicit)
	}
	return out
}

// explicitDepsOf returns the thought's explicit dependency set: its stored
// edges minus the queue-owned implicit creator edge.
func explicitDepsOf(t *Thought) []string {
	implicit := implicitDepOf(t)
	seen := make(map[string]bool, len(t.DependsOn))
	out := make([]string, 0, len(t.DependsOn))
	for _, dep := range t.DependsOn {
		if implicit != "" && dep == implicit {
			continue
		}
		if seen[dep] {
			continue
		}
		seen[dep] = true
		out = append(out, dep)
	}
	return out
}

// checkUpdateAction validates the lifecycle action (if any) an update
// carries: a known action, a reason only with pause, and the action's
// precondition in the thought's current state (the same checks the
// lifecycle paths enforce). Caller holds q.mu.
func checkUpdateAction(t *Thought, u ThoughtUpdate) error {
	if u.Action == "" {
		if u.Reason != "" {
			return fmt.Errorf("thought: update %s: reason requires a pause action", u.ID)
		}
		return nil
	}
	if u.Reason != "" && u.Action != ActionPause {
		return fmt.Errorf("thought: update %s: reason requires a pause action", u.ID)
	}
	return lifecycleActionError(t, u.Action)
}

// lifecycleActionError reports whether action is legal for t in its
// current state, mirroring the preconditions of the public lifecycle
// paths. Caller holds q.mu.
func lifecycleActionError(t *Thought, action ThoughtAction) error {
	switch action {
	case ActionPause:
		if t.Status != ThoughtRunning {
			return fmt.Errorf("thought: %s: %w (not running)", t.ID, ErrThoughtNotFound)
		}
	case ActionResume:
		if t.Status != ThoughtPaused {
			return fmt.Errorf("thought: %s: %w (not paused)", t.ID, ErrThoughtNotFound)
		}
	case ActionCancel:
		if t.Status == ThoughtRunning {
			return fmt.Errorf("thought: %s is running — pause it before cancelling", t.ID)
		}
		if t.Status == ThoughtAwaitingInput {
			return fmt.Errorf("%w: thought %s: awaiting_input cannot be cancelled (close the conversation instead)", ErrInvalidTransition, t.ID)
		}
		if t.Status != ThoughtPending && t.Status != ThoughtPaused {
			return fmt.Errorf("%w: thought %s: %s -> cancelled", ErrInvalidTransition, t.ID, t.Status)
		}
	case ActionRetry:
		if t.Status != ThoughtFailed {
			return fmt.Errorf("thought: %s: %w: status %s is not failed", t.ID, ErrInvalidTransition, t.Status)
		}
	default:
		return fmt.Errorf("thought: update %s: unknown lifecycle action %q (want pause, resume, cancel or retry)", t.ID, action)
	}
	return nil
}

// applyLifecycleLocked dispatches Update's lifecycle action to the existing
// locked transition paths, so the lifecycle matrix still governs. Caller
// holds q.mu.
//
// ActionPause asks for a deliberate park, and a deliberate park stamps
// ParkDeliberate — EXCEPT while the thought is running under a live preemption
// edge (NAVI-949). The steered victim obeys its steer instruction by calling
// thoughts_update pause + reason; parkLocked keeps ParkPreempted for it and
// records the stated reason in ParkNote, so the edge stays live and the queue
// resumes the victim when its preemptor finishes (ADR 0035 decision 7). The
// rule lives in parkLocked because every park form meets the same edge there.
func (q *Queue) applyLifecycleLocked(t *Thought, u ThoughtUpdate, evts *[]Event) error {
	switch u.Action {
	case ActionPause:
		return q.parkLocked(t.ID, nil, ParkDeliberate, false, u.Reason, evts)
	case ActionResume:
		return q.resumeLocked(t.ID, evts)
	case ActionCancel:
		return q.cancelLocked(t.ID, evts)
	case ActionRetry:
		return q.retryLocked(t.ID, evts)
	}
	return nil
}
