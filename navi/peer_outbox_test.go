package navi

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/principal"
)

// NAVI-760: the DURABLE peer outbox. Before this change the outbox was an
// in-memory slice, so a stop discarded unsent mail (ADR 0059 decision 3
// recorded the deferral). The three properties the issue asks for:
//
//   1. a stop/restart with an UNACKED message delivers it when the peer
//      returns — the store-and-forward survival the issue is about;
//   2. PER-MESSAGE keys do not coalesce — two distinct unacked messages both
//      survive a restart (the ADR 0046 decision 7 defect: one key for the
//      whole mailbox would collapse them into the last one written);
//   3. expiry is honoured — a message past its ExpiresAt is dropped, not
//      retried forever (ADR 0046 decision 6).

// sharedOutboxCandidate is a datastore candidate over a backend the test
// owns, so a restarted navi reads the SAME durable outbox the first one
// wrote (the ramfirst_test.go `shared` pattern).
func sharedOutboxCandidate(backend datastore.Backend) datastore.Candidate {
	return datastore.Candidate{
		Name:    "shared-outbox",
		Default: true,
		Open:    func(datastore.Params) (datastore.Backend, error) { return backend, nil },
	}
}

// buildPeerNaviWithDatastore is buildPeerNaviAt plus a durable backend. A
// relayAddr of "" declares no relay, which is the shape the expiry test
// wants: a link with a roster and a datastore but no store-and-forward.
func buildPeerNaviWithDatastore(t *testing.T, name, keyPath string, own *Identity, other *Identity, relayAddr string, backend datastore.Backend) *peerTestNavi {
	t.Helper()
	if err := writeIdentityPEM(keyPath, own); err != nil {
		t.Fatalf("%s key file: %v", name, err)
	}
	id, err := LoadIdentity(name, keyPath)
	if err != nil {
		t.Fatalf("%s identity: %v", name, err)
	}
	otherKey, err := NewEd25519Key(other.Ref().Name()+"-key", other.PublicKey())
	if err != nil {
		t.Fatalf("%s trust pin: %v", name, err)
	}
	otherResolved, err := NewPrincipal(other.Ref(), otherKey)
	if err != nil {
		t.Fatalf("%s trust principal: %v", name, err)
	}
	principals, err := NewPrincipals(otherResolved)
	if err != nil {
		t.Fatalf("%s trust store: %v", name, err)
	}
	peerDecl, err := NewPeer(other.Ref())
	if err != nil {
		t.Fatalf("%s roster: %v", name, err)
	}
	opts := []Option{
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithIdentity(keyPath),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPeers(peerDecl),
		WithPeerScopes("team/alpha"),
		WithTrustSource(principals),
	}
	if relayAddr != "" {
		opts = append(opts, WithPeerRelays(relayAddr))
	}
	n := New(name, opts...)
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("%s model: %v", name, err)
	}
	if err := n.Datastores.Add(sharedOutboxCandidate(backend)); err != nil {
		t.Fatalf("%s datastore: %v", name, err)
	}
	return &peerTestNavi{n: n, id: id, ref: id.Ref(), addr: relayAddr}
}

// pendingOutbox is a white-box count of the link's in-memory retry queue.
func pendingOutbox(l *peerLink) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.outbox)
}

// durableOutbox reads the persisted pending messages through the handle.
func durableOutbox(t *testing.T, n *Navi, from principal.Ref) []datastore.PeerOutboxRecord {
	t.Helper()
	if err := n.Datastores.Handle().FlushWrites(); err != nil {
		t.Fatalf("flush writes: %v", err)
	}
	recs, err := n.Datastores.Handle().LoadOutbox(from)
	if err != nil {
		t.Fatalf("load outbox: %v", err)
	}
	return recs
}

// TestPeerOutboxSurvivesRestartAndDeliversOnReturn is property 1: a message
// staged while the peer is offline is durable, a restart reloads it, and the
// reloaded link re-sends it when the peer returns.
func TestPeerOutboxSurvivesRestartAndDeliversOnReturn(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	alphaKeyPath := filepath.Join(t.TempDir(), "alpha.pem")
	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")

	alpha := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, relayAddr, backend)
	cancelA, doneA := startServing(t, alpha.n)

	// Beta publishes presence once so alpha learns its PeerID and agreement
	// key, then goes offline.
	beta := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, relayAddr, backend)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)
	waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)
	stopServing(t, cancelB, doneB)

	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)

	// Alpha sends while beta is offline: the relay holds the mail and the
	// outbox keeps the copy until the ack.
	m1, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "survive the restart", "")
	if err != nil {
		t.Fatalf("Send m1: %v", err)
	}
	if got := pendingOutbox(alpha.n.peerLink); got != 1 {
		t.Fatalf("outbox holds %d messages, want 1", got)
	}
	if got := len(durableOutbox(t, alpha.n, alphaID.Ref())); got != 1 {
		t.Fatalf("durable outbox holds %d messages, want 1 (the copy must be persisted, not just in memory)", got)
	}

	// Restart alpha: the in-memory queue is discarded, the durable one is not.
	stopServing(t, cancelA, doneA)

	alpha2 := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, relayAddr, backend)
	cancelA2, doneA2 := startServing(t, alpha2.n)
	defer stopServing(t, cancelA2, doneA2)
	waitLink(t, alpha2.n)

	if got := pendingOutbox(alpha2.n.peerLink); got != 1 {
		t.Fatalf("after restart the outbox holds %d messages, want 1 (the pending message was not reloaded)", got)
	}
	alpha2.n.peerLink.mu.Lock()
	restoredID := alpha2.n.peerLink.outbox[0].ID
	alpha2.n.peerLink.mu.Unlock()
	if restoredID != m1 {
		t.Fatalf("restored envelope id = %q, want %q (a resend must reuse the same id so the receiver dedups)", restoredID, m1)
	}

	// Beta returns; alpha re-learns its facts and the reloaded message is
	// re-sent.
	beta2 := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, relayAddr, backend)
	cancelB2, doneB2 := startServing(t, beta2.n)
	defer stopServing(t, cancelB2, doneB2)
	waitLink(t, beta2.n)
	waitPresence(t, alpha2.n.peerLink, "team/alpha", beta.ref)

	alpha2.n.peerLink.drainOutbox(context.Background())
	got := waitThought(t, beta2.n, "peer-alpha-"+m1)
	if got.Prompt != "survive the restart" {
		t.Fatalf("delivered prompt = %q, want the body sent before the restart", got.Prompt)
	}
}

// TestPeerOutboxPerMessageKeysDoNotCoalesce is property 2: two DISTINCT
// unacked messages are two entries under two keys, so both survive a restart.
// A single key for the whole mailbox would leave one (ADR 0046 decision 7).
func TestPeerOutboxPerMessageKeysDoNotCoalesce(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	alphaKeyPath := filepath.Join(t.TempDir(), "alpha.pem")
	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")

	alpha := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, relayAddr, backend)
	cancelA, doneA := startServing(t, alpha.n)

	beta := buildPeerNaviWithDatastore(t, "beta", betaKeyPath, betaID, alphaID, relayAddr, backend)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)
	waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)
	stopServing(t, cancelB, doneB)

	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)

	m1, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "first", "")
	if err != nil {
		t.Fatalf("Send m1: %v", err)
	}
	m2, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "second", "")
	if err != nil {
		t.Fatalf("Send m2: %v", err)
	}
	if m1 == m2 {
		t.Fatal("the two sends share an envelope id")
	}
	if got := len(durableOutbox(t, alpha.n, alphaID.Ref())); got != 2 {
		t.Fatalf("durable outbox holds %d messages, want 2 (per-message keys must not coalesce)", got)
	}

	stopServing(t, cancelA, doneA)

	alpha2 := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, relayAddr, backend)
	cancelA2, doneA2 := startServing(t, alpha2.n)
	defer stopServing(t, cancelA2, doneA2)
	waitLink(t, alpha2.n)

	recs := durableOutbox(t, alpha2.n, alphaID.Ref())
	if len(recs) != 2 {
		t.Fatalf("after restart the durable outbox holds %d messages, want 2", len(recs))
	}
	if got := pendingOutbox(alpha2.n.peerLink); got != 2 {
		t.Fatalf("after restart the in-memory outbox holds %d messages, want 2 (a distinct message was collapsed)", got)
	}
	ids := map[string]bool{}
	alpha2.n.peerLink.mu.Lock()
	for _, e := range alpha2.n.peerLink.outbox {
		ids[e.ID] = true
	}
	alpha2.n.peerLink.mu.Unlock()
	if !ids[m1] || !ids[m2] {
		t.Fatalf("restored ids = %v, want both %s and %s", ids, m1, m2)
	}

	// The sequence high-water mark survives too, so a resend after the
	// restart does not reuse a sequence the receiver has already seen.
	alpha2.n.peerLink.mu.Lock()
	seq := alpha2.n.peerLink.seq[beta.ref.String()]
	alpha2.n.peerLink.mu.Unlock()
	if seq < 2 {
		t.Fatalf("restored per-peer sequence = %d, want at least 2", seq)
	}
}

// TestPeerOutboxHonoursExpiry is property 3: a message past its ExpiresAt is
// given up on — dropped by the retry loop, and dropped at load after a
// restart — rather than retried forever (ADR 0046 decision 6).
func TestPeerOutboxHonoursExpiry(t *testing.T) {
	clearProviderEnv(t)
	backend := inmem.New()

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	alphaKeyPath := filepath.Join(t.TempDir(), "alpha.pem")

	// No relay: this test drives the outbox directly, not store-and-forward.
	alpha := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, "", backend)
	cancelA, doneA := startServing(t, alpha.n)
	waitLink(t, alpha.n)

	now := time.Now().UTC()
	expired, err := NewPeerEnvelope(alphaID.Ref(), betaID.Ref(), "", 1, []byte("too late"), now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("expired envelope: %v", err)
	}
	expired.ExpiresAt = now.Add(-time.Hour)
	alpha.n.peerLink.stage(expired, []byte("sealed-expired"))
	if got := pendingOutbox(alpha.n.peerLink); got != 1 {
		t.Fatalf("staged outbox holds %d messages, want 1", got)
	}

	// The retry loop drops it: expiry is the outer bound.
	alpha.n.peerLink.drainOutbox(context.Background())
	if got := pendingOutbox(alpha.n.peerLink); got != 0 {
		t.Fatalf("after the retry pass the outbox holds %d messages, want 0 (an expired message must be dropped)", got)
	}
	if got := len(durableOutbox(t, alpha.n, alphaID.Ref())); got != 0 {
		t.Fatalf("durable outbox holds %d expired messages, want 0", got)
	}

	// And the load path drops it too: a message that expired while the navi
	// was stopped must not be resurrected by the restart.
	stale := datastore.PeerOutboxRecord{
		ID:        "expired-while-stopped",
		To:        betaID.Ref(),
		Sealed:    []byte("sealed-stale"),
		Seq:       7,
		SentAt:    now.Add(-2 * time.Hour),
		ExpiresAt: now.Add(-time.Hour),
	}
	if err := alpha.n.Datastores.Handle().SaveOutboxRecord(alphaID.Ref(), stale); err != nil {
		t.Fatalf("persist stale record: %v", err)
	}

	stopServing(t, cancelA, doneA)

	alpha2 := buildPeerNaviWithDatastore(t, "alpha", alphaKeyPath, alphaID, betaID, "", backend)
	cancelA2, doneA2 := startServing(t, alpha2.n)
	defer stopServing(t, cancelA2, doneA2)
	waitLink(t, alpha2.n)

	if got := pendingOutbox(alpha2.n.peerLink); got != 0 {
		t.Fatalf("after restart the outbox holds %d messages, want 0 (an expired message was resurrected)", got)
	}
	if got := len(durableOutbox(t, alpha2.n, alphaID.Ref())); got != 0 {
		t.Fatalf("after restart the durable outbox holds %d messages, want 0", got)
	}
}
