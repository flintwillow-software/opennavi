package navi

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// clockTestNavi builds a minimal navi whose clock is `now` and whose queue
// holds one persisted thought stamped `stamp`. It is enough for the
// backward-half plausibility check (NAVI-414): the floor is the newest
// persisted timestamp the queue holds.
func clockTestNavi(t *testing.T, now time.Time, stamp time.Time) *Navi {
	t.Helper()
	st := thought.NewMemoryStore()
	if err := st.SaveThought(&thought.Thought{
		ID:        "persisted",
		Prompt:    "deferred work",
		Priority:  3,
		Status:    thought.ThoughtPending,
		CreatedAt: stamp,
		UpdatedAt: stamp,
	}); err != nil {
		t.Fatalf("seed thought: %v", err)
	}
	n := New("clock-check", WithThoughtStore(st), withPolicyClock(func() time.Time { return now }))
	return n
}

// TestClockBackwardIsImplausibleWarned pins ADR 0076 D1: a clock BEFORE the
// newest persisted timestamp is implausible backwards — the navi warns, name
// the floor, and record the health entry; it does not refuse to serve (D2).
func TestClockBackwardIsImplausibleWarned(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := now.Add(48 * time.Hour) // written "in the future" of the clock
	n := clockTestNavi(t, now, stamp)
	var buf bytes.Buffer
	n.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h, bad := n.reportClockCheck()
	if !bad {
		t.Fatal("a clock before the newest persisted timestamp must be reported implausible")
	}
	if h.State != ConnectorFailed || !strings.Contains(h.Reason, "implausible") {
		t.Errorf("health = %+v, want a failed state naming the implausible clock", h)
	}
	if !strings.Contains(buf.String(), "clock is implausible backwards") {
		t.Errorf("no WARN in the log: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "deferred work will not run") {
		t.Errorf("the WARN must name the consequence (deferred work): %q", buf.String())
	}
}

// TestClockPlausibleIsSilent pins the other side: a clock at or after the
// newest persisted timestamp is plausible and nothing is reported. The forward
// case (now far ahead) is NOT flagged — a long power-off is legitimate (D3).
func TestClockPlausibleIsSilent(t *testing.T) {
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{
		stamp,                          // same instant
		stamp.Add(time.Second),         // just after
		stamp.Add(90 * 24 * time.Hour), // far ahead: a long power-off
	} {
		n := clockTestNavi(t, now, stamp)
		if _, bad := n.reportClockCheck(); bad {
			t.Errorf("clock %v with stamp %v reported implausible, want plausible", now, stamp)
		}
	}
}

// TestClockCheckFoldsIntoHealthAtAssemble pins D1/D4's wiring: assemble() runs
// the check and the entry lands in the navi's clockHealth (folded into the
// serve-time health view).
func TestClockCheckFoldsIntoHealthAtAssemble(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := now.Add(time.Hour)
	n := clockTestNavi(t, now, stamp)
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if n.clockHealth == nil {
		t.Fatal("assemble() did not record the clock health entry")
	}
	if n.clockHealth.State != ConnectorFailed {
		t.Errorf("clockHealth state = %q, want %q", n.clockHealth.State, ConnectorFailed)
	}
}

// TestDeferOverdueIsDerivedNotALifecycleStatus pins ADR 0076 D4: a pending
// thought whose deferral is before the clock floor is reported overdue when
// the clock is implausible backwards, and it is a derived diagnostic — the
// thought's own status is untouched.
func TestDeferOverdueIsDerivedNotALifecycleStatus(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	floor := now.Add(48 * time.Hour)

	// A thought whose DeferUntil is before the floor (the clock floor is the
	// newest persisted timestamp: the deferral is in the floor's past).
	pending := &thought.Thought{
		ID: "pending-past-due", Status: thought.ThoughtPending,
		DeferUntil: now.Add(time.Hour), // past the queue's now, before the floor? no: before the floor
	}
	n := New("clock-overdue")
	n.clockCheckResult = clockCheck{now: now, floor: floor, source: "newest persisted timestamp"}

	if !n.deferOverdue(pending) {
		t.Errorf("a pending thought deferred before the floor must be overdue")
	}
	if pending.Status != thought.ThoughtPending {
		t.Errorf("status = %q, want pending — defer_overdue is derived, not a lifecycle change", pending.Status)
	}

	// Not overdue when the clock is plausible.
	n.clockCheckResult = clockCheck{now: floor.Add(time.Hour), floor: floor}
	if n.deferOverdue(pending) {
		t.Errorf("a plausible clock must not report a deferral overdue")
	}

	// Not overdue when the deferral is after the floor.
	n.clockCheckResult = clockCheck{now: now, floor: floor}
	later := &thought.Thought{ID: "later", Status: thought.ThoughtPending, DeferUntil: floor.Add(time.Hour)}
	if n.deferOverdue(later) {
		t.Errorf("a deferral after the floor is not overdue")
	}
}
