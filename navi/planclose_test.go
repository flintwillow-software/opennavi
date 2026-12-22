package navi

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// ── the closing check (ADR 0016) ────────────────────────────────────────

// recordingRunner records the order thoughts ran in, can fail named
// stages, and (when gated) holds every run until the test releases it.
//
// The gate matters: a live navi with free workers will claim and finish a
// stage the instant it is enqueued, so staging a plan one stage at a time
// lets the navi observe a *partial* plan and close it (see NAVI-382). Real
// plans are staged by a running planner thought, which is not the case in
// these tests, so the test stages the whole plan behind the gate.
type recordingRunner struct {
	mu    sync.Mutex
	order []string
	fail  map[string]bool
	gate  chan struct{}
}

func newRecordingRunner() *recordingRunner {
	return &recordingRunner{gate: make(chan struct{})}
}

// release lets every gated run proceed.
func (r *recordingRunner) release() { close(r.gate) }

func (r *recordingRunner) Run(_ context.Context, t *thought.Thought) error {
	if r.gate != nil {
		<-r.gate
	}
	r.mu.Lock()
	r.order = append(r.order, t.ID)
	shouldFail := r.fail[t.ID]
	r.mu.Unlock()
	if shouldFail {
		return fmt.Errorf("stage %s failed", t.ID)
	}
	return nil
}

func (r *recordingRunner) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// stagingRunner runs a thought the moment the queue claims it, except the
// thoughts named as holds: those block until released (or the run is
// cancelled).
//
// Unlike recordingRunner's gate, a plan staged under this runner is staged
// the way production stages it — one stage enqueued, claimed, and finished
// before the next exists (NAVI-382) — so it pins the real behaviour rather
// than a gated approximation. The holds exist only to keep workers busy so
// a synthesized check stays *pending* while the test grows the plan around
// it.
type stagingRunner struct {
	mu    sync.Mutex
	holds map[string]chan struct{}
}

func newStagingRunner(holdIDs ...string) *stagingRunner {
	r := &stagingRunner{holds: make(map[string]chan struct{}, len(holdIDs))}
	for _, id := range holdIDs {
		r.holds[id] = make(chan struct{})
	}
	return r
}

// release lets the named hold run. Releasing an unknown or already
// released hold is a no-op.
func (r *stagingRunner) release(id string) {
	r.mu.Lock()
	ch := r.holds[id]
	delete(r.holds, id)
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// releaseAll lets every remaining hold run, so shutdown never waits on a
// test's hold.
func (r *stagingRunner) releaseAll() {
	r.mu.Lock()
	chs := make([]chan struct{}, 0, len(r.holds))
	for _, ch := range r.holds {
		chs = append(chs, ch)
	}
	r.holds = make(map[string]chan struct{})
	r.mu.Unlock()
	for _, ch := range chs {
		close(ch)
	}
}

func (r *stagingRunner) Run(ctx context.Context, t *thought.Thought) error {
	r.mu.Lock()
	ch := r.holds[t.ID]
	r.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// stage enqueues a pending thought, optionally depending on earlier stages.
func stage(t *testing.T, n *Navi, id string, deps ...string) {
	t.Helper()
	stagePrio(t, n, id, 4, deps...)
}

// stagePrio is stage with an explicit priority. Tests that need to decide
// which thought a freed worker claims next set it here: Enqueue clamps
// self-scheduled work into one band, so priority plus stable queue order is
// the scheduling a test can rely on.
func stagePrio(t *testing.T, n *Navi, id string, priority int, deps ...string) {
	t.Helper()
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: id, Prompt: "stage " + id, Priority: priority, Status: thought.ThoughtPending,
		DependsOn: deps, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// stageSplitChild enqueues a child the way thoughts_create does (NAVI-657):
// it depends on its creator and carries the implicit_dep tag.
func stageSplitChild(t *testing.T, n *Navi, id, creator string) {
	t.Helper()
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: id, Prompt: "child " + id, Priority: 4, Status: thought.ThoughtPending,
		DependsOn: []string{creator},
		Metadata:  map[string]string{"implicit_dep": creator},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// waitForThought polls the queue for a thought matching want.
func waitForThought(t *testing.T, n *Navi, want func(*thought.Thought) bool, what string) *thought.Thought {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, x := range n.Thoughts.GetThoughts() {
			if want(x) {
				return x
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
	return nil
}

// verifications returns every synthesized closing check on the queue.
func verifications(n *Navi) []*thought.Thought {
	var out []*thought.Thought
	for _, x := range n.Thoughts.GetThoughts() {
		if strings.HasPrefix(x.ID, verifyIDPrefix) {
			out = append(out, x)
		}
	}
	return out
}

// TestDrainedPlanGetsAVerificationCheck is the acceptance gate: a staged
// task leaves a verification thought behind, it depends on the plan's last
// stage, it is identifiable as a check, and it runs after the plan.
func TestDrainedPlanGetsAVerificationCheck(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	stage(t, n, "t3", "t2")
	r.release()
	waitStatus(t, n, "t3", "complete")

	check := waitForThought(t, n, func(x *thought.Thought) bool {
		return strings.HasPrefix(x.ID, verifyIDPrefix)
	}, "the synthesized verification thought")

	if !check.IsVerification() {
		t.Fatalf("check is not tagged as a verification: %v", check.Metadata)
	}
	if check.Metadata[thought.MetadataOrigin] != thought.OriginSelf {
		t.Fatalf("check origin = %q, want %s (conservative priority band)", check.Metadata[thought.MetadataOrigin], thought.OriginSelf)
	}
	if check.Metadata[thought.MetadataPlan] == "" {
		t.Fatalf("check carries no plan id: %v", check.Metadata)
	}
	if len(check.DependsOn) != 1 || check.DependsOn[0] != "t3" {
		t.Fatalf("check depends_on = %v, want the plan's sink [t3]", check.DependsOn)
	}
	for _, want := range []string{"t1", "t2", "t3", "Verify what the plan actually produced", "gh pr checks"} {
		if !strings.Contains(check.Prompt, want) {
			t.Fatalf("check prompt does not mention %q:\n%s", want, check.Prompt)
		}
	}

	// It is released by its dependency and runs last, after the plan.
	waitStatus(t, n, check.ID, "complete")
	ran := r.ran()
	if len(ran) != 4 || ran[3] != check.ID {
		t.Fatalf("run order = %v, want the check last", ran)
	}
	if len(verifications(n)) != 1 {
		t.Fatalf("a drained plan produced %d checks, want 1", len(verifications(n)))
	}
}

// TestFailedPlanLeavesNoVerificationCheck: a plan that did not succeed is
// not closed with a check — there is nothing verified to report.
func TestFailedPlanLeavesNoVerificationCheck(t *testing.T) {
	r := newRecordingRunner()
	r.fail = map[string]bool{"t2": true}
	n := New("planclose-fail", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	stage(t, n, "t3", "t2")
	r.release()
	waitStatus(t, n, "t2", "failed")
	waitStatus(t, n, "t3", "failed") // failed transitively, by design (NAVI-378)

	// Give the listener a sweep window: it must not queue anything.
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 0 {
		t.Fatalf("a failed plan was closed with %d check(s): %v", len(got), ids(got))
	}
}

// TestModelQueuedVerificationSuppressesSynthesis: when the model closes
// its own plan, the runtime stays out of the way — and a verification
// never spawns a verification (no recursion).
func TestModelQueuedVerificationSuppressesSynthesis(t *testing.T) {
	r := &recordingRunner{}
	n := New("planclose-model", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "human-check", Prompt: "check the plan", Priority: 4, Status: thought.ThoughtPending,
		DependsOn: []string{"t1"},
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleVerification},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "human-check", "complete")
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 0 {
		t.Fatalf("runtime synthesized a check despite the plan's own: %v", ids(got))
	}
	if len(r.ran()) != 2 {
		t.Fatalf("ran %v, want just the stage and its check", r.ran())
	}
}

// TestPlanCloseCanBeDisabled: authors who do not want the extra thought
// can turn it off (the guidance still asks the model to close its plan).
func TestPlanCloseCanBeDisabled(t *testing.T) {
	r := newRecordingRunner()
	r.release()
	n := New("planclose-off", WithRunner(r), WithWorkers(2), WithPlanCloseCheck(false))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	waitStatus(t, n, "t2", "complete")

	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 0 {
		t.Fatalf("closing check queued while disabled: %v", ids(got))
	}
}

// TestForkedPlanClosesOnce: parallel sinks are closed by ONE check that
// depends on both, and a second member completing does not queue another
// (the plan id is derived from the sinks).
func TestForkedPlanClosesOnce(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-fork", WithRunner(r), WithWorkers(3))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "left", "t1")
	stage(t, n, "right", "t1")
	r.release()
	waitStatus(t, n, "left", "complete")
	waitStatus(t, n, "right", "complete")

	check := waitForThought(t, n, func(x *thought.Thought) bool {
		return strings.HasPrefix(x.ID, verifyIDPrefix)
	}, "the synthesized verification thought")
	if len(check.DependsOn) != 2 || check.DependsOn[0] != "left" || check.DependsOn[1] != "right" {
		t.Fatalf("check depends_on = %v, want both sinks [left right]", check.DependsOn)
	}

	waitStatus(t, n, check.ID, "complete")
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("forked plan closed by %d checks, want 1: %v", len(got), ids(got))
	}
}

// TestSingleThoughtIsNotAPlan: a standalone thought gets no closing check
// (there is no plan to close).
func TestSingleThoughtIsNotAPlan(t *testing.T) {
	r := newRecordingRunner()
	r.release()
	n := New("planclose-single", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "only")
	waitStatus(t, n, "only", "complete")

	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 0 {
		t.Fatalf("a standalone thought was closed with %d check(s)", len(got))
	}
}

// TestRootSplitSingleChildGetsAVerificationCheck pins NAVI-679 (ADR 0052
// decision 8): a parentless thought that creates one child is a two-stage
// plan headed by the creator, so plan close queues a verification depending
// on the child — previously the child read as a one-member plan and nothing
// was verified.
func TestRootSplitSingleChildGetsAVerificationCheck(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-split-single", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "parent")
	stageSplitChild(t, n, "child", "parent")
	r.release()
	waitStatus(t, n, "parent", "complete")
	waitStatus(t, n, "child", "complete")

	check := waitForThought(t, n, isSynthesizedCheck, "the verification for the root split")
	if !sameIDSet(check.DependsOn, []string{"child"}) {
		t.Fatalf("check depends_on = %v, want the sink [child] (the creator is the head)", check.DependsOn)
	}
	for _, want := range []string{"parent", "child"} {
		if !strings.Contains(check.Prompt, want) {
			t.Fatalf("check prompt does not name the stage %q:\n%s", want, check.Prompt)
		}
	}
	waitStatus(t, n, check.ID, "complete")
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("root split produced %d checks, want 1: %v", len(got), ids(got))
	}
}

// TestRootSplitFanOutGetsOneVerificationCheck: a parentless creator with two
// children is one plan headed by the creator; the check waits for both
// children (the sinks), and the split is closed once.
func TestRootSplitFanOutGetsOneVerificationCheck(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-split-fanout", WithRunner(r), WithWorkers(3))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "parent")
	stageSplitChild(t, n, "left", "parent")
	stageSplitChild(t, n, "right", "parent")
	r.release()
	waitStatus(t, n, "left", "complete")
	waitStatus(t, n, "right", "complete")

	check := waitForThought(t, n, isSynthesizedCheck, "the verification for the root split fan-out")
	if !sameIDSet(check.DependsOn, []string{"left", "right"}) {
		t.Fatalf("check depends_on = %v, want the sinks [left right]", check.DependsOn)
	}
	if !strings.Contains(check.Prompt, "parent") {
		t.Fatalf("check prompt does not name the creator head:\n%s", check.Prompt)
	}
	waitStatus(t, n, check.ID, "complete")
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("root split fan-out produced %d checks, want 1: %v", len(got), ids(got))
	}
}

// TestIncrementallyStagedPlanClosesAgainstFinalSinks pins NAVI-382's real
// case: a plan staged one stage at a time — how a still-running planner
// thought creates it, since `thoughts_create` returns the id the next stage
// names.
//
// Stage 1 (t1 → left) drains on its own, so the closing check fires on the
// partial plan; stage 2 (right, a second fork on t1) arrives afterwards.
// The plan must end up closed against its final sinks [left right], and the
// superseded check for [left] — still pending, because the holds keep both
// workers off it — must be cancelled.
//
// No gate holds the plan's stages back: t1 runs and completes before left is
// enqueued, and left before right. The holds exist only to keep workers busy.
// They share the synthesized check's priority band, so a worker freed at the
// wrong moment claims a hold (enqueued earlier, stable queue order) instead
// of the check.
func TestIncrementallyStagedPlanClosesAgainstFinalSinks(t *testing.T) {
	r := newStagingRunner("t1", "hold-1", "hold-2", "hold-3")
	n := New("planclose-incremental", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done) // registered first, so it runs last
	defer r.releaseAll()               // drain the holds before shutdown

	// Stage 1, one thought at a time: t1 runs (and holds), left queues behind.
	// Stages are p0 so the p1 occupiers below cannot preempt them.
	stagePrio(t, n, "t1", 0)
	waitStatus(t, n, "t1", "running")
	stagePrio(t, n, "left", 0, "t1")

	// Occupiers for both workers around the drain. The synthesized check is p1
	// (the self-scheduled default, ADR 0039 decision 6); the occupiers share
	// that band but are enqueued earlier, so the queue's (priority, created_at)
	// order gives them the free worker and no worker claims the check.
	stagePrio(t, n, "hold-1", 1)
	stagePrio(t, n, "hold-2", 1)
	stagePrio(t, n, "hold-3", 1)

	r.release("t1")
	waitStatus(t, n, "left", "complete")

	premature := waitForThought(t, n, func(x *thought.Thought) bool {
		return isSynthesizedCheck(x) && sameIDSet(x.DependsOn, []string{"left"})
	}, "the check for the partial plan")
	if premature.Status != thought.ThoughtPending {
		t.Fatalf("premature check status = %s, want pending (no worker should have claimed it)", premature.Status)
	}

	// Stage 2: the plan forks on t1, past the drained {t1, left} plan.
	stagePrio(t, n, "right", 0, "t1")
	r.release("hold-1")
	waitStatus(t, n, "right", "complete")

	final := waitForThought(t, n, func(x *thought.Thought) bool {
		return isSynthesizedCheck(x) && sameIDSet(x.DependsOn, []string{"left", "right"})
	}, "the check for the final sink set")
	if final.ID == premature.ID {
		t.Fatalf("the final check is the premature one (%s)", final.ID)
	}
	if got := verifications(n); len(got) != 2 {
		t.Fatalf("the plan produced %d checks, want the premature one and its successor: %v", len(got), ids(got))
	}

	got, err := n.Thoughts.GetThought(premature.ID)
	if err != nil {
		t.Fatalf("premature check: %v", err)
	}
	if got.Status != thought.ThoughtCancelled {
		t.Fatalf("superseded check status = %s, want cancelled", got.Status)
	}
}

// TestExtendingADrainedPlanIssuesAFreshCheck: a plan that already drained
// and was checked still gets checked again when it grows a new sink — the
// extension is not silently left unclosed. The superseded check had already
// run, so it is kept; the new check is added alongside it.
func TestExtendingADrainedPlanIssuesAFreshCheck(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-extend", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	r.release()
	waitStatus(t, n, "t2", "complete")

	first := waitForThought(t, n, isSynthesizedCheck, "the check for the drained plan")
	waitStatus(t, n, first.ID, "complete")

	// The plan grows a new sink after it already drained and was checked.
	stage(t, n, "t3", "t2")
	waitStatus(t, n, "t3", "complete")

	second := waitForThought(t, n, func(x *thought.Thought) bool {
		return isSynthesizedCheck(x) && x.ID != first.ID
	}, "the check for the extended plan")
	if !sameIDSet(second.DependsOn, []string{"t3"}) {
		t.Fatalf("extended check depends_on = %v, want the new sink [t3]", second.DependsOn)
	}
	waitStatus(t, n, second.ID, "complete")

	if got, err := n.Thoughts.GetThought(first.ID); err != nil || got.Status != thought.ThoughtComplete {
		t.Fatalf("superseded check = %v (err %v), want it kept complete", got, err)
	}
	if len(verifications(n)) != 2 {
		t.Fatalf("extended plan produced %d checks, want 2: %v", len(verifications(n)), ids(verifications(n)))
	}
}

// TestGraphChangeClosesADrainedPlanWithoutCompletion pins ADR 0051
// decision 9: a plan can become succeeded because of a rewire — removing
// a pending member from the component — with no EventCompleted firing at
// all, so the close listener must sweep on EventGraphChanged too. The
// deterministic plan id still keeps a repeated graph change from queueing
// a duplicate check.
func TestGraphChangeClosesADrainedPlanWithoutCompletion(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-graphchange", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")

	// t3 is a pending member of t2's component, but deferred far enough
	// that no worker can claim it: the plan is not succeeded while t3 is
	// attached, so no check is queued on t2's completion.
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t3", Prompt: "stage t3", Priority: 4, Status: thought.ThoughtPending,
		DependsOn: []string{"t2"}, DeferUntil: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	r.release()
	waitStatus(t, n, "t2", "complete")

	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 0 {
		t.Fatalf("plan closed while a pending member was attached: %v", ids(got))
	}

	// Rewire t3 off the plan: the component {t1,t2} now succeeds, with no
	// EventCompleted firing for this change.
	if err := n.Thoughts.Update(thought.ThoughtUpdate{ID: "t3", DependsOn: []string{}}); err != nil {
		t.Fatalf("rewire t3: %v", err)
	}

	check := waitForThought(t, n, func(x *thought.Thought) bool {
		return strings.HasPrefix(x.ID, verifyIDPrefix)
	}, "the synthesized verification thought after the graph change")
	if !sameIDSet(check.DependsOn, []string{"t2"}) {
		t.Fatalf("check depends_on = %v, want the plan's sink [t2]", check.DependsOn)
	}
	waitStatus(t, n, check.ID, "complete")

	// A further graph change repeats the sweep; the plan id dedupe keeps it
	// from queueing a second check.
	prompt := "stage t3 still pending"
	if err := n.Thoughts.Update(thought.ThoughtUpdate{ID: "t3", Prompt: &prompt}); err != nil {
		t.Fatalf("update t3 prompt: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("repeat graph change produced %d checks, want 1: %v", len(got), ids(got))
	}
}

// TestPlanClosePromptAsksForPullRequestChecks pins NAVI-694: a plan that
// delivered a pull request is not verified by re-running the suite, because
// a PR can be MERGEABLE while its required checks are red (a changelog gate,
// a lint job). The generated check is told to read the PR's own checks.
func TestPlanClosePromptAsksForPullRequestChecks(t *testing.T) {
	prompt := planClosePrompt([]*thought.Thought{
		{ID: "t1", Prompt: "open the pull request"},
		{ID: "t2", Prompt: "add the changelog entry", DependsOn: []string{"t1"}},
	})
	for _, want := range []string{
		"Verify what the plan actually produced",
		"If the plan opened a pull request",
		"gh pr checks",
		"MERGEABLE but not green",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("planClosePrompt does not mention %q:\n%s", want, prompt)
		}
	}
}

func ids(ts []*thought.Thought) []string {
	out := make([]string, 0, len(ts))
	for _, x := range ts {
		out = append(out, x.ID)
	}
	return out
}

// TestCheckFollowUpIsTerminal pins NAVI-690 part (b)'s runtime bound: the one
// bounded follow-up a check may queue (see planClosePrompt) names the check in
// its depends_on, so an explicit edge puts it inside the checked plan's
// dependency-connected component. It must not read as a plan: it is terminal,
// so nothing closes over it and it mints no check of its own (ADR 0016
// decision 3). Without the bound the follow-up would read as the plan's sink,
// a fresh plan id would derive from it, and a second verify-<planID> would be
// queued.
func TestCheckFollowUpIsTerminal(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-followup", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	r.release()

	waitStatus(t, n, "t2", "complete")
	check := waitForThought(t, n, isSynthesizedCheck, "the plan's closing check")
	waitStatus(t, n, check.ID, "complete") // the check ran: a follow-up is legal

	// The follow-up exactly as planClosePrompt sanctions it: an explicit
	// depends_on naming the check, and no metadata marker at all.
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "followup-1", Prompt: "close the gap the check found", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{check.ID},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "followup-1", "complete")
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("a terminal check follow-up was closed as a plan: %v", ids(got))
	}
}

// TestCheckFollowUpChildIsNotAPlanStage pins NAVI-690 part (a)'s transitive
// bound: the exclusion of a check's follow-up must inherit along the lineage,
// not stop at the follow-up itself. Two hops from the check, the child is
// still not a plan stage — otherwise it becomes the plan's new sink, a fresh
// plan id derives from it, and a second verify-<planID> is queued.
func TestCheckFollowUpChildIsNotAPlanStage(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-followup-hop", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	r.release()

	waitStatus(t, n, "t2", "complete")
	check := waitForThought(t, n, isSynthesizedCheck, "the plan's closing check")
	waitStatus(t, n, check.ID, "complete")

	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "f1", Prompt: "close the gap the check found", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{check.ID},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "f1", "complete")

	// The follow-up's own child: the second hop from the check.
	stage(t, n, "g", "f1")
	waitStatus(t, n, "g", "complete")
	time.Sleep(250 * time.Millisecond)

	if got := verifications(n); len(got) != 1 {
		t.Fatalf("a follow-up's own child was closed as a plan stage: %v", ids(got))
	}
}

// TestCheckFollowUpIsExcludedFromStages pins NAVI-690 part (b)'s stage filter
// on its own: a check's follow-up is not a plan stage, so a re-close of the
// growing plan forms over the plan's real sinks and never names the
// follow-up's lineage. The re-close (a new sink) is what defeats the
// sameIDSet dedupe that would otherwise mask the filter at the first close.
func TestCheckFollowUpIsExcludedFromStages(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-followup-stagefilter", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	r.release()

	waitStatus(t, n, "t2", "complete")
	first := waitForThought(t, n, isSynthesizedCheck, "the check for the drained plan")
	waitStatus(t, n, first.ID, "complete")

	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "f1", Prompt: "close the gap the check found", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{first.ID},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "f1", "complete")

	// The plan grows a new sink. The re-close sees the whole component
	// {t1, t2, first, f1, t3} and must still name only t3.
	stage(t, n, "t3", "t2")
	waitStatus(t, n, "t3", "complete")

	second := waitForThought(t, n, func(x *thought.Thought) bool {
		return isSynthesizedCheck(x) && x.ID != first.ID
	}, "the check for the re-closed plan")
	if !sameIDSet(second.DependsOn, []string{"t3"}) {
		t.Fatalf("re-close sinks = %v, want the plan's stage [t3], not the follow-up's lineage", second.DependsOn)
	}
	if strings.Contains(second.Prompt, "f1") {
		t.Fatalf("the re-close was formed over the follow-up's lineage:\n%s", second.Prompt)
	}
	waitStatus(t, n, second.ID, "complete")

	if len(verifications(n)) != 2 {
		t.Fatalf("re-closed plan produced %d checks, want 2: %v", len(verifications(n)), ids(verifications(n)))
	}
}

// TestPlanClosedMemoryCleanupIsNotAPlan pins NAVI-690 part (a). A plan's
// memory cleanup depends on the plan's sinks (cleanup.go), so it lands inside
// the drained plan's dependency-connected component and would read as the sink
// the plan ends at. It must not: the check is formed over the plan, and a
// completed cleanup is never closed by a check over its own lineage (ADR 0016;
// ADR 0039 decision 5 — no cleanup off a cleanup).
//
// The cleanup is enqueued while the plan is still gated and only then is the
// gate released: otherwise the check forms before the cleanup exists and the
// test passes vacuously (NAVI-690 review item 3).
func TestPlanClosedMemoryCleanupIsNotAPlan(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-cleanup", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")

	// The cleanup cleanup.go queues for a drained plan: self-scheduled,
	// tagged as a memory cleanup, depending on the plan's sink. Queued
	// before the gate opens, so it is already in the plan's component
	// when the closing check is formed.
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "cleanup-plan-1", Prompt: "move the residue out", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{"t2"},
		Metadata: map[string]string{
			thought.MetadataRole:   thought.RoleMemoryCleanup,
			thought.MetadataOrigin: thought.OriginSelf,
		},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	r.release()

	waitStatus(t, n, "t2", "complete")
	check := waitForThought(t, n, isSynthesizedCheck, "the plan's closing check")

	// The cleanup really is queued in the component the check was formed
	// over — the state the old, vacuous version never reached.
	if _, err := n.Thoughts.GetThought("cleanup-plan-1"); err != nil {
		t.Fatalf("the memory cleanup was not queued when the check formed; the test would be vacuous: %v", err)
	}

	// The check reads the plan's stages, not the cleanup hanging off them.
	if !sameIDSet(check.DependsOn, []string{"t2"}) {
		t.Fatalf("check depends_on = %v, want the plan's sink [t2], not the cleanup", check.DependsOn)
	}
	if strings.Contains(check.Prompt, "cleanup-plan-1") {
		t.Fatalf("the check was formed over the cleanup's lineage:\n%s", check.Prompt)
	}

	// And the cleanup completing is not a plan draining: no second check.
	waitStatus(t, n, "cleanup-plan-1", "complete")
	time.Sleep(250 * time.Millisecond)
	if got := verifications(n); len(got) != 1 {
		t.Fatalf("a completed memory cleanup produced a closing check of its own lineage: %v", ids(got))
	}
}

// TestPlanClosePromptNamesTheSanctionedNextStep pins NAVI-690 part (b): the
// prompt says what a check that finds a real gap may do next, so it does not
// improvise a plan or a multi-thought handoff on its own.
func TestPlanClosePromptNamesTheSanctionedNextStep(t *testing.T) {
	now := time.Now().UTC()
	prompt := planClosePrompt([]*thought.Thought{
		{ID: "t1", Prompt: "do the thing", Status: thought.ThoughtComplete, CreatedAt: now, UpdatedAt: now},
		{ID: "t2", Prompt: "finish the thing", Status: thought.ThoughtComplete, CreatedAt: now.Add(time.Second), UpdatedAt: now},
	})
	for _, want := range []string{
		"Verify what the plan actually produced",
		"not to extend it",
		"single bounded follow-up thought",
		"`thoughts_create`",
		"`depends_on`",
		"One check, at most one follow-up",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("plan-close prompt does not mention %q:\n%s", want, prompt)
		}
	}
}

// TestCheckFollowUpSurvivesRoleMetadataRewrite pins blocker 1 of the NAVI-690
// review: the check-follow-up class must not be defeatable through
// model-writable metadata. A model that clears `role` on a synthesized check
// (thoughts_update merges metadata; only origin and implicit_dep are refused)
// used to turn isSynthesizedCheck false, so its dependents stopped being
// classified and the check-spawns-check recursion reopened. The class is
// derived from the runtime-minted `verify-` id prefix, which is written once at
// enqueue and never rewritten.
//
// One worker holds the plan so the check stays pending (not yet claimed) while
// the test rewrites its metadata; the check is then released and completed
// before the follow-up is queued, as the review's reproduction did.
func TestCheckFollowUpSurvivesRoleMetadataRewrite(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-followup-role-rewrite", WithRunner(r), WithWorkers(1))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "t1")
	stage(t, n, "t2", "t1")
	r.release()

	waitStatus(t, n, "t2", "complete")
	check := waitForThought(t, n, isSynthesizedCheck, "the plan's closing check")
	waitStatus(t, n, check.ID, "complete")

	// The model clears the role metadata on the completed check — the review's
	// reproduction. A completed record is immutable, so the write goes through
	// the queue's metadata merge; the class must survive it.
	if err := n.Thoughts.MergeMetadata(check.ID, map[string]string{thought.MetadataRole: ""}); err != nil {
		t.Fatalf("clearing the check's role metadata: %v", err)
	}

	// Queue the prompt-sanctioned follow-up with no metadata marker at all.
	now := time.Now().UTC()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "followup-1", Prompt: "close the gap the check found", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{check.ID},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "followup-1", "complete")
	time.Sleep(250 * time.Millisecond)

	if got := verifications(n); len(got) != 1 {
		t.Fatalf("a check whose role metadata was cleared was closed over: %v", ids(got))
	}
}

// TestCheckFollowUpWhileCheckIsInFlight pins the other half of the same
// blocker: the follow-up names its check in depends_on while that check is
// still pending, and the class must hold then too — otherwise a plan that
// grows while the check is in flight would close over the follow-up. The
// in-flight check is a model-queued verification (no verify- prefix, so the
// prefix alone would not classify it), which is the shape that needs the
// in-flight arm of the walk.
func TestCheckFollowUpWhileCheckIsInFlight(t *testing.T) {
	r := newRecordingRunner()
	n := New("planclose-followup-in-flight", WithRunner(r), WithWorkers(2))
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	now := time.Now().UTC()
	stage(t, n, "t1")

	// A model-queued check: tagged verification, but no runtime `verify-` id.
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "model-check", Prompt: "check the plan", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{"t1"},
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleVerification},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	// Its follow-up, queued while the check is still pending: no metadata at
	// all, just the dependency edge naming the check.
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "f1", Prompt: "close the gap the check found", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{"model-check"},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	r.release()

	waitStatus(t, n, "t1", "complete")
	waitStatus(t, n, "model-check", "complete")
	waitStatus(t, n, "f1", "complete")
	time.Sleep(250 * time.Millisecond)

	if got := verifications(n); len(got) != 0 {
		t.Fatalf("a check follow-up queued while its check was pending was closed over: %v", ids(got))
	}
}
