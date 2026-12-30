package navi

import (
	"context"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file gates the LIVE `peer_state` object type (NAVI-594, ADR 0031
// decisions 2, 5, 8, 9; ADR 0042 decision 5). Where navi/peer_test.go gates
// the declared ROSTER, this gates the runtime aggregate: the type is exposed
// read-only when a peer transport is declared and absent when none is, its
// descriptor pins the field kinds (a TIME kind on last_seen), it projects the
// transport's real learned state, and an empty peer set is an empty list
// rather than an error.

// peerStateNavi builds a navi with a declared roster (a peer transport) and a
// permissive test operator, so the type is exposed and reads are authorized.
func peerStateNavi(t *testing.T, opts ...Option) *Navi {
	t.Helper()
	base := []Option{
		WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")),
	}
	n := New("peer-state", append(base, opts...)...)
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return n
}

// TestPeerStateTypeIsExposedReadOnly pins the headline: the live peer state is
// on the object surface as a read-only type — every field ReadOnly and no
// actions — when a peer transport is declared.
func TestPeerStateTypeIsExposedReadOnly(t *testing.T) {
	peer, err := NewPeer(principal.MustParse("navi:bastilli"), WithScopes("team/alpha"))
	if err != nil {
		t.Fatal(err)
	}
	n := peerStateNavi(t, WithPeers(peer))

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	var found *object.Type
	for i := range types {
		if types[i].Name == TypePeerState {
			found = &types[i]
		}
	}
	if found == nil {
		t.Fatal("the peer_state type is not exposed on the surface")
	}
	if len(found.Actions) != 0 {
		t.Error("peer_state must declare no actions — it is live read-only state")
	}
	for _, f := range found.Fields {
		if !f.ReadOnly {
			t.Errorf("field %q is not ReadOnly", f.Name)
		}
	}
}

// TestPeerStateTypeIsAbsentWithoutAPeerTransport pins the fail-closed
// direction: a navi that declares no roster, relays, or host exposes no
// peer_state type — adding a peer network to a navi that declared none is
// exactly what ADR 0031 decision 3 forbids.
func TestPeerStateTypeIsAbsentWithoutAPeerTransport(t *testing.T) {
	n := peerStateNavi(t)
	if _, _, err := n.objects.List(TypePeerState, object.Query{}); err == nil {
		t.Fatal("a navi with no peer transport must not expose the peer_state type")
	}
}

// TestPeerStateDescriptorPinsFieldKinds pins the descriptor shape: last_seen
// and last_message_at are TIME kinds (so a portal ticks the age), the link
// field is an enum with exactly the three declared states, and the identity
// field is ref.
func TestPeerStateDescriptorPinsFieldKinds(t *testing.T) {
	peer, err := NewPeer(principal.MustParse("navi:bastilli"))
	if err != nil {
		t.Fatal(err)
	}
	n := peerStateNavi(t, WithPeers(peer))

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	var ty *object.Type
	for i := range types {
		if types[i].Name == TypePeerState {
			ty = &types[i]
		}
	}
	if ty == nil {
		t.Fatal("peer_state is not exposed")
	}
	if ty.ID != "ref" {
		t.Errorf("identity field = %q, want ref", ty.ID)
	}
	for name, want := range map[string]object.Kind{
		"last_seen":       object.KindTime,
		"last_message_at": object.KindTime,
		"peer_id":         object.KindString,
		"tier":            object.KindInt,
		"link":            object.KindEnum,
	} {
		f, ok := ty.Field(name)
		if !ok {
			t.Errorf("field %q is not declared", name)
			continue
		}
		if f.Kind != want {
			t.Errorf("field %q kind = %q, want %q", name, f.Kind, want)
		}
	}
	link, _ := ty.Field("link")
	want := map[string]bool{peerLinkConnected: true, peerLinkRelayed: true, peerLinkOffline: true}
	if len(link.Enum) != len(want) {
		t.Fatalf("link enum = %v, want exactly the three declared states", link.Enum)
	}
	for _, v := range link.Enum {
		if !want[v] {
			t.Errorf("unexpected link enum value %q", v)
		}
	}
}

// TestPeerStateRendersARosterPeerAsOffline pins the projection of a declared
// peer the transport has not learned: it renders its ref, name and tier, and
// its link is known-but-offline with zero times — never a fabricated
// connection.
func TestPeerStateRendersARosterPeerAsOffline(t *testing.T) {
	peer, err := NewPeer(principal.MustParse("navi:bastilli"),
		WithScopes("team/alpha"), WithPeerTier(1))
	if err != nil {
		t.Fatal(err)
	}
	n := peerStateNavi(t, WithPeers(peer))

	objs, _, err := n.objects.List(TypePeerState, object.Query{})
	if err != nil {
		t.Fatalf("List(peer_state): %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("peer_state rows = %d, want 1", len(objs))
	}
	got := objs[0]
	if got.ID != "navi:bastilli" {
		t.Fatalf("row id = %q, want the ref", got.ID)
	}
	if got.Fields["name"] != "bastilli" {
		t.Errorf("name = %v, want bastilli", got.Fields["name"])
	}
	if got.Fields["tier"] != 1 {
		t.Errorf("tier = %v, want the declared tier 1", got.Fields["tier"])
	}
	if got.Fields["link"] != peerLinkOffline {
		t.Errorf("link = %v, want %q with no transport", got.Fields["link"], peerLinkOffline)
	}
	if seen, ok := got.Fields["last_seen"].(time.Time); !ok || !seen.IsZero() {
		t.Errorf("last_seen = %v, want the zero time (never heard from)", got.Fields["last_seen"])
	}
	if msg, ok := got.Fields["last_message_at"].(time.Time); !ok || !msg.IsZero() {
		t.Errorf("last_message_at = %v, want the zero time", got.Fields["last_message_at"])
	}
}

// TestPeerStateWithTierRefusesAnUnknownTier pins ADR 0031 decision 5: only the
// leaf (0) and relay (1) tiers exist, so anything else is refused at
// declaration rather than tolerated.
func TestPeerStateWithTierRefusesAnUnknownTier(t *testing.T) {
	if _, err := NewPeer(principal.MustParse("navi:x"), WithPeerTier(2)); err == nil {
		t.Fatal("tier 2 must be refused (ADR 0031 decision 5 declares only 0 and 1)")
	}
	for _, ok := range []int{0, 1} {
		if _, err := NewPeer(principal.MustParse("navi:x"), WithPeerTier(ok)); err != nil {
			t.Errorf("tier %d must be accepted: %v", ok, err)
		}
	}
}

// TestPeerStateEmptySetIsAnEmptyList pins the empty case: a navi that declares
// a peer TRANSPORT but has learned no peer returns an empty list and no error
// — never ErrNotFound, which is only for Get of an unknown id.
func TestPeerStateEmptySetIsAnEmptyList(t *testing.T) {
	n := peerStateNavi(t, WithPeerRelays("/ip4/127.0.0.1/tcp/4001/p2p/12D3KooWNotARealPeerID"))

	objs, next, err := n.objects.List(TypePeerState, object.Query{})
	if err != nil {
		t.Fatalf("List(peer_state) on an empty set: %v", err)
	}
	if len(objs) != 0 || next != "" {
		t.Fatalf("empty set = %d objects, next %q; want none and no cursor", len(objs), next)
	}
	if _, err := n.objects.Get(TypePeerState, "navi:nobody"); err == nil {
		t.Fatal("Get of an unknown ref must be not-found")
	}
}

// TestPeerStateProjectsRealTransportState drives the type end to end through
// the existing peer-link helpers: two navis over a real relay, presence
// learned, a message exchanged — and the peer_state row for the other navi
// carries the REAL learned PeerID, the principal key the trust store pins, a
// non-zero last_seen, and a link state derived from the running host rather
// than a fabricated map.
func TestPeerStateProjectsRealTransportState(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)
	waitLink(t, beta.n)
	waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)

	// A real message: alpha sends to beta, so alpha's last_message_at for beta
	// is stamped and beta learns alpha (a thought is inbound activity).
	if _, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "hello beta", ""); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Read the peer_state surface on alpha. Alpha declares no roster here, so
	// the row for beta is a LEARNED peer — exactly the discovery case ADR 0042
	// decision 5 says grants nothing but is honest to show.
	objs, _, err := alpha.n.objects.List(TypePeerState, object.Query{})
	if err != nil {
		t.Fatalf("List(peer_state): %v", err)
	}
	var row object.Object
	for _, o := range objs {
		if o.ID == beta.ref.String() {
			row = o
		}
	}
	if row.ID == "" {
		t.Fatalf("no peer_state row for %s (rows: %v)", beta.ref, objs)
	}
	if row.Fields["peer_id"] == "" {
		t.Errorf("peer_id is empty, want beta's learned PeerID: %v", row.Fields)
	}
	if got := row.Fields["peer_id"]; got != beta.id.PeerID() {
		t.Errorf("peer_id = %v, want beta's real PeerID %s", got, beta.id.PeerID())
	}
	if row.Fields["principal"] == "" {
		t.Errorf("principal is empty, want the pinned Ed25519 key: %v", row.Fields)
	}
	seen, _ := row.Fields["last_seen"].(time.Time)
	if seen.IsZero() {
		t.Errorf("last_seen is zero, want the time presence was learned")
	}
	if msg, _ := row.Fields["last_message_at"].(time.Time); msg.IsZero() {
		t.Errorf("last_message_at is zero, want the time of the send")
	}
	// The row carries nothing secret: no X25519 agreement key, no private
	// material. The fields are exactly the declared set.
	for _, leaked := range []string{"xkey", "private", "agreement_key"} {
		if _, present := row.Fields[leaked]; present {
			t.Errorf("secret field %q leaked into the row", leaked)
		}
	}
	if got := row.Fields["link"]; got != peerLinkConnected && got != peerLinkRelayed && got != peerLinkOffline {
		t.Errorf("link = %v, want one of the three declared states", got)
	}
}

// TestPeerStateGetByRef pins Get: the row is addressable by the peer's
// reference, and an unknown reference is ErrNotFound.
func TestPeerStateGetByRef(t *testing.T) {
	peer, err := NewPeer(principal.MustParse("navi:bastilli"))
	if err != nil {
		t.Fatal(err)
	}
	n := peerStateNavi(t, WithPeers(peer))

	got, err := n.objects.Get(TypePeerState, "navi:bastilli")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != "navi:bastilli" || got.Fields["name"] != "bastilli" {
		t.Fatalf("Get = %+v, want the bastilli row", got)
	}
}

// TestPeerStatePeerIDPathIsWrittenOnLearn is a small white-box guard: the
// link's PeerStates snapshot is populated by learn() and by an inbound
// message, so the object surface has a real source rather than an empty map.
func TestPeerStatePeerIDPathIsWrittenOnLearn(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)

	states := alpha.n.peerLink.PeerStates()
	st, ok := states[beta.ref.String()]
	if !ok {
		t.Fatalf("PeerStates has no entry for %s: %v", beta.ref, states)
	}
	if st.PeerID == "" || st.Seen.IsZero() {
		t.Fatalf("learned state = %+v, want a PeerID and a seen time", st)
	}
}
