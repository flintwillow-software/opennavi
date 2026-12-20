package navi

import (
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// ── explicit close of an awaiting conversation (NAVI-665, ADR 0050) ─────

// seedStore writes thoughts directly to the thought store before the navi is
// built, so recovery adopts them in the state each test needs (an awaiting
// conversation is dormant work that only a portal can close).
func seedStore(t *testing.T, rows ...*thought.Thought) *thought.MemoryStore {
	t.Helper()
	st := thought.NewMemoryStore()
	for _, r := range rows {
		if r.CreatedAt.IsZero() {
			r.CreatedAt = time.Now().UTC()
		}
		if r.UpdatedAt.IsZero() {
			r.UpdatedAt = r.CreatedAt
		}
		if err := st.SaveThought(r); err != nil {
			t.Fatalf("seed thought %s: %v", r.ID, err)
		}
	}
	return st
}

// awaitingConversation builds the seeded row for a conversation waiting for
// the user (ADR 0050 decisions 2, 9, 10).
func awaitingConversation(id string, dependsOn []string) *thought.Thought {
	return &thought.Thought{
		ID:         id,
		Prompt:     "conversation " + id,
		Priority:   4,
		Status:     thought.ThoughtAwaitingInput,
		DependsOn:  dependsOn,
		Foreground: true,
		Metadata:   map[string]string{thought.MetadataRole: thought.RoleConversation},
	}
}

// TestCloseAwaitingFiresPlanClose: CloseAwaiting's EventCompleted is what the
// normal post-thought pipeline listens to (ADR 0050 decision 10). A plan whose
// last stage is an awaiting conversation closes only because CloseAwaiting
// emitted EventCompleted — the stage before it completed while the
// conversation still awaited the user, so nothing else could trigger closure.
func TestCloseAwaitingFiresPlanClose(t *testing.T) {
	alice := principal.MustParse("user:alice")
	stage1 := &thought.Thought{
		ID: "t1", Prompt: "stage one", Priority: 4,
		Status: thought.ThoughtComplete, Result: "done",
	}
	conv := awaitingConversation("conv", []string{"t1"})
	conv.Origin = alice
	st := seedStore(t, stage1, conv)

	r := newRecordingRunner()
	r.release() // the verification the pipeline queues may run freely
	n := New("close-awaiting-plan", WithRunner(r), WithWorkers(2), WithThoughtStore(st))
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting: %v", err)
	}
	closed, err := n.Thoughts.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != thought.ThoughtComplete {
		t.Fatalf("conv status after CloseAwaiting = %q, want complete", closed.Status)
	}
	if closed.Metadata[thought.MetadataClosedBy] != "portal" {
		t.Fatalf("conv closed_by = %q, want portal", closed.Metadata[thought.MetadataClosedBy])
	}
	if closed.Origin != alice {
		t.Fatalf("attribution not preserved by CloseAwaiting: origin = %v, want %v", closed.Origin, alice)
	}

	check := waitForThought(t, n, func(x *thought.Thought) bool {
		return strings.HasPrefix(x.ID, verifyIDPrefix)
	}, "the verification queued by CloseAwaiting's completion")
	if len(check.DependsOn) != 1 || check.DependsOn[0] != "conv" {
		t.Fatalf("verification depends_on = %v, want the plan's sink [conv]", check.DependsOn)
	}
	if check.Metadata[thought.MetadataOrigin] != thought.OriginSelf {
		t.Fatalf("verification origin = %q, want self", check.Metadata[thought.MetadataOrigin])
	}
}

// TestCloseAwaitingReleasesDependentAndRunsIt: a conversation's children stay
// blocked while it awaits the user; its explicit close completes it and
// releases them, the workers wake on the completion, and the run drains the
// now-complete plan into a verification on its sink.
func TestCloseAwaitingReleasesDependentAndRunsIt(t *testing.T) {
	now := time.Now().UTC()
	conv := awaitingConversation("conv", nil)
	child := &thought.Thought{
		ID: "child", Prompt: "follow-up", Priority: 4,
		Status: thought.ThoughtPending, DependsOn: []string{"conv"},
		CreatedAt: now, UpdatedAt: now,
	}
	st := seedStore(t, conv, child)

	r := newRecordingRunner()
	r.release()
	n := New("close-awaiting-dependent", WithRunner(r), WithWorkers(1), WithThoughtStore(st))
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// The child stays blocked behind its awaiting parent.
	gotChild, err := n.Thoughts.GetThought("child")
	if err != nil {
		t.Fatal(err)
	}
	if gotChild.Status != thought.ThoughtPending {
		t.Fatalf("child status while parent awaits = %q, want pending (blocked)", gotChild.Status)
	}

	if err := n.Thoughts.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting: %v", err)
	}
	waitStatus(t, n, "child", string(thought.ThoughtComplete))

	check := waitForThought(t, n, func(x *thought.Thought) bool {
		return strings.HasPrefix(x.ID, verifyIDPrefix)
	}, "the verification queued once the released child completed")
	if len(check.DependsOn) != 1 || check.DependsOn[0] != "child" {
		t.Fatalf("verification depends_on = %v, want the plan's sink [child]", check.DependsOn)
	}
}
