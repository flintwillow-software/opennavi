package navi

import (
	"errors"
	"testing"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file pins the presence read gate (NAVI-954, ADR 0060 decision 7): the
// presence type is a read-only singleton with its own fields, its own path
// (`navi/<n>/presence`, capability `read:presence`), and — the point of the
// decision — visibility that is a GRANT rather than a hard-coded rule. Tests
// 3 and 4 are the isolation pair: `types/*` must not reach presence, and a
// presence grant must not reach types. Both are driven through a REAL navi
// and a REAL policy document, so a wiring mistake fails the test rather than
// hiding behind a correct engine.

// presenceTestNavi is a navi with a policy store, a declared peer (so the
// surface has scopes and topics), and a trust store naming user:alice and
// user:bob — the fixture the document-driven tests need.
func presenceTestNavi(t *testing.T, doc string) *Navi {
	t.Helper()
	return assemblePolicyTest(t, policyTestNavi(t, newMutablePolicyStore(doc)))
}

// ── 1. the type ─────────────────────────────────────────────────────────

// TestPresenceTypeIsReadOnlyWithTheExpectedFields: the presence type is on the
// surface, EVERY field is ReadOnly, it declares ZERO actions, and it declares
// exactly the four ADR 0060 d7 fields (ref, scopes, addrs, last_seen — the
// last a TIME kind). The singleton row carries the navi's own reference.
func TestPresenceTypeIsReadOnlyWithTheExpectedFields(t *testing.T) {
	n := New("presencetest", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	var got *object.Type
	for i := range types {
		if types[i].Name == TypePresence {
			got = &types[i]
		}
	}
	if got == nil {
		t.Fatal("presence type is not exposed on the surface — every navi has a presence")
	}
	if len(got.Actions) != 0 {
		t.Errorf("presence must declare no actions — it is a read-only fact, not a control surface: %v", got.Actions)
	}
	for _, f := range got.Fields {
		if !f.ReadOnly {
			t.Errorf("field %q is not ReadOnly", f.Name)
		}
	}
	want := map[string]object.Kind{
		"ref":       object.KindString,
		"scopes":    object.KindList,
		"addrs":     object.KindList,
		"last_seen": object.KindTime,
	}
	if len(got.Fields) != len(want) {
		t.Errorf("presence declares %d fields, want exactly the four d7 fields %v", len(got.Fields), want)
	}
	for _, f := range got.Fields {
		kind, ok := want[f.Name]
		if !ok {
			t.Errorf("unexpected field %q (d7 names ref/scopes/addrs/last_seen)", f.Name)
			continue
		}
		if f.Kind != kind {
			t.Errorf("field %q kind = %s, want %s", f.Name, f.Kind, kind)
		}
	}
	// A list view, so the singleton is reachable on its own (the type
	// switcher offers only a type with a list view and columns).
	listView := false
	for _, v := range got.Views {
		if v.Kind == object.ViewList {
			listView = true
		}
	}
	if !listView {
		t.Error("presence has no list view — the singleton would be unreachable")
	}

	objs, _, err := n.objects.List(TypePresence, object.Query{})
	if err != nil {
		t.Fatalf("List(presence): %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("presence List returned %d rows, want the one singleton", len(objs))
	}
	if got := objs[0].Fields["ref"]; got != "navi:presencetest" {
		t.Errorf("presence ref = %v, want the navi's own reference navi:presencetest", got)
	}
	if _, err := n.objects.Get(TypePresence, "navi:presencetest"); err != nil {
		t.Errorf("Get(presence, the navi's own ref): %v", err)
	}
}

// ── 2. the read grant ───────────────────────────────────────────────────

// TestPresenceReadNeedsTheReadGrantOnThePresencePath: a document granting
// `read` on `navi/<n>/presence` lets the principal read the presence row; a
// document that grants nothing refuses it. The refusal comes from the
// DOCUMENT, through the real object surface.
func TestPresenceReadNeedsTheReadGrantOnThePresencePath(t *testing.T) {
	const doc = `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["read"]
    resources: ["navi/policy-test/presence"]
`
	n := presenceTestNavi(t, doc)

	objs, _, err := n.objects.Scope(aliceActor()).List(TypePresence, object.Query{})
	if err != nil {
		t.Fatalf("the document grants read:presence to alice: %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("alice's presence List returned %d rows, want 1", len(objs))
	}
	if _, err := n.objects.Scope(aliceActor()).Get(TypePresence, "navi:policy-test"); err != nil {
		t.Fatalf("alice's presence Get: %v", err)
	}
	// A principal the document does not name is refused by the document.
	if _, _, err := n.objects.Scope(consoleActor(principal.MustParse("user:bob"))).List(TypePresence, object.Query{}); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal the document does not name must be refused = %v", err)
	}

	// A document that grants nothing is zero trust: the presence read is
	// refused too (ADR 0060 decision 2).
	empty := presenceTestNavi(t, "")
	if _, _, err := empty.objects.Scope(aliceActor()).List(TypePresence, object.Query{}); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("an empty document must refuse the presence read = %v", err)
	}
}

// ── 3. types/* does NOT reach presence (the carve-out) ──────────────────

// TestTypesWildcardDoesNotGrantPresence: a document granting `read` on
// `navi/<n>/types/*` DOES read another type but is REFUSED on the presence
// type. This is the test that fails if the pathless carve-out is missing —
// without it, registering the presence type would make `types/presence` a
// valid resource and the wildcard would cover it, making decision 7's
// "visibility is a grant" false in the one place it matters.
func TestTypesWildcardDoesNotGrantPresence(t *testing.T) {
	const doc = `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["read"]
    resources: ["navi/policy-test/types/*"]
`
	n := presenceTestNavi(t, doc)

	// The wildcard reads an ordinary type...
	if _, _, err := n.objects.Scope(aliceActor()).List(TypeThought, object.Query{}); err != nil {
		t.Fatalf("types/* must read the thought type: %v", err)
	}
	// ...but must NOT reach presence, which has no types/<name> resource.
	if _, _, err := n.objects.Scope(aliceActor()).List(TypePresence, object.Query{}); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("types/* must NOT grant the presence read (ADR 0060 d7 carve-out) = %v", err)
	}
}

// ── 4. a presence grant does NOT reach types ────────────────────────────

// TestPresenceGrantDoesNotGrantTypes: a document granting `read` on
// `navi/<n>/presence` reads presence but is REFUSED on an ordinary type — the
// isolation runs both ways, so neither wildcard is a shortcut to the other.
func TestPresenceGrantDoesNotGrantTypes(t *testing.T) {
	const doc = `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["read"]
    resources: ["navi/policy-test/presence"]
`
	n := presenceTestNavi(t, doc)

	if _, _, err := n.objects.Scope(aliceActor()).List(TypePresence, object.Query{}); err != nil {
		t.Fatalf("the document grants read:presence: %v", err)
	}
	if _, _, err := n.objects.Scope(aliceActor()).List(TypeThought, object.Query{}); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a presence grant must NOT reach the thought type = %v", err)
	}
}

// ── 5. the loader half ──────────────────────────────────────────────────

// TestPolicyDocLoadPresencePathCompilesToThePresenceCapability: against a REAL
// navi's compiled surface, `navi/<n>/presence` expands to exactly
// [read:presence], and — the carve-out — `navi/<n>/types/*` does NOT expand
// to include read:presence.
func TestPolicyDocLoadPresencePathCompilesToThePresenceCapability(t *testing.T) {
	n := presenceTestNavi(t, "")

	doc, err := n.LoadPolicyDocument([]byte(`
statements:
  - effect: allow
    principals: ["*"]
    actions: ["read"]
    resources: ["navi/policy-test/presence"]
`))
	if err != nil {
		t.Fatalf("LoadPolicyDocument(presence path): %v", err)
	}
	if len(doc.Statements) != 1 {
		t.Fatalf("compiled %d statements, want 1", len(doc.Statements))
	}
	got := capStrings(doc.Statements[0].Capabilities)
	if len(got) != 1 || got[0] != "read:presence" {
		t.Fatalf("navi/policy-test/presence compiled to %v, want exactly [read:presence]", got)
	}

	// The carve-out: the types wildcard must not reach presence.
	wild, err := n.LoadPolicyDocument([]byte(`
statements:
  - effect: allow
    principals: ["*"]
    actions: ["read"]
    resources: ["navi/policy-test/types/*"]
`))
	if err != nil {
		t.Fatalf("LoadPolicyDocument(types wildcard): %v", err)
	}
	for _, c := range capStrings(wild.Statements[0].Capabilities) {
		if c == "read:presence" {
			t.Fatal("types/* expanded to read:presence — the pathless carve-out is missing (ADR 0060 d7)")
		}
	}
}
