package navi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
)

// This file pins the runtime half of ADR 0060 (decisions 2, 5, 6 and 8): a
// declared policy DOCUMENT is the authority for "who may do what", it is
// re-read on a TTL, a bad reload keeps the last valid document, and a
// revocation lands on the next decision. Every case drives a REAL decision
// path — the portal attach seam, the tool path, the object surface, the topic
// gates — rather than the engine in isolation, so a wiring mistake fails the
// test rather than hiding behind a correct engine.

// ── fixtures ────────────────────────────────────────────────────────────

// mutablePolicyStore is a PolicyStore whose bytes a test can change and whose
// read count it can observe. It is the seam the TTL and reload tests drive:
// the store answers with whatever it currently holds, so a test can edit the
// "document" without touching the filesystem.
type mutablePolicyStore struct {
	mu    sync.Mutex
	data  []byte
	err   error
	reads int
}

func newMutablePolicyStore(doc string) *mutablePolicyStore {
	return &mutablePolicyStore{data: []byte(doc)}
}

func (s *mutablePolicyStore) Document(now time.Time) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return append([]byte(nil), s.data...), nil
}

func (s *mutablePolicyStore) set(doc string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = []byte(doc)
}

func (s *mutablePolicyStore) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// policyTestNavi builds a navi with one declared tool and one declared peer
// (navi:code, scope team/alpha), a trust store naming user:alice with a claim,
// and — when a store is given — the policy store declared. The declared tool
// is `todo_read`, so a document can name call:todo_read, send:navi:code,
// connect and enqueue, all inside the derived ceiling.
func policyTestNavi(t *testing.T, store PolicyStore, opts ...Option) *Navi {
	t.Helper()
	clearProviderEnv(t)

	aliceP, err := NewResolvedPrincipal(principal.MustParse("user:alice"), map[string]string{"team": "eng"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	codeP, err := NewResolvedPrincipal(principal.MustParse("navi:code"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// bob exists in the trust store but no document names him: the
	// refusal under test must come from the DOCUMENT, not from a failed
	// principal resolution (both fail closed, but only one is the point).
	bobP, err := NewResolvedPrincipal(principal.MustParse("user:bob"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	principals, err := NewPrincipals(aliceP, codeP, bobP)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := NewPeer(principal.MustParse("navi:code"), WithScopes("team/alpha"))
	if err != nil {
		t.Fatal(err)
	}

	all := []Option{
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithWorkers(1),
		WithPlanCloseCheck(false),
		WithTrustSource(principals),
		WithPeers(peer),
		WithPeerScopes("team/alpha"),
	}
	if store != nil {
		all = append(all, WithPolicyStore(store))
	}
	all = append(all, opts...)
	n := withDatastore(t, New("policy-test", all...))
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatal(err)
	}
	if err := n.Tools.Add(policyTestTool("todo_read")); err != nil {
		t.Fatal(err)
	}
	// A declared portal puts `connect` in the compiled surface, so a
	// document can name it (the loader expands over what is compiled).
	if err := n.Portals.Add(&fakeAddressedPortal{addr: "127.0.0.1:0"}); err != nil {
		t.Fatal(err)
	}
	return n
}

// policyTestTool is a tool that passes the runtime registry's metadata
// check, so the fixture can assemble.
func policyTestTool(name string) tool.Tool {
	return tool.Tool{
		Def: tool.Def{
			Name:          name,
			Description:   "The " + name + " capability.",
			InputSchema:   mustSchema(`{"type":"object","properties":{}}`),
			OutputFormat:  "text",
			Access:        tool.AccessReadOnly,
			Timeout:       5 * time.Second,
			Recovery:      "none",
			Mode:          tool.ToolModeParallel,
			PromptSnippet: name + " — the test capability",
			SourceInfo:    tool.SourceInfo{Origin: tool.OriginAuthor},
		},
		Handler: func(context.Context, map[string]any) (string, error) { return "", nil },
	}
}

// assemblePolicyTest validates and assembles the navi so the runtime store is
// wired and the policy compiled.
func assemblePolicyTest(t *testing.T, n *Navi) *Navi {
	t.Helper()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	return n
}

func aliceActor() portal.Actor { return consoleActor(principal.MustParse("user:alice")) }

func aliceThought(id string) *thought.Thought {
	return &thought.Thought{ID: id, Origin: principal.MustParse("user:alice")}
}

func bobThought(id string) *thought.Thought {
	return &thought.Thought{ID: id, Origin: principal.MustParse("user:bob")}
}

const docAllowConnect = `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
`

const docAllowCall = `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["call"]
    resources: ["navi/policy-test/tools/todo_read"]
`

// ── 1. zero trust with an empty document ────────────────────────────────

// TestPolicyStoreZeroTrustWithAnEmptyDocument: a store is declared and its
// document grants nothing, so every decision through a real path is denied
// (ADR 0060 decision 2). The navi still runs — zero trust is a decision, not
// a failure.
func TestPolicyStoreZeroTrustWithAnEmptyDocument(t *testing.T) {
	store := newMutablePolicyStore("") // an empty document is legal zero trust
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("an empty document must deny the attach = %v, want ErrUnauthorized", err)
	}
	if err := n.toolAuthorize(aliceThought("t1"))("todo_read"); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("an empty document must deny the tool call = %v, want ErrUnauthorized", err)
	}
}

// ── 2. zero trust when the document never loads ─────────────────────────

// TestPolicyStoreZeroTrustWhenTheDocumentNeverLoads: an unreadable store is a
// runtime refusal, not an assembly failure. The navi keeps serving and denies
// everything (fail closed), and the refusal is loud.
func TestPolicyStoreZeroTrustWhenTheDocumentNeverLoads(t *testing.T) {
	store := newMutablePolicyStore("")
	store.fail(errors.New("no such file"))

	var buf lockedBuffer
	n := assemblePolicyTest(t, policyTestNavi(t, store, WithLogger(slog.New(slog.NewTextHandler(&buf, nil)))))

	if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("an unreadable store must deny = %v, want ErrUnauthorized", err)
	}
	if !strings.Contains(buf.String(), "policy document unreadable") {
		t.Fatalf("an unreadable store must log loudly, got %q", buf.String())
	}
}

// ── 3. the portal attach path ───────────────────────────────────────────

// TestPolicyStoreAllowThroughThePortalAttachPath drives (*Navi).Authorize, the
// portal's real authorization seam: the document grants connect to user:alice
// and refuses it to user:bob.
func TestPolicyStoreAllowThroughThePortalAttachPath(t *testing.T) {
	store := newMutablePolicyStore(docAllowConnect)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the document grants connect to alice: %v", err)
	}
	bobActor := consoleActor(principal.MustParse("user:bob"))
	err := n.Authorize(portal.ActionAttach, bobActor)
	if !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal the document does not name must be refused = %v", err)
	}
	if !strings.Contains(err.Error(), "user:bob") {
		t.Errorf("the refusal must come from the document, naming the principal, got %q", err)
	}
}

// ── 4. the tool call path ───────────────────────────────────────────────

// TestPolicyStoreGatesTheToolCallPath: the tool gate (toolAuthorize) consults
// the document for the thought's ORIGIN principal.
func TestPolicyStoreGatesTheToolCallPath(t *testing.T) {
	store := newMutablePolicyStore(docAllowCall)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.toolAuthorize(aliceThought("t1"))("todo_read"); err != nil {
		t.Fatalf("the document grants call:todo_read to alice: %v", err)
	}
	if err := n.toolAuthorize(bobThought("t2"))("todo_read"); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal the document does not name must be refused = %v", err)
	}
}

// ── 5. object read and act ──────────────────────────────────────────────

// TestPolicyStoreGatesObjectReadAndAct drives the object surface's read and
// action paths through the document.
func TestPolicyStoreGatesObjectReadAndAct(t *testing.T) {
	doc := `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["read"]
    resources: ["navi/policy-test/types/thought"]
  - effect: allow
    principals: ["user:alice"]
    actions: ["act"]
    resources: ["navi/policy-test/types/thought/actions/cancel"]
`
	store := newMutablePolicyStore(doc)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	surface := n.objects.Scope(aliceActor())
	if _, _, err := surface.List(TypeThought, object.Query{}); err != nil {
		t.Fatalf("the document grants read:thought to alice: %v", err)
	}
	if err := surface.Act(TypeThought, "t1", "cancel", nil); err != nil && errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("the document grants act:thought.cancel: %v", err)
	}
	if _, _, err := n.objects.Scope(consoleActor(principal.MustParse("user:bob"))).List(TypeThought, object.Query{}); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal the document does not name must be refused = %v", err)
	}
}

// ── 6. enqueue ──────────────────────────────────────────────────────────

// TestPolicyStoreGatesEnqueue: the enqueue capability is decided by the
// document for the thought's origin principal.
func TestPolicyStoreGatesEnqueue(t *testing.T) {
	doc := `
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["enqueue"]
    resources: ["navi/policy-test/*"]
`
	store := newMutablePolicyStore(doc)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.authorizePlannedParent(aliceThought("t1")); err != nil {
		t.Fatalf("the document grants enqueue to alice: %v", err)
	}
	if err := n.authorizePlannedParent(bobThought("t2")); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal the document does not name must be refused = %v", err)
	}
}

// ── 7. peer send ────────────────────────────────────────────────────────

// TestPolicyStoreGatesPeerSend: send:<peer> is refused by the document before
// a message leaves. The document REPLACES the compiled grants, so even though
// the peer is declared (and so inside the ceiling), a document that does not
// grant send:navi:code refuses it.
func TestPolicyStoreGatesPeerSend(t *testing.T) {
	doc := `
statements:
  - effect: allow
    principals: ["*"]
    actions: ["call"]
    resources: ["navi/policy-test/tools/todo_read"]
  - effect: allow
    principals: ["*"]
    actions: ["connect"]
    resources: ["navi/policy-test/portals/fake"]
  - effect: allow
    principals: ["*"]
    actions: ["enqueue"]
    resources: ["navi/policy-test/queue"]
`
	store := newMutablePolicyStore(doc)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	peerRef := principal.MustParse("navi:code")
	if err := n.peerSendGate(peerRef); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a document that does not grant send:navi:code must refuse the send = %v", err)
	}
	store.set(`
statements:
  - effect: allow
    principals: ["*"]
    actions: ["send"]
    resources: ["navi/policy-test/peers/navi:code"]
`)
	if err := n.peerSendGate(peerRef); err != nil {
		t.Fatalf("a document granting send:navi:code must allow: %v", err)
	}
}

// ── 8. topics ───────────────────────────────────────────────────────────

// TestPolicyStoreGatesTopics: the topic gates consult the document — the
// publisher as the navi's service principal, the subscriber as the sender's
// principal.
func TestPolicyStoreGatesTopics(t *testing.T) {
	doc := `
statements:
  - effect: allow
    principals: ["*"]
    actions: ["pub"]
    resources: ["navi/policy-test/topics/team/alpha"]
  - effect: allow
    principals: ["user:alice"]
    actions: ["sub"]
    resources: ["navi/policy-test/topics/team/alpha"]
`
	store := newMutablePolicyStore(doc)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.topicPubGate("team/alpha/notices"); err != nil {
		t.Fatalf("the document grants pub on the declared scope: %v", err)
	}
	if err := n.topicSubGate(principal.MustParse("user:alice"), "team/alpha/notices"); err != nil {
		t.Fatalf("the document grants sub: to alice: %v", err)
	}
	if err := n.topicSubGate(principal.MustParse("navi:code"), "team/alpha/notices"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a sender the document does not grant sub: must be refused = %v", err)
	}
}

// ── 9. deny wins over allow ─────────────────────────────────────────────

// TestPolicyStoreDenyWinsOverAllow: an explicit deny in the document wins over
// an allow, in either order, through a real path.
func TestPolicyStoreDenyWinsOverAllow(t *testing.T) {
	for _, doc := range []string{
		`
statements:
  - effect: allow
    principals: ["user:alice"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
  - effect: deny
    principals: ["user:alice"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
`,
		`
statements:
  - effect: deny
    principals: ["user:alice"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
  - effect: allow
    principals: ["user:alice"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
`,
	} {
		store := newMutablePolicyStore(doc)
		n := assemblePolicyTest(t, policyTestNavi(t, store))
		if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
			t.Fatalf("an explicit deny must win = %v", err)
		}
	}
}

// ── 10. the ceiling still intersects ────────────────────────────────────

// TestPolicyStoreCeilingStillIntersects: a capability outside the compiled
// ceiling is refused however the document reads — the document is bounded by
// the ceiling (ADR 0060 decision 5).
func TestPolicyStoreCeilingStillIntersects(t *testing.T) {
	doc := `
statements:
  - effect: allow
    principals: ["*"]
    actions: ["*"]
    resources: ["navi/policy-test/*"]
`
	store := newMutablePolicyStore(doc)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	if err := n.toolAuthorize(aliceThought("t1"))("todo_read"); err != nil {
		t.Fatalf("the document grants call:todo_read: %v", err)
	}
	d := n.decideActor(aliceActor(), Call("undeclared_tool"), nil)
	if d.Allowed {
		t.Fatal("a capability outside the compiled ceiling must be refused however the document reads")
	}
	if !strings.Contains(d.Reason, "outside the compiled ceiling") {
		t.Errorf("the refusal must name the ceiling, got %q", d.Reason)
	}
}

// ── 11. reload picks up a change ────────────────────────────────────────

// TestPolicyStoreReloadPicksUpAChange: the document is re-read on the TTL, and
// the next decision after a change sees the new document (ADR 0060 decision 8).
func TestPolicyStoreReloadPicksUpAChange(t *testing.T) {
	store := newMutablePolicyStore(docAllowConnect)
	clock := newFakeClock()
	n := assemblePolicyTest(t, policyTestNavi(t, store, withPolicyClock(clock.Now)))

	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the first document grants connect: %v", err)
	}
	store.set("")
	clock.advance(DefaultPolicyStoreReloadTTL + time.Second)
	if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("the reloaded document grants nothing = %v, want ErrUnauthorized", err)
	}
}

// ── 12. revocation on the next decision ─────────────────────────────────

// TestPolicyStoreRevocationOnTheNextDecision: a grant removed by a reload
// refuses the NEXT decision; a Decision value already returned stands (the
// engine is immutable), so nothing is retroactively refused.
func TestPolicyStoreRevocationOnTheNextDecision(t *testing.T) {
	store := newMutablePolicyStore(docAllowConnect)
	clock := newFakeClock()
	n := assemblePolicyTest(t, policyTestNavi(t, store, withPolicyClock(clock.Now)))

	before := n.decideActor(aliceActor(), Connect(), nil)
	if !before.Allowed {
		t.Fatal("the document grants connect before the revocation")
	}

	store.set(`
statements:
  - effect: deny
    principals: ["*"]
    actions: ["connect"]
    resources: ["navi/policy-test/*"]
`)
	clock.advance(DefaultPolicyStoreReloadTTL + time.Second)

	if !before.Allowed {
		t.Fatal("a decision already returned must not be retroactively refused")
	}
	if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("the revocation must land on the next decision = %v", err)
	}
}

// ── 13. a bad reload keeps the last valid document ──────────────────────

// TestPolicyStoreBadReloadKeepsTheLastValidDocument: a reload that fails
// validation is refused loudly and the PREVIOUS valid document keeps
// answering; the same bad bytes are not recompiled per decision.
func TestPolicyStoreBadReloadKeepsTheLastValidDocument(t *testing.T) {
	store := newMutablePolicyStore(docAllowConnect)
	clock := newFakeClock()
	var buf lockedBuffer
	n := assemblePolicyTest(t, policyTestNavi(t, store,
		withPolicyClock(clock.Now),
		WithLogger(slog.New(slog.NewTextHandler(&buf, nil)))))

	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the valid document grants connect: %v", err)
	}

	store.set("statements:\n  - effect: maybe\n    principals: [\"*\"]\n    actions: [\"connect\"]\n    resources: [\"navi/policy-test/*\"]\n")
	clock.advance(DefaultPolicyStoreReloadTTL + time.Second)

	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("a bad reload must keep the last valid document in force: %v", err)
	}
	if !strings.Contains(buf.String(), "policy document refused") {
		t.Fatalf("a refused reload must log loudly, got %q", buf.String())
	}

	before := strings.Count(buf.String(), "policy document refused")
	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the last valid document must still answer: %v", err)
	}
	after := strings.Count(buf.String(), "policy document refused")
	if after != before {
		t.Fatalf("the same bad bytes must not be recompiled: refusals %d -> %d", before, after)
	}
}

// ── 14. a no-store navi is unchanged ────────────────────────────────────

// TestPolicyStoreNoStoreNaviUnchanged: with NO store declared the compiled
// roles and groups decide exactly as they always have. This is the reading of
// ADR 0060 decision 2 that does not disable every running navi.
func TestPolicyStoreNoStoreNaviUnchanged(t *testing.T) {
	n := policyTestNavi(t, nil)
	role, err := NewRole("operator",
		TrustPolicy{Principals: []principal.Ref{principal.MustParse("user:alice")}},
		CapabilitySet{Allow: Allows(Connect(), Call("todo_read"))})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatal(err)
	}
	assemblePolicyTest(t, n)

	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the compiled role grants connect: %v", err)
	}
	bob := consoleActor(principal.MustParse("user:bob"))
	if err := n.Authorize(portal.ActionAttach, bob); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a principal with no role must be refused = %v", err)
	}
}

// ── 15. the document replaces the compiled grants ───────────────────────

// TestPolicyStoreDocumentReplacesCompiledGrants: with BOTH a compiled role and
// a document declared, the DOCUMENT is the authority (ADR 0060 decision 2).
// The compiled role grants connect to alice; a document that grants nothing
// refuses her — the compiled grant no longer decides.
func TestPolicyStoreDocumentReplacesCompiledGrants(t *testing.T) {
	store := newMutablePolicyStore("")
	clock := newFakeClock()
	n := policyTestNavi(t, store, withPolicyClock(clock.Now))
	role, err := NewRole("operator",
		TrustPolicy{Principals: []principal.Ref{principal.MustParse("user:alice")}},
		CapabilitySet{Allow: Allows(Connect())})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatal(err)
	}
	assemblePolicyTest(t, n)

	if err := n.Authorize(portal.ActionAttach, aliceActor()); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("the document replaces the compiled grant, so an empty document refuses = %v", err)
	}
	store.set(docAllowConnect)
	clock.advance(DefaultPolicyStoreReloadTTL + time.Second)
	if err := n.Authorize(portal.ActionAttach, aliceActor()); err != nil {
		t.Fatalf("the document now grants connect: %v", err)
	}
}

// ── 16. the session policy still narrows ────────────────────────────────

// TestPolicyStoreSessionStillNarrows: a mode's session policy narrows a
// document grant and never widens it (ADR 0022 decision 4, ADR 0026).
func TestPolicyStoreSessionStillNarrows(t *testing.T) {
	store := newMutablePolicyStore(docAllowCall)
	n := assemblePolicyTest(t, policyTestNavi(t, store))

	session := &CapabilitySet{Deny: []Grant{{Capability: Any(VerbCall)}}}
	if err := n.authorizeCapabilitySession(n.originActor(aliceThought("t1")), Call("todo_read"), session); !errors.Is(err, portal.ErrUnauthorized) {
		t.Fatalf("a session that denies the call must narrow the document grant = %v", err)
	}
	if err := n.authorizeCapabilitySession(n.originActor(aliceThought("t1")), Call("todo_read"), nil); err != nil {
		t.Fatalf("without a session the document's grant stands: %v", err)
	}
}

// ── 17. the file store's TTL and path ref ───────────────────────────────

// TestFilePolicyStoreReloadTTLAndPathRef: the TTL bounds the read rate, and an
// environment-variable path ref resolves (ADR 0008, ADR 0060 decision 6).
func TestFilePolicyStoreReloadTTLAndPathRef(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(path, []byte(docAllowConnect), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NAVI_POLICY_PATH", path)

	store, err := NewFilePolicyStore(FilePolicyStoreConfig{Path: "NAVI_POLICY_PATH", ReloadTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if store.Path() != path {
		t.Fatalf("Path() = %q, want the env var's value %q", store.Path(), path)
	}

	clock := newFakeClock()
	first, err := store.Document(clock.Now())
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if !bytes.Contains(first, []byte("connect")) {
		t.Fatalf("the document must be the file's bytes, got %q", first)
	}

	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	cached, err := store.Document(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cached, first) {
		t.Fatal("a read within the TTL must be served from the cache")
	}

	clock.advance(time.Minute + time.Second)
	fresh, err := store.Document(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(bytes.TrimSpace(fresh)) != 0 {
		t.Fatalf("past the TTL the edited file must be re-read, got %q", fresh)
	}

	if _, err := NewFilePolicyStore(FilePolicyStoreConfig{}); !errors.Is(err, ErrPolicyStore) {
		t.Fatalf("an empty path must be refused = %v, want ErrPolicyStore", err)
	}
}

// ── helpers ─────────────────────────────────────────────────────────────

// fakeClock is a controllable clock for the TTL tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// withPolicyClock overrides the navi's runtime clock (tests).
func withPolicyClock(now func() time.Time) Option {
	return func(n *Navi) { n.policyClock = now }
}

// lockedBuffer is a bytes.Buffer safe for the concurrent slog handler.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
