package navi

import (
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// wordCounter counts one token per whitespace-separated word, so the test can
// reason about budgets exactly.
type wordCounter struct{}

func (wordCounter) CountText(text string) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	return len(strings.Fields(text))
}

// waitForCleanup polls for a cleanup thought matching the predicate.
func waitForCleanup(t *testing.T, n *Navi, want func(*thought.Thought) bool, what string) *thought.Thought {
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
	t.Fatalf("no cleanup thought found: %s", what)
	return nil
}

// TestOverBudgetSchedulesCleanup is ADR 0039 decision 4: a refused write
// schedules a p1 cleanup thought rather than blocking the navi.
func TestOverBudgetSchedulesCleanup(t *testing.T) {
	backend := inmem.New()
	// Seed an over-budget persisted set so the hydrate trigger fires.
	if _, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope:   datastore.ScopeSession,
		Subject: principal.MustParse("navi:cleanup-navi"),
		Content: "one two three four five",
	}); err != nil {
		t.Fatal(err)
	}

	n := New("cleanup-navi",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithWorkers(1),
		WithShortTermMemory(),
		WithShortTermMemoryBudget(datastore.ScopeSession, 2),
		WithTokenizer(wordCounter{}),
	)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	ct := waitForCleanup(t, n, func(x *thought.Thought) bool {
		return x.IsMemoryCleanup()
	}, "over-budget cleanup from hydrate")

	// p1, self-scheduled, recorded with scope and trigger.
	if ct.Priority != thought.SelfScheduledDefault {
		t.Errorf("cleanup priority = %d, want %d (p1)", ct.Priority, thought.SelfScheduledDefault)
	}
	if ct.Metadata[thought.MetadataOrigin] != thought.OriginSelf {
		t.Errorf("cleanup origin = %q, want self", ct.Metadata[thought.MetadataOrigin])
	}
	if ct.Metadata[thought.MetadataCleanupScope] != string(datastore.ScopeSession) {
		t.Errorf("cleanup scope = %q, want session", ct.Metadata[thought.MetadataCleanupScope])
	}
	if ct.Metadata[thought.MetadataCleanupTrigger] != thought.CleanupOverBudget {
		t.Errorf("cleanup trigger = %q, want %q", ct.Metadata[thought.MetadataCleanupTrigger], thought.CleanupOverBudget)
	}
	if !strings.Contains(ct.Prompt, "over budget") {
		t.Errorf("cleanup brief must state the problem: %q", ct.Prompt)
	}
}

// TestPlanClosedSchedulesCleanup is ADR 0039 decision 7: a drained plan queues
// a cleanup alongside the closing check, depending on the plan's sinks.
func TestPlanClosedSchedulesCleanup(t *testing.T) {
	backend := inmem.New()
	mock := llm.NewMockProvider(
		streamEvents("stage one done"),
		streamEvents("stage two done"),
		streamEvents("check done"),
		streamEvents("cleanup done"),
	)
	n := New("plan-cleanup-navi",
		WithProvider(mock),
		WithWorkers(1),
		WithShortTermMemory(),
	)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// A two-stage plan: t2 depends on t1, so the pair is a plan and its
	// completion drains it.
	now := time.Now().UTC()
	for _, tt := range []*thought.Thought{
		{ID: "t1", Prompt: "stage one", Status: thought.ThoughtPending, CreatedAt: now, UpdatedAt: now},
		{ID: "t2", Prompt: "stage two", DependsOn: []string{"t1"}, Status: thought.ThoughtPending, CreatedAt: now, UpdatedAt: now},
	} {
		if err := n.Thoughts.Enqueue(tt); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus(t, n, "t2", "complete")

	ct := waitForCleanup(t, n, func(x *thought.Thought) bool {
		return x.IsMemoryCleanup() && x.Metadata[thought.MetadataCleanupTrigger] == thought.CleanupPlanClosed
	}, "plan-closed cleanup")

	if ct.Priority != thought.SelfScheduledDefault {
		t.Errorf("cleanup priority = %d, want %d (p1)", ct.Priority, thought.SelfScheduledDefault)
	}
	// It depends on the plan's sinks, so it runs after the plan drained.
	if len(ct.DependsOn) == 0 {
		t.Errorf("plan-closed cleanup must depend on the plan's sinks, got none")
	}
	if !strings.Contains(ct.Prompt, "drained") {
		t.Errorf("plan-closed brief must state the residue focus: %q", ct.Prompt)
	}
}

// TestCleanupDoesNotRecurse is ADR 0039 decision 5: a cleanup that completes
// without fixing the tier is not followed by another cleanup.
func TestCleanupDoesNotRecurse(t *testing.T) {
	backend := inmem.New()
	// A persistent over-budget set: the cleanup thought completes but the tier
	// stays over budget, so a recursive rule would loop forever.
	if _, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope:   datastore.ScopeSession,
		Subject: principal.MustParse("navi:norecurse-navi"),
		Content: "one two three four five",
	}); err != nil {
		t.Fatal(err)
	}
	mock := llm.NewMockProvider(
		streamEvents("cleanup ran, did nothing"),
		streamEvents("other"),
		streamEvents("other2"),
	)
	n := New("norecurse-navi",
		WithProvider(mock),
		WithWorkers(1),
		WithShortTermMemory(),
		WithShortTermMemoryBudget(datastore.ScopeSession, 2),
		WithTokenizer(wordCounter{}),
	)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// Wait for the first cleanup, then let it run and settle.
	first := waitForCleanup(t, n, func(x *thought.Thought) bool {
		return x.IsMemoryCleanup()
	}, "first over-budget cleanup")
	waitStatus(t, n, first.ID, "complete")

	// Give the sweeper time to (not) recurse.
	time.Sleep(200 * time.Millisecond)
	cleanups := 0
	for _, x := range n.Thoughts.GetThoughts() {
		if x.IsMemoryCleanup() && x.Status != thought.ThoughtComplete {
			cleanups++
		}
	}
	if cleanups != 0 {
		t.Fatalf("cleanup recursed: %d cleanup thoughts still queued", cleanups)
	}
}

// TestPlanClosedSkipsCheckFollowUpCleanup: the check-follow-up class is
// terminal (ADR 0016 decision 3; ADR 0056). A plan whose only remaining
// members are a check's follow-up — or the follow-up's own child — drains
// without a plan-closed cleanup, while an ordinary drained plan still gets
// one (a blanket "never schedule" fails the negative half below).
func TestPlanClosedSkipsCheckFollowUpCleanup(t *testing.T) {
	backend := inmem.New()
	r := newRecordingRunner()
	n := New("cleanup-check-followup-navi",
		WithRunner(r),
		WithWorkers(2),
		WithShortTermMemory(),
	)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// The incident shape: the closing check verify-1 found a gap, queued the
	// follow-up f1, and f1 queued its own child g. g depends on f1, not on the
	// check, so the class must be inherited to be recognised here.
	now := time.Now().UTC()
	for _, tt := range []*thought.Thought{
		{
			ID: "verify-1", Prompt: "check the plan", Priority: 4, Status: thought.ThoughtPending,
			Metadata:  map[string]string{thought.MetadataRole: thought.RoleVerification},
			CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "f1", Prompt: "follow up on the gap found by the check",
			DependsOn: []string{"verify-1"}, Status: thought.ThoughtPending,
			CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "g", Prompt: "the follow-up's own child",
			DependsOn: []string{"f1"}, Status: thought.ThoughtPending,
			CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := n.Thoughts.Enqueue(tt); err != nil {
			t.Fatal(err)
		}
	}

	r.release()
	waitStatus(t, n, "g", "complete")

	// Give the sweeper its window: it must queue no cleanup for this chain.
	time.Sleep(250 * time.Millisecond)
	for _, x := range n.Thoughts.GetThoughts() {
		if x.Metadata[thought.MetadataCleanupTrigger] == thought.CleanupPlanClosed {
			t.Fatalf("check follow-up chain closed with cleanup %s (check follow-ups are not a plan)", x.ID)
		}
	}

	// The negative: an ordinary drained two-stage plan still gets its
	// plan-closed cleanup, so the exclusion is not a blanket "never schedule".
	backend2 := inmem.New()
	mock := llm.NewMockProvider(
		streamEvents("stage one done"),
		streamEvents("stage two done"),
		streamEvents("check done"),
		streamEvents("cleanup done"),
	)
	n2 := New("cleanup-check-followup-negative-navi",
		WithProvider(mock),
		WithWorkers(1),
		WithShortTermMemory(),
	)
	if err := n2.Datastores.Add(memoryCandidate(backend2)); err != nil {
		t.Fatal(err)
	}
	cancel2, done2 := startServing(t, n2)
	defer stopServing(t, cancel2, done2)

	now2 := time.Now().UTC()
	for _, tt := range []*thought.Thought{
		{ID: "t1", Prompt: "stage one", Status: thought.ThoughtPending, CreatedAt: now2, UpdatedAt: now2},
		{ID: "t2", Prompt: "stage two", DependsOn: []string{"t1"}, Status: thought.ThoughtPending, CreatedAt: now2, UpdatedAt: now2},
	} {
		if err := n2.Thoughts.Enqueue(tt); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus(t, n2, "t2", "complete")

	ct := waitForCleanup(t, n2, func(x *thought.Thought) bool {
		return x.IsMemoryCleanup() && x.Metadata[thought.MetadataCleanupTrigger] == thought.CleanupPlanClosed
	}, "plan-closed cleanup for an ordinary plan")
	if !strings.Contains(ct.Prompt, "drained") {
		t.Errorf("plan-closed brief must state the residue focus: %q", ct.Prompt)
	}
}

// TestPlanClosedSkipsCheckFollowUpWithOrdinarySubject is the falsifiable half
// of the exclusion. The completing subject here is an ORDINARY thought t1
// whose plan happens to contain a synthesized check (verify-1) and the
// check's follow-up (f1): the class guard at cleanup.go:196 cannot fire for
// t1, so the only thing keeping the check follow-up out of the plan's stages
// is the stage filter at cleanup.go:203. Delete that conjunct and this test
// fails — a plan_closed cleanup is queued for the ordinary subject.
//
// This shape is deliberately different from
// TestPlanClosedSkipsCheckFollowUpCleanup: there the subject is itself in the
// check's class (g inherits it from f1), so :196 returns first and the
// assertion holds whether or not :203 still excludes the follow-up. Only this
// graph pins :203 on its own.
func TestPlanClosedSkipsCheckFollowUpWithOrdinarySubject(t *testing.T) {
	backend := inmem.New()
	r := newRecordingRunner()
	n := New("cleanup-check-followup-ordinary-navi",
		WithRunner(r),
		WithWorkers(2),
		WithShortTermMemory(),
	)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// t1 is the plan's head and an ordinary stage; verify-1 is the closing
	// check; f1 is the follow-up the check queued, so it depends on both.
	now := time.Now().UTC()
	for _, tt := range []*thought.Thought{
		{
			ID: "verify-1", Prompt: "check the plan", Priority: 4, Status: thought.ThoughtPending,
			Metadata:  map[string]string{thought.MetadataRole: thought.RoleVerification},
			CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "t1", Prompt: "stage one", Status: thought.ThoughtPending,
			CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "f1", Prompt: "follow-up on the gap found by the check",
			DependsOn: []string{"t1", "verify-1"}, Status: thought.ThoughtPending,
			CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := n.Thoughts.Enqueue(tt); err != nil {
			t.Fatal(err)
		}
	}

	r.release()
	waitStatus(t, n, "f1", "complete")

	// Every member of the component has now completed, so the sweeper has run
	// for the ordinary subject as well as the class ones. None of them may
	// leave a plan_closed cleanup behind.
	time.Sleep(250 * time.Millisecond)
	for _, x := range n.Thoughts.GetThoughts() {
		if x.Metadata[thought.MetadataCleanupTrigger] == thought.CleanupPlanClosed {
			t.Fatalf("ordinary subject's plan closed with cleanup %s; a check follow-up is not a plan stage", x.ID)
		}
	}
}

// TestPlanGrowthCancelsASupersededCleanup pins NAVI-733: a cleanup queued for
// an earlier, smaller sink set is cancelled when the plan grows, the way a
// superseded verification is. Left pending, it would run against a plan that
// is no longer drained and park itself.
//
// The queue is constructed directly (no workers) so the test drives the
// completed-stage snapshot deterministically rather than racing a worker.
func TestPlanGrowthCancelsASupersededCleanup(t *testing.T) {
	n := New("plan-cleanup-supersede", WithShortTermMemory())
	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 2, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	n.Thoughts = q
	c := newCleanup(n)
	now := time.Now().UTC()

	// A two-stage plan that completed, and a stale cleanup queued for its old
	// sink set (t2 only).
	for _, x := range []*thought.Thought{
		{ID: "t1", Prompt: "stage one", Status: thought.ThoughtPending, Priority: 4, CreatedAt: now, UpdatedAt: now},
		{ID: "t2", Prompt: "stage two", Status: thought.ThoughtPending, Priority: 4, DependsOn: []string{"t1"}, CreatedAt: now, UpdatedAt: now},
	} {
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"t1", "t2"} {
		got, ok := q.Dequeue()
		if !ok || got.ID != id {
			t.Fatalf("Dequeue did not claim %s", id)
		}
		if err := q.Complete(id, "done"); err != nil {
			t.Fatalf("Complete(%s): %v", id, err)
		}
	}
	stale := &thought.Thought{ID: "cleanup-plan-old", Prompt: "tidy the old sink", Status: thought.ThoughtPending, DependsOn: []string{"t2"},
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleMemoryCleanup, thought.MetadataOrigin: thought.OriginSelf},
		CreatedAt: now, UpdatedAt: now}
	if err := q.Enqueue(stale); err != nil {
		t.Fatal(err)
	}

	// The plan grows a third stage; the snapshot the close reads marks all
	// three complete, and its sinks are now [t3].
	t3 := &thought.Thought{ID: "t3", Prompt: "stage three", Status: thought.ThoughtPending, Priority: 4,
		DependsOn: []string{"t2"}, CreatedAt: now, UpdatedAt: now}
	if err := q.Enqueue(t3); err != nil {
		t.Fatal(err)
	}
	snapshot := []*thought.Thought{
		{ID: "t1", Status: thought.ThoughtComplete, CreatedAt: now, UpdatedAt: now},
		{ID: "t2", Status: thought.ThoughtComplete, DependsOn: []string{"t1"}, CreatedAt: now, UpdatedAt: now},
		{ID: "t3", Status: thought.ThoughtComplete, DependsOn: []string{"t2"}, CreatedAt: now, UpdatedAt: now},
		stale,
	}
	c.schedulePlanClosed("t3", snapshot)

	old, err := q.GetThought("cleanup-plan-old")
	if err != nil {
		t.Fatalf("GetThought(cleanup-plan-old): %v", err)
	}
	if old.Status != thought.ThoughtCancelled {
		t.Fatalf("stale cleanup status = %s, want cancelled (superseded by the new sink set)", old.Status)
	}
	var fresh bool
	for _, x := range q.GetThoughts() {
		if x.IsMemoryCleanup() && x.Status == thought.ThoughtPending && sameIDSet(x.DependsOn, []string{"t3"}) {
			fresh = true
		}
	}
	if !fresh {
		t.Errorf("no fresh cleanup was queued for the new sink set [t3]")
	}
}
