package navi

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// ── closing a plan (ADR 0016) ───────────────────────────────────────────
//
// A plan of thoughts (ADR 0013 decision 1) is not trustworthy until
// something checked what it produced. The first end-to-end multi-thought
// run showed the failure mode plainly: the model noticed an inaccuracy at
// the end of a stage and simply moved on. ADR 0016 splits the job —
// `core_thoughts` tells the model to end a multi-stage plan with a
// verification thought (which is where the task-specific check belongs:
// run the tests, read the file back, diff the output), and this file is
// the runtime's guarantee when it does not.
//
// The rule is mechanical rather than heuristic:
//
//   - the plan is the dependency-connected component of the completed
//     thought, so no plan object is needed (NAVI-378's graph is the plan);
//   - every stage must be complete — a failed or cancelled stage means
//     the plan did not succeed, and its dependents were already failed;
//   - a verification is a check, not a stage: it does not count toward
//     the plan's shape, and a check is never closed with a check, so a
//     verification never spawns another;
//   - neither is a memory cleanup. A plan's cleanup is queued by
//     cleanup.go depending on that plan's sinks, so it lands *inside*
//     the drained plan's dependency-connected component and would read
//     as a sink; a completed cleanup would then be "closed" by a check
//     of the very lineage it descended from — the recursion ADR 0039
//     decision 5 rules out. Cleanups are therefore left out of the
//     subject and out of the stage reading, exactly as cleanup.go
//     leaves them out of its own;
//   - nor is a check follow-up: the one bounded follow-up a check that
//     found a gap is allowed to queue (see planClosePrompt) depends on
//     that check, so an explicit depends_on edge would put it inside the
//     plan's component as a stage and it would be closed with a check of
//     its own — the recursion ADR 0016 decision 3 rules out. A thought
//     depending on a synthesized check is terminal: it is left out of the
//     subject and out of the stage reading too;
//   - the synthesized check depends on the plan's sinks, so it releases
//     only once the whole plan drained (parallel branches included);
//   - its id derives from those sinks, so a second completion event, a
//     replayed event, or a restart cannot queue a duplicate;
//   - "already checked" means the plan holds a verification depending on
//     exactly the current sinks — not merely that one exists somewhere.
//     A plan staged incrementally drains between stages, so it is read as
//     a plan and closed against whatever it ends at, then closed *again*
//     when it grows: the check for the earlier, smaller sink set is
//     superseded, and is cancelled if it has not started (NAVI-382). A
//     check that already ran is kept — the successor is added, not a
//     rewrite of what happened.

// verifyIDPrefix marks thoughts the navi synthesized to close a plan.
const verifyIDPrefix = "verify-"

// planClose is the closing-check listener: it batches completed-thought
// ids and sweeps them on its own goroutine.
//
// It must NOT run on the emitting goroutine: the queue emits some events
// while holding its own lock (Complete among them), so a listener that
// read a snapshot and enqueued synchronously from the event callback
// would deadlock. signal() only records and wakes.
type planClose struct {
	navi *Navi

	mu       sync.Mutex
	pending  map[string]bool
	sweepAll bool // a graph change may have closed a plan: re-evaluate every complete stage
	wake     chan struct{}
}

func newPlanClose(n *Navi) *planClose {
	return &planClose{navi: n, pending: make(map[string]bool), wake: make(chan struct{}, 1)}
}

// signal records a completed thought for the next sweep. It never blocks
// and never touches the queue.
func (p *planClose) signal(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	p.pending[id] = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default: // a sweep is already pending; it will see this id
	}
}

// signalGraphChange records that the dependency graph moved (ADR 0051
// decision 9). A graph change can make a plan succeed — removing a pending
// member from the component — with no EventCompleted firing at all, and the
// edited thought may itself be pending, so the sweep re-evaluates every
// complete stage's plan rather than only the edited id. Like signal, it
// never blocks and never touches the queue.
func (p *planClose) signalGraphChange() {
	p.mu.Lock()
	p.sweepAll = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default: // a sweep is already pending; it will see the flag
	}
}

// run sweeps until the run's context is cancelled.
func (p *planClose) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
			p.sweep()
		}
	}
}

// sweep closes every plan whose completion was signalled. Each candidate
// re-reads the snapshot, so a check queued earlier in the same batch is
// visible to the dedupe that follows it.
func (p *planClose) sweep() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.pending))
	for id := range p.pending {
		ids = append(ids, id)
	}
	p.pending = make(map[string]bool)
	sweepAll := p.sweepAll
	p.sweepAll = false
	p.mu.Unlock()

	if sweepAll {
		// Re-evaluate every plan: a rewire can succeed a plan without a
		// completion event (ADR 0051 decision 9). closeOne's existing
		// dedupe (the plan id and the sink match) keeps this idempotent.
		for _, t := range p.navi.Thoughts.GetThoughts() {
			if t.Status == thought.ThoughtComplete && !t.IsVerification() && !t.IsMemoryCleanup() {
				ids = append(ids, t.ID)
			}
		}
	}

	sort.Strings(ids) // deterministic within a sweep
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		p.closeOne(id, p.navi.Thoughts.GetThoughts())
	}
}

// closeOne queues a verification for the plan the completed thought
// belongs to, unless the plan is not a plan, not succeeded, or already
// checked.
func (p *planClose) closeOne(id string, snapshot []*thought.Thought) {
	// One index of the snapshot serves both the subject lookup and the
	// dependency-edge test below, so the check-follow-up class is derived
	// from the durable depends_on edge rather than from metadata a model
	// could set.
	byID := make(map[string]*thought.Thought, len(snapshot))
	var subject *thought.Thought
	for _, t := range snapshot {
		byID[t.ID] = t
		if t.ID == id {
			subject = t
		}
	}
	if subject == nil || subject.Status != thought.ThoughtComplete {
		return
	}

	if subject.IsMemoryCleanup() || subject.IsVerification() || isCheckFollowUp(subject, byID) {
		// A check is not a plan, and neither is a memory cleanup: a
		// cleanup descends from the plan it tidied up, so closing it
		// would form a check over its own lineage (ADR 0016; ADR 0039
		// decision 5 — never chain a cleanup off a cleanup). A check
		// follow-up depends on the check that spawned it, so closing it
		// would spawn a check over a check (ADR 0016 decision 3).
		return
	}

	// The plan's shape is read from its stages. A verification is the
	// closing check, not a stage: leaving checks out of the success and
	// sink readings is what lets a plan be re-closed when it grows, even
	// while the superseded check is still pending. A memory cleanup is
	// left out for the same reason: it depends on the plan's sinks, so
	// it would read as the sink the plan ends at and the check would be
	// formed over the cleanup's lineage rather than the plan's (ADR 0039
	// decision 5). A check follow-up is left out for the same reason at
	// one remove: it depends on the check, so it would read as a stage of
	// the checked plan and be closed over (ADR 0016 decision 3).
	plan := thought.Plan(subject, snapshot)
	stages := make([]*thought.Thought, 0, len(plan))
	for _, m := range plan {
		if !m.IsVerification() && !m.IsMemoryCleanup() && !isCheckFollowUp(m, byID) {
			stages = append(stages, m)
		}
	}
	if len(stages) < 2 {
		return // a standalone thought is not a plan
	}
	if !thought.PlanSucceeded(stages) {
		return // still running, or the plan did not succeed
	}
	sinks := thought.PlanSinks(stages)
	if len(sinks) == 0 {
		return // every stage is depended on: not a shape we can close
	}

	planID := planID(sinks)
	for _, m := range plan {
		if m.IsVerification() && sameIDSet(m.DependsOn, sinks) {
			return // the plan already closes against these sinks
		}
	}
	for _, t := range snapshot {
		if t.ID == verifyIDPrefix+planID {
			return // already queued, or already ran
		}
	}

	// The plan grew past a check queued for an earlier, smaller sink set.
	// That check verifies a stage the plan no longer ends at — the very
	// "check that does not check the real result" ADR 0016 exists to
	// prevent — so if it has not started it is cancelled before its
	// successor is queued. A check the model queued itself is left alone:
	// only the runtime's own checks are the runtime's to replace.
	for _, m := range plan {
		if !isSynthesizedCheck(m) || m.Status != thought.ThoughtPending || sameIDSet(m.DependsOn, sinks) {
			continue
		}
		if err := p.navi.Thoughts.Cancel(m.ID); err != nil {
			p.navi.log.Debug("plan close: superseded verification not cancelled",
				"plan", planID, "superseded", m.ID, "err", err)
		}
	}

	now := time.Now().UTC()
	check := &thought.Thought{
		ID:        verifyIDPrefix + planID,
		Prompt:    planClosePrompt(stages),
		Priority:  thought.SelfScheduledDefault, // p1: housekeeping steers, it does not cancel
		Status:    thought.ThoughtPending,
		DependsOn: sinks,
		Metadata: map[string]string{
			thought.MetadataOrigin: thought.OriginSelf,
			thought.MetadataRole:   thought.RoleVerification,
			thought.MetadataPlan:   planID,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := p.navi.Thoughts.Enqueue(check); err != nil {
		// A duplicate id (another sweep or a restart won the race) or a
		// rejected edge is not worth failing the run over: the plan simply
		// closes without a synthesized check.
		p.navi.log.Debug("plan close: verification not queued", "plan", planID, "err", err)
	}
}

// isSynthesizedCheck reports whether t is a closing check this runtime
// queued, as opposed to one the model queued itself: only the runtime's
// own checks are the runtime's to supersede.
//
// The discriminator is the id the runtime minted (`verify-`, verifyIDPrefix),
// not the `role` metadata: role is model-writable through thoughts_update's
// metadata merge (only origin and implicit_dep are refused), so a model that
// clears it on a synthesized check would make the class empty again and
// reopen the check-spawns-check recursion (NAVI-690 review, blocker 1).
// The id is written once at enqueue and never rewritten; a model-queued
// verification with its own id still matches IsVerification() in the
// plan-close readings and is excluded there on its own footing.
func isSynthesizedCheck(t *thought.Thought) bool {
	return t != nil && strings.HasPrefix(t.ID, verifyIDPrefix)
}

// isCheckFollowUp reports whether t is the bounded follow-up a check
// queued after finding a real gap (see planClosePrompt): the follow-up
// names the check in its depends_on, and that edge is durable, so the
// class is derived from it rather than from metadata.
//
// The class is INHERITED, not one edge deep: a thought is a check
// follow-up if one of its dependencies is a synthesized check OR is
// itself a check follow-up. A follow-up's own child descends from the
// check through its parent, so at one remove a depth-1 reading would miss
// it — the incident's shape is g (-> f1 -> check), and g depends on f1,
// not on the check. Left in the plan reading, g would be counted as a
// stage and closed over, minting a fresh verify-<planID>, which ADR 0016
// decision 3 forbids: a check is never closed with a check. Inheriting
// the class is what keeps it terminal at every remove, so it is not a
// plan subject and not a plan stage.
//
// byID is the snapshot index closeOne built; an edge naming a thought
// outside the snapshot is not a check follow-up. The graph is a DAG, but
// a snapshot may be partial and an edge may name an unknown id, so the
// walk is memoised and cycle-safe: a cycle is not this class.
func isCheckFollowUp(t *thought.Thought, byID map[string]*thought.Thought) bool {
	if t == nil {
		return false
	}
	memo := make(map[string]bool, len(byID))
	visiting := make(map[string]bool, len(byID))
	var walk func(*thought.Thought) bool
	walk = func(cur *thought.Thought) bool {
		if cur == nil {
			return false
		}
		if v, ok := memo[cur.ID]; ok {
			return v
		}
		if visiting[cur.ID] {
			return false // a cycle is not a check follow-up
		}
		visiting[cur.ID] = true
		got := false
		for _, dep := range cur.DependsOn {
			d := byID[dep]
			if d == nil {
				continue // an edge outside the snapshot is not a check follow-up
			}
			// A synthesized check, or a check still on its way (pending or
			// running): its follow-up already names it in depends_on while the
			// check is in flight, and the class must hold then too. A
			// model-queued verification (IsVerification, no verify- prefix) is
			// the same guard against the recursion, but only a terminal one —
			// an abandoned or superseded check must not make its dependents
			// terminal.
			if isSynthesizedCheck(d) || (d.IsVerification() && d.Status != thought.ThoughtCancelled && d.Status != thought.ThoughtFailed) || walk(d) {
				got = true
				break
			}
		}
		delete(visiting, cur.ID)
		memo[cur.ID] = got
		return got
	}
	return walk(t)
}

// sameIDSet reports whether two id lists name the same thoughts, order
// aside. Sinks are sorted, a model-queued verification's dependencies are
// not, and the two must still compare equal.
func sameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// planID derives a stable id for a plan from its (sorted) sinks, so the
// same drained plan can never be closed twice.
func planID(sinks []string) string {
	h := fnv.New32a()
	for _, s := range sinks {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	return fmt.Sprintf("%08x", h.Sum32())
}

// planClosePrompt names the plan's stages with what each reported, then
// asks for a concrete check. "Verify the result" alone invites a thought
// that re-reads the transcript and agrees with itself, so the ask is
// specific about what a check is — including a delivered pull request,
// whose own required checks are part of the result and are not covered by
// running the suite locally.
func planClosePrompt(plan []*thought.Thought) string {
	const (
		maxStages = 8
		maxPrompt = 100
		maxResult = 240
	)
	stages := append([]*thought.Thought(nil), plan...)
	sort.SliceStable(stages, func(i, j int) bool {
		return stages[i].CreatedAt.Before(stages[j].CreatedAt)
	})

	var b strings.Builder
	b.WriteString("Close out this plan of thoughts. Its stages, in order:\n\n")
	for i, m := range stages {
		if i == maxStages {
			b.WriteString("- …and more stages not listed\n")
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", m.ID, oneLine(m.Prompt, maxPrompt))
		if r := strings.TrimSpace(m.Result); r != "" {
			fmt.Fprintf(&b, "  result: %s\n", oneLine(r, maxResult))
		}
	}
	b.WriteString("\nVerify what the plan actually produced: run the result if it is runnable " +
		"(a build, tests, a read-back), otherwise inspect it directly. If the plan opened a pull " +
		"request, read that PR's checks too and report them — `gh pr checks <n>` for GitHub, or the " +
		"forge's check API — a PR that is MERGEABLE but not green is not verified. Report what you " +
		"verified, what you could not verify, and any discrepancy you found. Do not start new " +
		"implementation work — this thought exists to check the plan's result, not to extend it. " +
		"If the check finds a real gap, the one sanctioned next step is a single bounded " +
		"follow-up thought — one `thoughts_create` with `depends_on` naming this check — " +
		"that fixes or reports exactly that gap and then stops. That follow-up is terminal: " +
		"it is not a plan stage and nothing closes over it, so it must not itself queue " +
		"further work. One check, at most one follow-up: do not improvise a plan or a " +
		"multi-thought handoff.")
	return b.String()
}

// oneLine collapses whitespace so one stage stays one line in the prompt,
// and truncates at a rune boundary.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
