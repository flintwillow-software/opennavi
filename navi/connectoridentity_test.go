package navi

import (
	"context"
	"errors"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
)

// ── the navi's connector author-identity seam (NAVI-939, ADR 0068 dec. 3) ──
//
// These tests gate the navi's HALF of the seam: the composition root hands a
// connector a resolver that answers the evidence it presents from the navi's
// own trust directory, and hands it NOTHING when no declared source can answer
// a link — which is what keeps CheckRequireKnownAuthor's composition-time
// refusal honest (ADR 0068 decision 4).

// TestConnectorIdentityResolverAnswersALink: a navi whose trust store declares
// a link hands the connector a resolver that answers it, so a resolved author
// can actually fire in production (the gap stage 2 left open).
func TestConnectorIdentityResolverAnswersALink(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
`)
	n := New("resolver-nav", WithTrustSource(store))
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	r := n.connectorIdentityResolver()
	if r == nil {
		t.Fatal("a navi with a link source composed no resolver")
	}

	ref, linked, err := r.ResolveIdentity(context.Background(), connector.ExternalIdentity{
		Provider: "discord", Subject: "123456789012345678", Display: "alice",
	})
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}
	if !linked {
		t.Fatal("a declared link did not resolve")
	}
	if ref != principal.MustParse("user:alice") {
		t.Fatalf("resolved %s, want user:alice", ref)
	}

	// The decision is audited where the link was resolved (ADR 0021 decision
	// 12): TrustSources.ResolveExternal writes it, so the seam must not write a
	// second one.
	if l := n.trust.Ledger(); l == nil || l.Len() == 0 {
		t.Fatal("a resolved link wrote no trust-ledger entry")
	}
}

// TestConnectorIdentityResolverMissesWithoutALink: an account no link declares
// is a MISS (linked=false, no error) rather than a failure, so the caller
// falls back to the declared service principal (ADR 0068 decision 6).
func TestConnectorIdentityResolverMissesWithoutALink(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
`)
	n := New("resolver-nav", WithTrustSource(store))
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	r := n.connectorIdentityResolver()

	ref, linked, err := r.ResolveIdentity(context.Background(), connector.ExternalIdentity{
		Provider: "discord", Subject: "999", Display: "stranger",
	})
	if err != nil {
		t.Fatalf("an unlinked account must be a miss, not a failure: %v", err)
	}
	if linked {
		t.Fatalf("an undeclared account resolved %s, want a miss", ref)
	}
	if !ref.IsZero() {
		t.Fatalf("a miss returned %s, want the zero ref", ref)
	}
}

// TestConnectorIdentityResolverFailsClosedOnAReadError: a trust store that
// cannot be read fails CLOSED. The navi's TrustSources.ResolveExternal already
// shapes a source read failure as an ErrUnknownPrincipal refusal that NAMES
// the cause (ADR 0068 decision 6, ADR 0021 decision 12), so the seam reports a
// MISS — the caller falls back or drops, and never guesses a principal — and
// the refusal is ledgered where the link was resolved.
func TestConnectorIdentityResolverFailsClosedOnAReadError(t *testing.T) {
	n := New("failing-nav", WithTrustSource(failingLinkSource{err: errors.New("store unreadable")}))
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	r := n.connectorIdentityResolver()
	if r == nil {
		t.Fatal("a navi with a link-capable source composed no resolver")
	}
	ref, linked, err := r.ResolveIdentity(context.Background(), connector.ExternalIdentity{
		Provider: "discord", Subject: "1",
	})
	if err != nil {
		t.Fatalf("an unreadable directory must fail closed as a miss, got %v", err)
	}
	if linked || !ref.IsZero() {
		t.Fatalf("a failed resolution produced %s (linked=%v), want the zero ref", ref, linked)
	}
	// The refusal is audited with its cause, never swallowed.
	ev := n.trust.Ledger().Events()
	if len(ev) == 0 {
		t.Fatal("a refused resolution wrote no trust-ledger entry")
	}
	last := ev[len(ev)-1]
	if last.Kind != TrustRefused || last.Scheme != TrustSchemeLink {
		t.Fatalf("ledger event = %+v, want a link refusal", last)
	}
}

// TestConnectorIdentityResolverIsNilWithoutALinkSource: a navi whose sources
// cannot answer a link — inline principals, or no source at all — composes NO
// resolver, so Deps.Identity is nil and CheckRequireKnownAuthor refuses a
// RequireKnownAuthor subscription rather than silently swallowing its inbound
// path (ADR 0068 decision 4).
func TestConnectorIdentityResolverIsNilWithoutALinkSource(t *testing.T) {
	// No trust source at all.
	none := New("no-trust", WithPlanCloseCheck(false))
	if err := none.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if r := none.connectorIdentityResolver(); r != nil {
		t.Fatal("a navi with no trust source composed a resolver")
	}

	// A source that resolves REFERENCES only (inline principals) cannot answer
	// a link, so it must not be handed one.
	alice, err := NewPrincipal(principal.MustParse("user:alice"))
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	inline, err := NewPrincipals(alice)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	refsOnly := New("refs-only", WithPlanCloseCheck(false), WithTrustSource(inline))
	if err := refsOnly.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if r := refsOnly.connectorIdentityResolver(); r != nil {
		t.Fatal("a reference-only trust source composed a link resolver")
	}
}
