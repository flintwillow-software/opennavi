package navi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// This file pins the navi half of relay discovery (NAVI-752; ADR 0042
// decisions 1-2). Two claims are load-bearing and are falsified against REAL
// objects rather than restated:
//
//   - the assertion the navi broadcasts CARRIES its advertised permissions,
//     and the signature BINDS them (a tampered permission list fails
//     verification against the pinned key); and
//   - a navi re-pushes its assertion when what it advertises changes (ADR 0042
//     decision 1: "a navi whose policy changes pushes an update"), so the
//     relay's answer follows the policy rather than going stale until the TTL.

// ── assertion construction and signing ──────────────────────────────────

// assertionPeerID derives the libp2p PeerID an identity's key yields, so a
// test assertion claims the PeerID a verifier will derive from the PINNED key
// (the identity binding ADR 0031 decision 2 checks).
func assertionPeerID(t *testing.T, id *Identity) peer.ID {
	t.Helper()
	pub, err := libp2pcrypto.UnmarshalEd25519PublicKey(id.PublicKey())
	if err != nil {
		t.Fatalf("unmarshal public key: %v", err)
	}
	pid, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatalf("derive PeerID: %v", err)
	}
	return pid
}

// pinnedResolver returns a resolve function that pins exactly the identities
// given, keyed by reference — the querier's OWN trust store, which is what a
// verification consults (ADR 0042 decision 2).
func pinnedResolver(t *testing.T, ids ...*Identity) func(principal.Ref) (*Principal, error) {
	t.Helper()
	byRef := map[string]*Principal{}
	for _, id := range ids {
		key, err := NewEd25519Key(id.Ref().Name()+"-key", id.PublicKey())
		if err != nil {
			t.Fatalf("pin key: %v", err)
		}
		p, err := NewPrincipal(id.Ref(), key)
		if err != nil {
			t.Fatalf("pin principal: %v", err)
		}
		byRef[id.Ref().String()] = p
	}
	return func(ref principal.Ref) (*Principal, error) {
		if p, ok := byRef[ref.String()]; ok {
			return p, nil
		}
		return nil, ErrUnknownPrincipal
	}
}

// TestPresenceAssertionCarriesAdvertisedPermissions: an assertion built with a
// permission list verifies against the pinned key AND reports that list back —
// the advertised permissions ride INSIDE the signed payload (ADR 0042
// decision 2), so a verified assertion binds them.
func TestPresenceAssertionCarriesAdvertisedPermissions(t *testing.T) {
	id := peerIdentity(t, "advertiser")
	now := time.Now()
	perms := []string{"call:todo_read", "pub:team/alpha/notices"}

	blob, err := NewPresenceAssertion(id, assertionPeerID(t, id),
		[]string{"/ip4/127.0.0.1/tcp/4001"}, []string{"team/alpha"},
		time.Hour, now, WithAssertionPermissions(perms...))
	if err != nil {
		t.Fatalf("build assertion: %v", err)
	}

	got, err := VerifyPresenceAssertion(blob, now, pinnedResolver(t, id))
	if err != nil {
		t.Fatalf("the assertion must verify against the pinned key: %v", err)
	}
	if len(got.Permissions) != len(perms) {
		t.Fatalf("verified assertion carries %v, want %v", got.Permissions, perms)
	}
	for i, want := range perms {
		if got.Permissions[i] != want {
			t.Errorf("permission %d = %q, want %q", i, got.Permissions[i], want)
		}
	}
}

// TestPresenceAssertionWithoutOptionsAdvertisesNothing: the variadic option is
// additive — an assertion built the way NAVI-412 built it still verifies and
// advertises no permissions, so no caller written before NAVI-752 changes
// meaning.
func TestPresenceAssertionWithoutOptionsAdvertisesNothing(t *testing.T) {
	id := peerIdentity(t, "plain")
	now := time.Now()
	blob, err := NewPresenceAssertion(id, assertionPeerID(t, id), nil, []string{"fleet"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build assertion: %v", err)
	}
	got, err := VerifyPresenceAssertion(blob, now, pinnedResolver(t, id))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if len(got.Permissions) != 0 {
		t.Fatalf("an optionless assertion advertises %v, want nothing", got.Permissions)
	}
}

// TestPresenceAssertionSignatureBindsPermissions: the advertised list is part
// of the SIGNED payload, so an assertion whose permissions were edited after
// signing is refused — the relay stores and forwards an opaque blob it must
// not be able to usefully edit (ADR 0042 decision 2).
func TestPresenceAssertionSignatureBindsPermissions(t *testing.T) {
	id := peerIdentity(t, "tamper")
	now := time.Now()
	blob, err := NewPresenceAssertion(id, assertionPeerID(t, id), nil, []string{"fleet"},
		time.Hour, now, WithAssertionPermissions("call:todo_read"))
	if err != nil {
		t.Fatalf("build assertion: %v", err)
	}

	// Rewrite the permission list the way a lying relay would, leaving the
	// signature untouched.
	var wire map[string]any
	if err := json.Unmarshal(blob, &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	a := wire["a"].(map[string]any)
	a["permissions"] = []any{"call:shell_exec"}
	tampered, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}

	if _, err := VerifyPresenceAssertion(tampered, now, pinnedResolver(t, id)); err == nil {
		t.Fatal("an assertion whose permissions were edited after signing must be refused")
	}
}

// TestPresenceAssertionPermissionsAreCanonical: two assertions built from the
// same facts encode identically, so the link's change detection compares like
// with like (and a signature over the same payload verifies).
func TestPresenceAssertionPermissionsAreCanonical(t *testing.T) {
	id := peerIdentity(t, "canon")
	now := time.Unix(1700000000, 0).UTC()
	build := func() []byte {
		blob, err := NewPresenceAssertion(id, assertionPeerID(t, id), []string{"/ip4/127.0.0.1/tcp/4001"},
			[]string{"team/alpha"}, time.Hour, now, WithAssertionPermissions("call:a", "call:b"))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		return blob
	}
	if string(build()) != string(build()) {
		t.Fatal("the same facts must encode to the same bytes")
	}
}

// ── the advertised set ──────────────────────────────────────────────────

// TestAdvertisedCapabilitiesFollowsDeclarations: the advertised set is the
// navi's own declared vocabulary — its tools, its topics, and the peers it may
// send to — sorted and deduplicated, and never a capability it did not
// declare (ADR 0042 decision 2 read with decision 6: the relay holds a label).
func TestAdvertisedCapabilitiesFollowsDeclarations(t *testing.T) {
	peer1, err := NewPeer(principal.MustParse("navi:code"))
	if err != nil {
		t.Fatal(err)
	}
	n := New("advertiser",
		WithPeerScopes("team/alpha"),
		WithPeers(peer1),
		WithTopics("team/alpha/notices"),
		WithGroupKey("team/alpha/notices", "GROUP_KEY_REF"),
	)
	if err := n.Tools.Add(policyTestTool("todo_read")); err != nil {
		t.Fatal(err)
	}
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}

	got := n.advertisedCapabilities()
	want := []string{
		"call:todo_read",
		"pub:team/alpha/notices",
		"send:navi:code",
		"sub:team/alpha/notices",
	}
	if len(got) != len(want) {
		t.Fatalf("advertised %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("advertised[%d] = %q, want %q (sorted)", i, got[i], want[i])
		}
	}
	// Nothing outside the declared surface is advertised.
	for _, cap := range got {
		if _, err := parseCapability(cap); err != nil {
			t.Errorf("advertised capability %q does not parse: %v", cap, err)
		}
	}
}

// TestAdvertisedCapabilitiesNarrowedByThePolicyDocument: with a runtime policy
// document declared, what the navi advertises is the DECLARED surface narrowed
// by the document (ADR 0060 decision 2 read with ADR 0042's consequence that a
// revocation lands at the next assertion) — and a document that grants nothing
// leaves the permission list empty while the navi is still listed to the scope
// it declares.
func TestAdvertisedCapabilitiesNarrowedByThePolicyDocument(t *testing.T) {
	peer1, err := NewPeer(principal.MustParse("navi:code"))
	if err != nil {
		t.Fatal(err)
	}
	store := newMutablePolicyStore(`
statements:
  - effect: allow
    principals: ["navi:advertiser"]
    actions: ["call"]
    resources: ["navi/advertiser/tools/todo_read"]
`)
	n := New("advertiser",
		WithPeerScopes("team/alpha"),
		WithPeers(peer1),
		WithPolicyStore(store),
	)
	if err := n.Tools.Add(policyTestTool("todo_read")); err != nil {
		t.Fatal(err)
	}
	if err := n.Tools.Add(policyTestTool("shell_exec")); err != nil {
		t.Fatal(err)
	}
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}

	got := n.advertisedCapabilities()
	if len(got) != 1 || got[0] != "call:todo_read" {
		t.Fatalf("advertised %v, want only call:todo_read (the document's grant)", got)
	}

	// A revocation empties the advertised list: the assertion is re-derived
	// from the document, not captured.
	store.set("")
	got = n.advertisedCapabilities()
	if len(got) != 0 {
		t.Fatalf("after the revocation advertised %v, want nothing", got)
	}
}

// TestAdvertisedCapabilitiesTruncateHonestly: a surface larger than the
// ceiling is truncated with an explicit marker rather than silently cut, so a
// reader never takes a partial list for a complete one (and the assertion stays
// inside the relay's size bound).
func TestAdvertisedCapabilitiesTruncateHonestly(t *testing.T) {
	n := New("big")
	for i := 0; i < presencePermissionCeiling+10; i++ {
		name := "tool_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if err := n.Tools.Add(policyTestTool(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	got := n.advertisedCapabilities()
	if len(got) != presencePermissionCeiling+1 {
		t.Fatalf("advertised %d entries, want %d + the marker", len(got), presencePermissionCeiling)
	}
	if got[len(got)-1] != presencePermissionMore {
		t.Fatalf("the last entry = %q, want the honesty marker %q", got[len(got)-1], presencePermissionMore)
	}
}

// ── broadcast on connect and on change ──────────────────────────────────

// TestPresenceBroadcastCarriesPermissionsToTheRelay: a served navi's pushed
// assertion is answered back by the relay with the permissions it advertised,
// verified by the OTHER navi against its own pin — the end-to-end claim that
// the broadcast is the channel (nothing wrote a peers file) and that a querier
// sees the advertised hint.
func TestPresenceBroadcastCarriesPermissionsToTheRelay(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	la := waitLink(t, alpha.n)
	waitLink(t, beta.n)
	_ = la

	a := waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)
	if len(a.Permissions) == 0 {
		t.Fatal("the assertion the relay answered carries no advertised permissions")
	}
	// Alpha declared navi:beta as a peer, so its advertised set must name it.
	found := false
	for _, cap := range a.Permissions {
		if cap == "send:"+beta.ref.String() {
			found = true
		}
	}
	if !found {
		t.Fatalf("alpha's advertised permissions %v do not name the peer it declared", a.Permissions)
	}
}

// TestRepublishPresencePushesAgain: an explicit republish re-pushes the
// assertion (ADR 0042 decision 1's update half), so the relay's answer is
// refreshed rather than waiting out the TTL.
func TestRepublishPresencePushesAgain(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, _, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	la := waitLink(t, alpha.n)

	before := la.LastPublished()
	if before.IsZero() {
		t.Fatal("the link never published its presence")
	}
	time.Sleep(20 * time.Millisecond)

	if err := la.RepublishPresence(context.Background()); err != nil {
		t.Fatalf("republish: %v", err)
	}
	if after := la.LastPublished(); !after.After(before) {
		t.Fatalf("republish did not advance last-published (%s -> %s)", before, after)
	}
}

// TestRepublishPresenceWithoutRelaysIsANoOp: a navi that declared no relay
// broadcasts to nobody and says so by succeeding — reachability is unchanged
// (the fail-closed default, ADR 0031 decision 3), and a caller republishing
// after a policy change needs no special case.
func TestRepublishPresenceWithoutRelaysIsANoOp(t *testing.T) {
	l := &peerLink{assertTTL: time.Hour, now: time.Now}
	if err := l.RepublishPresence(context.Background()); err != nil {
		t.Fatalf("a relayless navi's republish must be a no-op, got %v", err)
	}
	var nilLink *peerLink
	if err := nilLink.RepublishPresence(context.Background()); err != nil {
		t.Fatalf("a nil link's republish must be a no-op, got %v", err)
	}
}

// TestSurfaceChangedDrivesTheRepublish: the change check the refresh loop uses
// answers TRUE when what the navi advertises differs from the last push and
// FALSE when it does not — so the loop re-pushes on a real change and stays
// quiet otherwise (ADR 0042 decision 1).
func TestSurfaceChangedDrivesTheRepublish(t *testing.T) {
	perms := []string{"call:a"}
	l := &peerLink{
		now:         time.Now,
		assertTTL:   time.Hour,
		permissions: func() []string { return append([]string(nil), perms...) },
	}
	// Nothing pushed yet: the advertised set differs from what the last push
	// (none) carried, so a push is owed. That is the honest reading — a link
	// whose first registration failed has not advertised anything, and the loop
	// retrying it is the behaviour we want.
	if !l.surfaceChanged() {
		t.Fatal("a link that has pushed nothing owes a push")
	}
	l.noteSurfacePublished()
	if l.surfaceChanged() {
		t.Fatal("the surface did not change; the loop must stay quiet")
	}
	perms = []string{"call:a", "call:b"}
	if !l.surfaceChanged() {
		t.Fatal("a changed advertised set must report a change")
	}
	l.noteSurfacePublished()
	if l.surfaceChanged() {
		t.Fatal("after the push the surface matches again")
	}
}

// TestPolicyRefreshLoopRepublishesOnAChange: the loop actually pushes when the
// advertised set changes — a real relay, a link whose permission source the
// test moves, and a last-published stamp that advances without any explicit
// republish call.
func TestPolicyRefreshLoopRepublishesOnAChange(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, _, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	l := waitLink(t, alpha.n)

	// Speed the loop up and give it a permission source the test controls, so
	// the tick that matters is one a test can wait for. The source is called
	// from the link's goroutine (the refresh loop) while this goroutine moves
	// it, so the set is guarded by its own mutex — the link's lock does not
	// cover the closure's state.
	var permsMu sync.Mutex
	perms := []string{"call:todo_read"}
	l.mu.Lock()
	l.permissions = func() []string {
		permsMu.Lock()
		defer permsMu.Unlock()
		return append([]string(nil), perms...)
	}
	l.policyRefresh = 10 * time.Millisecond
	l.surfacePublished = presenceFingerprint(perms)
	l.mu.Unlock()

	before := l.LastPublished()

	// The surface changes: the loop must notice and re-push.
	permsMu.Lock()
	perms = []string{"call:todo_read", "call:shell_exec"}
	permsMu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if l.LastPublished().After(before) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the policy refresh loop never re-pushed the changed assertion")
}

// TestPresenceAssertionComposedByTheLinkCarriesTheAdvertisedSet: the link's own
// composition (what the connect push, the TTL refresh, and the republish all
// use) attaches the live advertised set, so a push can never carry a stale or
// absent permission list by accident.
func TestPresenceAssertionComposedByTheLinkCarriesTheAdvertisedSet(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, _, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	l := waitLink(t, alpha.n)

	blob, err := l.presenceAssertion()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	got, err := VerifyPresenceAssertion(blob, time.Now(), pinnedResolver(t, alpha.id))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if len(got.Permissions) == 0 {
		t.Fatal("the link's composed assertion advertises nothing")
	}
	if got.Ref != alpha.id.Ref().String() {
		t.Fatalf("assertion names %s, want %s", got.Ref, alpha.id.Ref())
	}
}

// identityPEMPath is a convenience for a test that needs an on-disk identity.
func identityPEMPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name+".pem")
}
