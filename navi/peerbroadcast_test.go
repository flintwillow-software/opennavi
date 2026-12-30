package navi

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
)

// NAVI-761 egress: the fan-out that did not exist (ADR 0059 decision 6 was
// documented intent — "a loop of sealed point-to-point sends" — with no code)
// and the agent-facing broadcast tool. These tests falsify the claims rather
// than restating them:
//
//   - the GUARANTEED path reaches EVERY member of the scope, each with its own
//     ack-gated delivery, and survives a restart via the durable outbox —
//     which is what makes it the path work delivery can rely on;
//   - a peer outside the scope is not a member and is not sent to;
//   - a scope nobody publishes to is an EMPTY result, not an error;
//   - the best-effort Publish still delivers over the topic channel;
//   - the tool refuses before the link serves (the lifecycle gate) and
//     DEFAULTS to the guaranteed fan-out — a group send is never silently
//     downgraded to lossy (ADR 0059 decision 3).

// ── a mesh of navis, each declaring the others in its roster ─────────────

// meshNode is one navi in the test mesh: its name (which is its identity's
// name, so serve reloads the same key) and the scopes it declares as its own
// and that the others declare about it.
type meshNode struct {
	name   string
	scopes []string
}

// meshIdentities mints one identity per node. Identities are generated ONCE
// and reused across a restart, because a restarted navi must load the SAME key
// (the same PeerID, the same signature key) for held mail to be deliverable.
func meshIdentities(t *testing.T, nodes []meshNode) map[string]*Identity {
	t.Helper()
	ids := make(map[string]*Identity, len(nodes))
	for _, nd := range nodes {
		ids[nd.name] = peerIdentity(t, nd.name)
	}
	return ids
}

// buildMesh builds one navi per node, each pinning every OTHER node's key and
// declaring every other node in its roster with that node's scopes. It is the
// symmetric wiring a group needs: a broadcast member must be in the sender's
// roster, and the sender must be in the member's roster for the member to
// accept what arrives. keyPaths lets a restart reuse the identity file the
// first process wrote; a nil map gives each navi a fresh temp path.
func buildMesh(t *testing.T, relayAddr string, backend datastore.Backend, nodes []meshNode, ids map[string]*Identity, keyPaths map[string]string) map[string]*peerTestNavi {
	t.Helper()
	out := make(map[string]*peerTestNavi, len(nodes))
	for _, nd := range nodes {
		var principals []*Principal
		var roster []*Peer
		for _, other := range nodes {
			if other.name == nd.name {
				continue
			}
			key, err := NewEd25519Key(other.name+"-key", ids[other.name].PublicKey())
			if err != nil {
				t.Fatalf("%s trust pin for %s: %v", nd.name, other.name, err)
			}
			p, err := NewPrincipal(ids[other.name].Ref(), key)
			if err != nil {
				t.Fatalf("%s trust principal for %s: %v", nd.name, other.name, err)
			}
			principals = append(principals, p)
			peerDecl, err := NewPeer(ids[other.name].Ref(), WithScopes(other.scopes...))
			if err != nil {
				t.Fatalf("%s roster entry for %s: %v", nd.name, other.name, err)
			}
			roster = append(roster, peerDecl)
		}
		trust, err := NewPrincipals(principals...)
		if err != nil {
			t.Fatalf("%s trust store: %v", nd.name, err)
		}
		keyPath := ""
		if keyPaths != nil {
			keyPath = keyPaths[nd.name]
		}
		if keyPath == "" {
			keyPath = filepath.Join(t.TempDir(), nd.name+".pem")
		}
		if err := writeIdentityPEM(keyPath, ids[nd.name]); err != nil {
			t.Fatalf("%s key file: %v", nd.name, err)
		}
		id, err := LoadIdentity(nd.name, keyPath)
		if err != nil {
			t.Fatalf("%s identity: %v", nd.name, err)
		}
		n := New(nd.name,
			WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
			WithIdentity(keyPath),
			WithPeerHost("/ip4/127.0.0.1/tcp/0"),
			WithPeers(roster...),
			WithPeerScopes(nd.scopes...),
			WithPeerRelays(relayAddr),
			WithTrustSource(trust),
		)
		if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
			t.Fatalf("%s model: %v", nd.name, err)
		}
		if backend != nil {
			if err := n.Datastores.Add(sharedOutboxCandidate(backend)); err != nil {
				t.Fatalf("%s datastore: %v", nd.name, err)
			}
		}
		out[nd.name] = &peerTestNavi{n: n, id: id, ref: id.Ref(), addr: relayAddr}
	}
	return out
}

// buildSimpleMesh is buildMesh with identities minted internally — the shape
// every test that does NOT restart a navi wants.
func buildSimpleMesh(t *testing.T, relayAddr string, backend datastore.Backend, nodes []meshNode) map[string]*peerTestNavi {
	t.Helper()
	return buildMesh(t, relayAddr, backend, nodes, meshIdentities(t, nodes), nil)
}

// teamAlphaMesh is the three-navi mesh every fan-out test uses.
func teamAlphaMesh() []meshNode {
	return []meshNode{
		{name: "alpha", scopes: []string{"team/alpha"}},
		{name: "beta", scopes: []string{"team/alpha"}},
		{name: "gamma", scopes: []string{"team/alpha"}},
	}
}

// ── membership: who is in a scope ────────────────────────────────────────

// TestBroadcastScopeMembership is the membership rule, asserted exactly: a
// peer is a member of a scope its declared scopes COVER (prefix on segment
// boundaries), a peer outside the scope is not, a peer that declares no scopes
// is in no group, and a roster that lists this navi does not make it a
// recipient of its own broadcast.
func TestBroadcastScopeMembership(t *testing.T) {
	own := peerIdentity(t, "alpha")
	inScope := peerIdentity(t, "beta")
	outOfScope := peerIdentity(t, "delta")
	scopeless := peerIdentity(t, "epsilon")

	roster := newCollection("peer", func(p *Peer) string { return p.Ref().String() }, validatePeer)
	for _, decl := range []*Peer{
		MustPeer(inScope.Ref().String(), WithScopes("team/alpha")),
		MustPeer(outOfScope.Ref().String(), WithScopes("team/beta")),
		MustPeer(scopeless.Ref().String()),
		MustPeer(own.Ref().String(), WithScopes("team/alpha")), // this navi, listed in its own roster
	} {
		if err := roster.Add(decl); err != nil {
			t.Fatalf("roster add %s: %v", decl.Ref(), err)
		}
	}
	l := &peerLink{id: own, roster: roster}

	members := l.scopeMembers("team/alpha")
	if len(members) != 1 || members[0].Ref() != inScope.Ref() {
		refs := make([]string, 0, len(members))
		for _, m := range members {
			refs = append(refs, m.Ref().String())
		}
		t.Fatalf("members of team/alpha = %v, want exactly [%s]", refs, inScope.Ref())
	}

	// The namespace covers a topic UNDER it (ScopeMatches, ADR 0031 d7), so a
	// peer that publishes to team/alpha is in team/alpha/notices too.
	if got := l.scopeMembers("team/alpha/notices"); len(got) != 1 || got[0].Ref() != inScope.Ref() {
		t.Fatalf("members of team/alpha/notices = %d, want 1 (the namespace covers a topic under it)", len(got))
	}
	// A prefix is only a prefix on a segment boundary: team/alpha does NOT
	// cover team/alphabet.
	if got := l.scopeMembers("team/alphabet"); len(got) != 0 {
		t.Fatalf("members of team/alphabet = %d, want 0 (a namespace is not a wildcard)", len(got))
	}
	// A peer that declares team/beta is a member of team/beta, and a peer that
	// declares no scopes is reachable but not discoverable.
	if got := l.scopeMembers("team/beta"); len(got) != 1 || got[0].Ref() != outOfScope.Ref() {
		t.Fatalf("members of team/beta = %d, want exactly delta (a scopeless peer is in no group)", len(got))
	}
}

// TestBroadcastEmptyScopeIsNotAnError: a scope nobody publishes to has no
// members, and that is an ANSWER ("nobody is here"), not a failure.
func TestBroadcastEmptyScopeIsNotAnError(t *testing.T) {
	own := peerIdentity(t, "alpha")
	roster := newCollection("peer", func(p *Peer) string { return p.Ref().String() }, validatePeer)
	if err := roster.Add(MustPeer("navi:delta", WithScopes("team/beta"))); err != nil {
		t.Fatal(err)
	}
	l := &peerLink{id: own, roster: roster}

	ids, err := l.SendToScope(context.Background(), "team/alpha", "anyone there?", "")
	if err != nil {
		t.Fatalf("SendToScope to an empty scope = %v, want nil (an empty group is an empty result)", err)
	}
	if len(ids) != 0 {
		t.Fatalf("SendToScope to an empty scope returned %d ids, want 0", len(ids))
	}
}

// ── the guaranteed fan-out, end to end ───────────────────────────────────

// TestBroadcastReachesEveryMember drives three navis over real loopback
// libp2p: alpha broadcasts to team/alpha, and BOTH members (beta and gamma)
// receive it as a thought attributed to alpha — one send per member, each with
// its own envelope id, on the PAIRWISE channel.
func TestBroadcastReachesEveryMember(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	mesh := buildSimpleMesh(t, relayAddr, nil, teamAlphaMesh())
	alpha, beta, gamma := mesh["alpha"], mesh["beta"], mesh["gamma"]

	for _, side := range []*peerTestNavi{alpha, beta, gamma} {
		cancel, done := startServing(t, side.n)
		defer stopServing(t, cancel, done)
	}
	la := waitLink(t, alpha.n)
	waitLink(t, beta.n)
	waitLink(t, gamma.n)
	// Presence teaches alpha each member's agreement key and PeerID — what a
	// pairwise send seals to and dials.
	waitPresence(t, la, "team/alpha", beta.ref)
	waitPresence(t, la, "team/alpha", gamma.ref)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ids, err := la.SendToScope(ctx, "team/alpha", "hello group", "")
	if err != nil {
		t.Fatalf("SendToScope: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("SendToScope created %d envelopes, want 2 (one per member)", len(ids))
	}
	// Roster order is the declaration order: beta, then gamma.
	for i, want := range []*peerTestNavi{beta, gamma} {
		got := waitThought(t, want.n, "peer-alpha-"+ids[i])
		if got.Prompt != "hello group" {
			t.Errorf("member %d got prompt %q, want the broadcast body", i, got.Prompt)
		}
		if got.Origin != alpha.ref {
			t.Errorf("member %d thought attributed to %s, want %s", i, got.Origin, alpha.ref)
		}
		if got.OriginInfo.Channel != "peer" {
			t.Errorf("member %d channel %q, want peer (the fan-out is the PAIRWISE path, not the topic channel)", i, got.OriginInfo.Channel)
		}
	}
}

// TestBroadcastFanOutSurvivesRestart is the durability claim: a broadcast to
// members that are OFFLINE right now is staged PER RECIPIENT in the durable
// outbox (two distinct messages, not one coalesced entry), a restart reloads
// both, and each member receives its own message when it returns. This is what
// separates the guaranteed path from a best-effort publish.
func TestBroadcastFanOutSurvivesRestart(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	backend := inmem.New()
	nodes := teamAlphaMesh()
	ids := meshIdentities(t, nodes)
	// One stable key file per navi, reused across every restart below.
	keyPaths := map[string]string{}
	for _, nd := range nodes {
		keyPaths[nd.name] = filepath.Join(t.TempDir(), nd.name+".pem")
	}
	build := func(name string) *peerTestNavi {
		return buildMesh(t, relayAddr, backend, nodes, ids, keyPaths)[name]
	}

	alpha := build("alpha")
	cancelA, doneA := startServing(t, alpha.n)
	waitLink(t, alpha.n)

	// Each member publishes presence once (so alpha learns its key and
	// PeerID) and then goes offline.
	for _, name := range []string{"beta", "gamma"} {
		member := build(name)
		cancel, done := startServing(t, member.n)
		waitLink(t, member.n)
		waitPresence(t, member.n.peerLink, "team/alpha", alpha.ref)
		stopServing(t, cancel, done)
	}
	waitPresence(t, alpha.n.peerLink, "team/alpha", ids["beta"].Ref())
	waitPresence(t, alpha.n.peerLink, "team/alpha", ids["gamma"].Ref())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	idsSent, err := alpha.n.peerLink.SendToScope(ctx, "team/alpha", "hold this", "")
	if err != nil {
		t.Fatalf("SendToScope with both members offline: %v (an unreachable member is staged, not a hard failure)", err)
	}
	if len(idsSent) != 2 {
		t.Fatalf("SendToScope created %d envelopes, want 2", len(idsSent))
	}
	// PER RECIPIENT: two distinct messages under two keys. One key for the
	// whole broadcast would leave one member's mail behind (ADR 0046 d7).
	recs := durableOutbox(t, alpha.n, alpha.id.Ref())
	if len(recs) != 2 {
		t.Fatalf("durable outbox holds %d messages, want 2 (one per member — a broadcast must not coalesce)", len(recs))
	}
	if got := pendingOutbox(alpha.n.peerLink); got != 2 {
		t.Fatalf("in-memory outbox holds %d messages, want 2", got)
	}

	// Restart alpha: the in-memory queue is discarded, the durable one is not.
	stopServing(t, cancelA, doneA)

	alpha2 := build("alpha")
	cancelA2, doneA2 := startServing(t, alpha2.n)
	defer stopServing(t, cancelA2, doneA2)
	waitLink(t, alpha2.n)

	if got := pendingOutbox(alpha2.n.peerLink); got != 2 {
		t.Fatalf("after restart the outbox holds %d messages, want 2 (the broadcast was not reloaded)", got)
	}
	alpha2.n.peerLink.mu.Lock()
	restored := map[string]bool{}
	for _, e := range alpha2.n.peerLink.outbox {
		restored[e.ID] = true
	}
	alpha2.n.peerLink.mu.Unlock()
	if !restored[idsSent[0]] || !restored[idsSent[1]] {
		t.Fatalf("restored ids = %v, want both %s and %s (a resend must reuse the envelope id)", restored, idsSent[0], idsSent[1])
	}

	// The members return; the reloaded messages are re-sent, each to its own
	// recipient.
	members := map[string]*peerTestNavi{}
	for _, name := range []string{"beta", "gamma"} {
		member := build(name)
		cancel, done := startServing(t, member.n)
		defer stopServing(t, cancel, done)
		waitLink(t, member.n)
		members[name] = member
	}
	waitPresence(t, alpha2.n.peerLink, "team/alpha", ids["beta"].Ref())
	waitPresence(t, alpha2.n.peerLink, "team/alpha", ids["gamma"].Ref())

	alpha2.n.peerLink.drainOutbox(context.Background())
	for i, name := range []string{"beta", "gamma"} {
		got := waitThought(t, members[name].n, "peer-alpha-"+idsSent[i])
		if got.Prompt != "hold this" {
			t.Fatalf("%s got prompt %q, want the broadcast body", name, got.Prompt)
		}
	}
}

// ── the best-effort path ─────────────────────────────────────────────────

// TestBroadcastBestEffortPublishDelivers: Publish is the thin wrapper over the
// topic channel, and it still delivers — a subscriber receives the message as
// a thought with Channel "topic", attributed to the publisher.
func TestBroadcastBestEffortPublishDelivers(t *testing.T) {
	clearProviderEnv(t)
	keyRef := groupKeyEnv(t, "NAVI_TOPIC_KEY")
	const topic = "team/alpha/notices"
	relayAddr := startRelay(t)
	alpha, beta := buildTopicPair(t, relayAddr, topic, keyRef)

	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	la := waitLink(t, alpha.n)
	lb := waitLink(t, beta.n)
	waitPresence(t, la, "team/alpha", beta.ref)
	waitPresence(t, lb, "team/alpha", alpha.ref)
	connectHosts(t, la.h, lb.h)
	waitTopicPeer(t, la, topic, lb.h.ID())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envID, err := la.Publish(ctx, topic, "best effort hello", "")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	got := waitThought(t, beta.n, "peer-alpha-"+envID)
	if got.OriginInfo.Channel != "topic" {
		t.Fatalf("channel %q, want topic (the best-effort path is the topic channel)", got.OriginInfo.Channel)
	}
	if got.Metadata["topic"] != topic {
		t.Fatalf("metadata topic %q, want %q", got.Metadata["topic"], topic)
	}
	// The best-effort path refuses a topic the navi did not declare.
	if _, err := la.Publish(ctx, "team/beta/notices", "x", ""); err == nil {
		t.Fatal("publishing on an undeclared topic must be refused")
	}
}

// ── the tool ─────────────────────────────────────────────────────────────

// TestBroadcastToolShapeAndGate: navi_broadcast is a namespaced, provenance-
// stamped egress tool (ADR 0020) that refuses before the peer link serves
// (ErrNotStarted), and once serving its DEFAULT is the guaranteed fan-out —
// the members receive it, and the tool says so.
func TestBroadcastToolShapeAndGate(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	mesh := buildSimpleMesh(t, relayAddr, nil, []meshNode{
		{name: "alpha", scopes: []string{"team/alpha"}},
		{name: "beta", scopes: []string{"team/alpha"}},
	})
	alpha, beta := mesh["alpha"], mesh["beta"]

	broadcast, err := alpha.n.PeerBroadcastTool()
	if err != nil {
		t.Fatalf("PeerBroadcastTool: %v", err)
	}
	if broadcast.Def.Name != "navi_broadcast" {
		t.Fatalf("tool name = %q, want navi_broadcast", broadcast.Def.Name)
	}
	if broadcast.Def.Namespace() == broadcast.Def.Name {
		t.Fatal("navi_broadcast lost its namespace (SendTool requires namespace_action)")
	}
	if broadcast.Def.SourceInfo.Origin.String() == "" {
		t.Fatal("the egress tool carries no provenance")
	}

	// Before the link serves: the lifecycle gate.
	if _, err := broadcast.Handler(context.Background(), map[string]any{
		"scope": "team/alpha", "message": "hi",
	}); !errors.Is(err, connector.ErrNotStarted) {
		t.Fatalf("call before Start = %v, want ErrNotStarted", err)
	}

	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)
	waitLink(t, alpha.n)
	waitLink(t, beta.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)

	// No `guaranteed` argument: the DEFAULT must be the ack-gated fan-out, so
	// the member receives it on the pairwise channel.
	out, err := broadcast.Handler(context.Background(), map[string]any{
		"scope": "team/alpha", "message": "via the tool",
	})
	if err != nil {
		t.Fatalf("broadcast through the tool: %v", err)
	}
	if !strings.Contains(out, "scope team/alpha") {
		t.Fatalf("tool output %q does not name the scope it sent to", out)
	}
	envID := envelopeIDFromToolOutput(t, out)
	got := waitThought(t, beta.n, "peer-alpha-"+envID)
	if got.OriginInfo.Channel != "peer" {
		t.Fatalf("channel %q, want peer (the default must be the guaranteed fan-out, not a lossy publish)", got.OriginInfo.Channel)
	}
	if got.Prompt != "via the tool" {
		t.Fatalf("prompt %q, want the message", got.Prompt)
	}

	// An explicit guaranteed=false with no topic is refused, not guessed.
	if _, err := broadcast.Handler(context.Background(), map[string]any{
		"message": "no topic", "guaranteed": false,
	}); err == nil {
		t.Fatal("guaranteed=false with no topic must be refused")
	}
}

// envelopeIDFromToolOutput pulls the first envelope id out of the tool's
// human-readable summary ("sent 1 message(s) to scope team/alpha: <id>").
func envelopeIDFromToolOutput(t *testing.T, out string) string {
	t.Helper()
	_, ids, ok := strings.Cut(out, ": ")
	if !ok {
		t.Fatalf("tool output %q has no envelope id", out)
	}
	id := strings.TrimSpace(strings.Split(ids, ",")[0])
	if id == "" {
		t.Fatalf("tool output %q has an empty envelope id", out)
	}
	return id
}
