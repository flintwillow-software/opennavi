package navi

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/principal"
)

// NAVI-948: the DURABLE peer inbox. Before this change the receiver's dedup
// and ordering state (seenIDs, order, buffer) lived only in memory, so a
// receiver restart reset order[from] to zero and the next envelope (say seq 8)
// was buffered as a gap and never delivered. The three properties the issue
// asks for:
//
//   1. a receiver restart RESUMES ordering — a sender at seq N, receiver
//      restarts, the next envelope (N+1) is delivered, not buffered as a gap;
//   2. a redelivered envelope does NOT duplicate a thought — the deterministic
//      inbound id makes the redelivery collide on the queue;
//   3. the persisted high-water is a FLOOR — it makes restart resume ordering,
//      it does NOT make a genuinely missing sequence silently skippable
//      (ADR 0071 decision 6).

// sealFrom signs and seals an envelope from sender to the receiver's
// agreement key, the way the accept path expects it on the wire.
func sealFrom(t *testing.T, sender, receiver *peerTestNavi, env *Envelope) []byte {
	t.Helper()
	signed, err := SignPeerEnvelope(env, sender.id)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	rx, err := receiver.id.x25519Public()
	if err != nil {
		t.Fatalf("receiver agreement key: %v", err)
	}
	sealed, err := SealPeerEnvelope(signed, sender.id, rx)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return sealed
}

// durableInboxOrder reads the persisted per-sender marks through the handle.
func durableInboxOrder(t *testing.T, n *Navi, owner principal.Ref) map[string]uint64 {
	t.Helper()
	if err := n.Datastores.Handle().FlushWrites(); err != nil {
		t.Fatalf("flush writes: %v", err)
	}
	marks, err := n.Datastores.Handle().LoadInboxOrder(owner)
	if err != nil {
		t.Fatalf("load inbox order: %v", err)
	}
	return marks
}

// durableInboxSeen reads the persisted seen ids through the handle.
func durableInboxSeen(t *testing.T, n *Navi, owner principal.Ref) []datastore.SeenID {
	t.Helper()
	if err := n.Datastores.Handle().FlushWrites(); err != nil {
		t.Fatalf("flush writes: %v", err)
	}
	seen, err := n.Datastores.Handle().LoadInboxSeen(owner)
	if err != nil {
		t.Fatalf("load inbox seen: %v", err)
	}
	return seen
}

// TestPeerInboxResumesOrderingAfterRestart is property 1: the defect this
// increment exists to fix. The sender delivers seq 1..N, the receiver restarts
// (its in-memory order map discarded), and the NEXT envelope (N+1) is
// delivered — not buffered as a permanent gap.
func TestPeerInboxResumesOrderingAfterRestart(t *testing.T) {
	clearProviderEnv(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")

	// A relay-less link: this test drives accept directly, not the wire.
	alpha := buildPeerNaviWithDatastore(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, "", backend)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	waitLink(t, alpha.n)

	beta := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)

	// Beta accepts seq 1 and 2 from alpha: the mark advances to 2, persisted.
	for seq := uint64(1); seq <= 2; seq++ {
		env, err := NewPeerEnvelope(alpha.ref, beta.ref, "", seq, []byte("msg"), time.Now())
		if err != nil {
			t.Fatalf("envelope seq %d: %v", seq, err)
		}
		if _, err := beta.n.peerLink.accept(sealFrom(t, alpha, beta, env), "test"); err != nil {
			t.Fatalf("accept seq %d: %v", seq, err)
		}
		waitThought(t, beta.n, "peer-alpha-"+env.ID)
	}
	if got := durableInboxOrder(t, beta.n, betaID.Ref())[alpha.ref.String()]; got != 2 {
		t.Fatalf("persisted mark = %d, want 2 (the mark must advance at delivery)", got)
	}

	// Restart beta: the in-memory order map is discarded, the durable mark is
	// not.
	stopServing(t, cancelB, doneB)
	beta2 := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB2, doneB2 := startServing(t, beta2.n)
	defer stopServing(t, cancelB2, doneB2)
	waitLink(t, beta2.n)

	// The mark was restored, so the receiver resumes at 3.
	beta2.n.peerLink.mu.Lock()
	restored := beta2.n.peerLink.order[alpha.ref.String()]
	beta2.n.peerLink.mu.Unlock()
	if restored != 2 {
		t.Fatalf("restored order[alpha] = %d, want 2 (a restart must resume ordering, not reset it)", restored)
	}

	// The next envelope (seq 3) is DELIVERED, not buffered as a gap. Without
	// the durable mark it would be ahead of expected==1 and sit in the buffer
	// forever.
	env3, err := NewPeerEnvelope(alpha.ref, beta2.ref, "", 3, []byte("after restart"), time.Now())
	if err != nil {
		t.Fatalf("envelope seq 3: %v", err)
	}
	if _, err := beta2.n.peerLink.accept(sealFrom(t, alpha, beta2, env3), "test"); err != nil {
		t.Fatalf("accept seq 3: %v", err)
	}
	got := waitThought(t, beta2.n, "peer-alpha-"+env3.ID)
	if got.Prompt != "after restart" {
		t.Fatalf("delivered prompt = %q, want the post-restart body", got.Prompt)
	}
}

// TestPeerInboxRedeliveryDoesNotDuplicate is property 2: a redelivered
// envelope — after a restart, or on the wire — collides on the deterministic
// inbound id rather than spawning a second thought.
func TestPeerInboxRedeliveryDoesNotDuplicate(t *testing.T) {
	clearProviderEnv(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")

	alpha := buildPeerNaviWithDatastore(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, "", backend)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	waitLink(t, alpha.n)

	beta := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)

	env, err := NewPeerEnvelope(alpha.ref, beta.ref, "", 1, []byte("only once"), time.Now())
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	sealed := sealFrom(t, alpha, beta, env)
	if _, err := beta.n.peerLink.accept(sealed, "test"); err != nil {
		t.Fatalf("accept: %v", err)
	}
	waitThought(t, beta.n, "peer-alpha-"+env.ID)

	// The seen id is persisted, so a restart restores dedup.
	if got := durableInboxSeen(t, beta.n, betaID.Ref()); len(got) != 1 || got[0].ID != env.ID {
		t.Fatalf("persisted seen = %+v, want the one delivered id", got)
	}

	stopServing(t, cancelB, doneB)
	beta2 := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB2, doneB2 := startServing(t, beta2.n)
	defer stopServing(t, cancelB2, doneB2)
	waitLink(t, beta2.n)

	// A redelivery of the SAME envelope after the restart: it must NOT add a
	// second thought (the deterministic inbound id would collide anyway, but
	// the restored seen set is what makes the redelivery acked without a
	// delivery attempt).
	before := len(beta2.n.Thoughts.GetThoughts())
	if _, err := beta2.n.peerLink.accept(sealed, "test"); err != nil {
		t.Fatalf("accept redelivery: %v", err)
	}
	after := len(beta2.n.Thoughts.GetThoughts())
	if after != before {
		t.Fatalf("thoughts went from %d to %d on a redelivery, want no new thought", before, after)
	}
}

// TestPeerInboxMarkIsAFloorNotASkip is property 3: a persisted high-water
// makes restart resume ordering; it does NOT make a genuinely missing sequence
// skippable. An envelope ahead of a gap still buffers after a restart, and the
// gap itself stays un-marked.
func TestPeerInboxMarkIsAFloorNotASkip(t *testing.T) {
	clearProviderEnv(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")

	alpha := buildPeerNaviWithDatastore(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, "", backend)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	waitLink(t, alpha.n)

	beta := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)

	// Deliver seq 1, then accept seq 3 (a genuine gap: seq 2 never arrives).
	env1, err := NewPeerEnvelope(alpha.ref, beta.ref, "", 1, []byte("one"), time.Now())
	if err != nil {
		t.Fatalf("env1: %v", err)
	}
	if _, err := beta.n.peerLink.accept(sealFrom(t, alpha, beta, env1), "test"); err != nil {
		t.Fatalf("accept seq 1: %v", err)
	}
	waitThought(t, beta.n, "peer-alpha-"+env1.ID)

	env3, err := NewPeerEnvelope(alpha.ref, beta.ref, "", 3, []byte("three"), time.Now())
	if err != nil {
		t.Fatalf("env3: %v", err)
	}
	if _, err := beta.n.peerLink.accept(sealFrom(t, alpha, beta, env3), "test"); err != nil {
		t.Fatalf("accept seq 3: %v", err)
	}
	// Seq 3 is ahead of the gap: buffered, not delivered, and NOT marked.
	if _, err := beta.n.Thoughts.GetThought("peer-alpha-" + env3.ID); err == nil {
		t.Fatal("an out-of-order envelope was delivered before its predecessor")
	}
	if got := durableInboxOrder(t, beta.n, betaID.Ref())[alpha.ref.String()]; got != 1 {
		t.Fatalf("persisted mark = %d, want 1 (the mark is a floor, advanced only at delivery)", got)
	}

	// Restart: the mark restores to 1, so seq 3 still sits ahead of the gap
	// (expected 2) and buffers — the missing sequence is NOT silently skipped.
	stopServing(t, cancelB, doneB)
	beta2 := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, "", backend)
	cancelB2, doneB2 := startServing(t, beta2.n)
	defer stopServing(t, cancelB2, doneB2)
	waitLink(t, beta2.n)

	env3b, err := NewPeerEnvelope(alpha.ref, beta2.ref, "", 3, []byte("three"), time.Now())
	if err != nil {
		t.Fatalf("env3b: %v", err)
	}
	if _, err := beta2.n.peerLink.accept(sealFrom(t, alpha, beta2, env3b), "test"); err != nil {
		t.Fatalf("accept seq 3 after restart: %v", err)
	}
	if _, err := beta2.n.Thoughts.GetThought("peer-alpha-" + env3b.ID); err == nil {
		t.Fatal("seq 3 was delivered after a restart even though seq 2 is still missing (the mark made a gap skippable)")
	}

	// The gap fills: seq 2 arrives and both 2 and 3 deliver, in order.
	env2, err := NewPeerEnvelope(alpha.ref, beta2.ref, "", 2, []byte("two"), time.Now())
	if err != nil {
		t.Fatalf("env2: %v", err)
	}
	if _, err := beta2.n.peerLink.accept(sealFrom(t, alpha, beta2, env2), "test"); err != nil {
		t.Fatalf("accept seq 2: %v", err)
	}
	waitThought(t, beta2.n, "peer-alpha-"+env2.ID)
	waitThought(t, beta2.n, "peer-alpha-"+env3b.ID)
	if got := durableInboxOrder(t, beta2.n, betaID.Ref())[alpha.ref.String()]; got != 3 {
		t.Fatalf("persisted mark after the gap filled = %d, want 3", got)
	}
}
