package navi

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
)

// ── test doubles ────────────────────────────────────────────────────────

// failingSource is a trust source that cannot answer — an unreachable
// identity provider.
type failingSource struct{ err error }

func (f failingSource) Resolve(principal.Ref) (*Principal, error) { return nil, f.err }

func TestTrustSourcesResolveOrderAndBreakGlass(t *testing.T) {
	inline := principal.MustParse("service:relay")
	p, err := NewPrincipal(inline)
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	compiled, err := NewPrincipals(p)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}

	// An unreachable provider is declared FIRST: the compiled principal must
	// still resolve, which is the accepted break-glass (ADR 0021).
	ts, err := NewTrustSources(
		failingSource{err: fmt.Errorf("%w: idp is down", ErrTrustSource)},
		compiled,
	)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	got, err := ts.Resolve(inline)
	if err != nil {
		t.Fatalf("Resolve past an unreachable source: %v", err)
	}
	if got != p {
		t.Error("Resolve returned a different principal")
	}

	// Nothing resolves: fail closed, and the outage is named.
	_, err = ts.Resolve(principal.MustParse("service:absent"))
	if !errors.Is(err, ErrUnknownPrincipal) {
		t.Fatalf("unknown ref = %v, want ErrUnknownPrincipal", err)
	}
	if !errors.Is(err, ErrTrustSource) {
		t.Errorf("an unreachable source should be reported: %v", err)
	}

	if _, err := NewTrustSources(nil); !errors.Is(err, ErrTrustSource) {
		t.Errorf("nil source = %v, want ErrTrustSource", err)
	}
}

func TestTrustSourcesVerifyTokenWithoutBearerSource(t *testing.T) {
	compiled, err := NewPrincipals()
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	ts, err := NewTrustSources(compiled)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	if _, err := ts.VerifyToken(context.Background(), "a.b.c", time.Now()); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("no bearer source = %v, want ErrUnauthenticated", err)
	}
	if _, err := ts.VerifyToken(context.Background(), "  ", time.Now()); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("empty token = %v, want ErrUnauthenticated", err)
	}
}

// ── keyed trust store ───────────────────────────────────────────────────

func TestFileTrustStoreResolvesKeysClaimsAndGroups(t *testing.T) {
	pub, priv := keypair(t)
	doc := fmt.Sprintf(`
principals:
  - ref: service:relay
    claims:
      team: infra
    groups:
      - group:eng
    keys:
      - id: k1
        type: ed25519
        public_key: %s
`, base64.StdEncoding.EncodeToString(pub))

	dir := t.TempDir()
	path := filepath.Join(dir, "trust.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: path})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	ref := principal.MustParse("service:relay")
	p, err := store.Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if p.Ref() != ref {
		t.Errorf("Ref = %s, want %s", p.Ref(), ref)
	}
	if p.Claims()["team"] != "infra" {
		t.Errorf("Claims = %v, want team=infra", p.Claims())
	}
	if !p.InGroup(principal.MustParse("group:eng")) {
		t.Errorf("Groups = %v, want group:eng", p.Groups())
	}
	if len(p.Keys()) != 1 {
		t.Fatalf("Keys = %d, want 1", len(p.Keys()))
	}

	challenge := []byte("challenge")
	if err := p.Verify(challenge, ed25519.Sign(priv, challenge), time.Now()); err != nil {
		t.Errorf("stored key does not verify: %v", err)
	}

	if _, err := store.Resolve(principal.MustParse("service:absent")); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("unknown ref = %v, want ErrUnknownPrincipal", err)
	}
}

func TestFileTrustStoreDropsRevokedAndExpiredKeys(t *testing.T) {
	now := time.Now().UTC()
	pub, _ := keypair(t)
	encoded := base64.StdEncoding.EncodeToString(pub)
	doc := fmt.Sprintf(`
principals:
  - ref: service:relay
    keys:
      - id: revoked
        type: ed25519
        public_key: %s
        revoked: true
      - id: expired
        type: ed25519
        public_key: %s
        not_after: %s
      - id: live
        type: ed25519
        public_key: %s
`, encoded, encoded, now.Add(-time.Hour).Format(time.RFC3339), encoded)

	path := filepath.Join(t.TempDir(), "trust.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: path})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	p, err := store.Resolve(principal.MustParse("service:relay"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	keys := p.Keys()
	if len(keys) != 1 || keys[0].ID() != "live" {
		t.Fatalf("Keys = %v, want only the live key", keys)
	}
}

func TestFileTrustStoreReloadNarrowsRevocation(t *testing.T) {
	pub, _ := keypair(t)
	encoded := base64.StdEncoding.EncodeToString(pub)
	path := filepath.Join(t.TempDir(), "trust.yaml")
	write := func(revoked bool) {
		t.Helper()
		doc := fmt.Sprintf(`
principals:
  - ref: service:relay
    keys:
      - id: k1
        type: ed25519
        public_key: %s
        revoked: %t
`, encoded, revoked)
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(false)

	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: path, ReloadTTL: time.Nanosecond})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	ref := principal.MustParse("service:relay")
	p, err := store.Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(p.Keys()) != 1 {
		t.Fatalf("Keys = %d, want 1", len(p.Keys()))
	}

	// Revoke on disk: the next resolution narrows (ADR 0021 decision 8).
	write(true)
	p, err = store.Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve after revoke: %v", err)
	}
	if len(p.Keys()) != 0 {
		t.Fatalf("Keys = %d after revocation, want 0", len(p.Keys()))
	}
}

func TestFileTrustStoreFailures(t *testing.T) {
	if _, err := NewFileTrustStore(FileTrustStoreConfig{}); !errors.Is(err, ErrTrustSource) {
		t.Errorf("empty path = %v, want ErrTrustSource", err)
	}
	missing, err := NewFileTrustStore(FileTrustStoreConfig{Path: filepath.Join(t.TempDir(), "nope.yaml")})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	if _, err := missing.Resolve(principal.MustParse("service:relay")); !errors.Is(err, ErrTrustSource) {
		t.Errorf("missing file = %v, want ErrTrustSource", err)
	}

	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("principals:\n  - ref: \"not qualified\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: bad})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	if _, err := store.Resolve(principal.MustParse("service:relay")); !errors.Is(err, ErrInvalidTrustStore) {
		t.Errorf("malformed document = %v, want ErrInvalidTrustStore", err)
	}
}

func TestFileTrustStoreResolvesPathReference(t *testing.T) {
	pub, _ := keypair(t)
	path := filepath.Join(t.TempDir(), "trust.yaml")
	doc := fmt.Sprintf("principals:\n  - ref: service:relay\n    keys:\n      - id: k1\n        type: ed25519\n        public_key: %s\n",
		base64.StdEncoding.EncodeToString(pub))
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NAVI_TEST_TRUST_STORE", path)

	// An environment variable name resolves to the path it holds (ADR 0008).
	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: "NAVI_TEST_TRUST_STORE"})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	if store.Path() != path {
		t.Errorf("Path = %q, want %q", store.Path(), path)
	}
	if _, err := store.Resolve(principal.MustParse("service:relay")); err != nil {
		t.Errorf("Resolve through the env reference: %v", err)
	}
}

// ── external identity links (ADR 0068) ──────────────────────────────────

// writeTrustStore writes a document to a temp path and returns a store over it.
func writeTrustStore(t *testing.T, doc string) *FileTrustStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trust.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: path})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	return store
}

// TestFileTrustStoreBuildsTheLinkIndex: a declared link resolves to the
// principal it names. One entry may name several providers, and a principal may
// hold several subjects (ADR 0068 decision 1).
func TestFileTrustStoreBuildsTheLinkIndex(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
      - provider: github
        subject: "42"
      - provider: oidc
        subject: "https://idp.example.com/alice"
  - ref: service:relay
    identities:
      - provider: huly
        subject: 6b3389d14462c51cc7000005
`)

	for _, want := range []struct{ provider, subject, ref string }{
		{"discord", "123456789012345678", "user:alice"},
		{"github", "42", "user:alice"},
		{"oidc", "https://idp.example.com/alice", "user:alice"},
		{"huly", "6b3389d14462c51cc7000005", "service:relay"},
	} {
		ref, ok := store.externalIdentity(want.provider, want.subject)
		if !ok {
			t.Errorf("link %s:%s resolved nothing, want %s", want.provider, want.subject, want.ref)
			continue
		}
		if ref != principal.MustParse(want.ref) {
			t.Errorf("link %s:%s = %s, want %s", want.provider, want.subject, ref, want.ref)
		}
	}

	// An account no link declares resolves to nothing (decision 7).
	if ref, ok := store.externalIdentity("discord", "999"); ok {
		t.Errorf("undeclared link resolved %s, want nothing", ref)
	}
	// The provider half is part of the key: the same subject on another
	// provider is not the same link.
	if ref, ok := store.externalIdentity("gitlab", "42"); ok {
		t.Errorf("same subject on another provider resolved %s, want nothing", ref)
	}
}

// TestFileTrustStoreRefusesDuplicateLinkAtLoad: one (provider, subject) maps to
// exactly one principal, and a document that says otherwise fails to LOAD —
// fail closed at load, not at request (ADR 0068 decision 7).
func TestFileTrustStoreRefusesDuplicateLinkAtLoad(t *testing.T) {
	conflict := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
  - ref: user:bob
    identities:
      - provider: discord
        subject: "123456789012345678"
`)
	if _, err := conflict.Refs(); !errors.Is(err, ErrInvalidTrustStore) {
		t.Errorf("a duplicate link = %v, want ErrInvalidTrustStore", err)
	}
	if _, err := conflict.Resolve(principal.MustParse("user:alice")); !errors.Is(err, ErrInvalidTrustStore) {
		t.Errorf("Resolve over a duplicate link = %v, want ErrInvalidTrustStore", err)
	}
	// The document never loaded, so nothing resolves through it.
	if ref, ok := conflict.externalIdentity("discord", "123456789012345678"); ok {
		t.Errorf("a document that failed to load resolved %s", ref)
	}

	// The same link repeated on the SAME principal is not a conflict: it names
	// one principal either way.
	repeat := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
      - provider: discord
        subject: "123456789012345678"
`)
	ref, ok := repeat.externalIdentity("discord", "123456789012345678")
	if !ok || ref != principal.MustParse("user:alice") {
		t.Errorf("a link repeated on one principal = %s, %t, want user:alice, true", ref, ok)
	}
}

// TestFileTrustStoreRefusesEmptyLinkHalves: a link needs BOTH halves — an empty
// provider or subject is a malformed document and fails the load (ADR 0068
// decision 1).
func TestFileTrustStoreRefusesEmptyLinkHalves(t *testing.T) {
	for _, tc := range []struct {
		name             string
		provider, subjct string
	}{
		{"no provider", "", "123456789012345678"},
		{"no subject", "discord", ""},
		{"neither", "", ""},
		{"whitespace only", "  ", "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := writeTrustStore(t, fmt.Sprintf(`
principals:
  - ref: user:alice
    identities:
      - provider: %q
        subject: %q
`, tc.provider, tc.subjct))
			if _, err := store.Refs(); !errors.Is(err, ErrInvalidTrustStore) {
				t.Errorf("an empty link half = %v, want ErrInvalidTrustStore", err)
			}
		})
	}
}

// TestFileTrustStoreLinkIndexFollowsTheDocument: the index is rebuilt with the
// rest of the document, so a link an operator removes stops resolving — a link
// revoked on disk takes effect at the next read (ADR 0060 decision 8).
func TestFileTrustStoreLinkIndexFollowsTheDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trust.yaml")
	write := func(withLink bool) {
		t.Helper()
		link := ""
		if withLink {
			link = "    identities:\n      - provider: discord\n        subject: \"123456789012345678\"\n"
		}
		if err := os.WriteFile(path, []byte("principals:\n  - ref: user:alice\n"+link), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(true)
	store, err := NewFileTrustStore(FileTrustStoreConfig{Path: path, ReloadTTL: time.Nanosecond})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	ref, ok := store.externalIdentity("discord", "123456789012345678")
	if !ok || ref != principal.MustParse("user:alice") {
		t.Fatalf("declared link = %s, %t, want user:alice, true", ref, ok)
	}

	write(false)
	if ref, ok := store.externalIdentity("discord", "123456789012345678"); ok {
		t.Errorf("a removed link still resolved %s", ref)
	}
	// The principal itself is untouched by the link's removal.
	if _, err := store.Resolve(principal.MustParse("user:alice")); err != nil {
		t.Errorf("Resolve after the link was removed: %v", err)
	}
}

// TestFileTrustStoreLinkRemovalFollowsTheReloadTTL: a link removed from the
// document stops resolving once the store re-reads it — the removal lands on
// the store's ReloadTTL, exactly as a key revocation does — and the store's own
// Now/ReloadTTL seam makes the window exact rather than slept through
// (ADR 0068 decisions 1 and 7; ADR 0060 decision 8).
func TestFileTrustStoreLinkRemovalFollowsTheReloadTTL(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "trust.yaml")
	write := func(withLink bool) {
		t.Helper()
		link := ""
		if withLink {
			link = "    identities:\n      - provider: discord\n        subject: \"123456789012345678\"\n"
		}
		if err := os.WriteFile(path, []byte("principals:\n  - ref: user:alice\n"+link), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(true)
	store, err := NewFileTrustStore(FileTrustStoreConfig{
		Path: path, ReloadTTL: time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	ctx := context.Background()
	p, err := store.ResolveExternal(ctx, "discord", "123456789012345678", now)
	if err != nil || p.Ref() != principal.MustParse("user:alice") {
		t.Fatalf("declared link = %v, %v, want user:alice", p, err)
	}

	// The operator removes the link. Inside the reload window the loaded index
	// still answers: the removal is bounded by the TTL, not immediate.
	write(false)
	if _, err := store.ResolveExternal(ctx, "discord", "123456789012345678", now.Add(30*time.Second)); err != nil {
		t.Errorf("inside the reload window a removal was visible too soon: %v", err)
	}
	// Past the TTL the store re-reads and the link is gone.
	if _, err := store.ResolveExternal(ctx, "discord", "123456789012345678", now.Add(time.Minute+time.Second)); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("a removed link = %v, want ErrUnknownPrincipal after the reload TTL", err)
	}
	// The principal itself survives the link's removal.
	if _, err := store.Resolve(principal.MustParse("user:alice")); err != nil {
		t.Errorf("Resolve after the link was removed: %v", err)
	}
}

// ── external identity links: the resolver seam (ADR 0068 decisions 3, 5, 6) ─

// linkSource is a trust source that also resolves external links, recording
// every (provider, subject) it was asked about so a test can see whether a
// source was consulted at all.
type linkSource struct {
	name  string
	links map[string]principal.Ref
	calls []string
}

func (l *linkSource) Resolve(principal.Ref) (*Principal, error) {
	return nil, fmt.Errorf("%w: %s resolves links, not references", ErrUnknownPrincipal, l.name)
}

func (l *linkSource) ResolveExternal(_ context.Context, provider, subject string, _ time.Time) (*Principal, error) {
	l.calls = append(l.calls, provider+":"+subject)
	ref, ok := l.links[provider+":"+subject]
	if !ok {
		return nil, fmt.Errorf("%w: %s:%s", ErrUnknownPrincipal, provider, subject)
	}
	return NewResolvedPrincipal(ref, map[string]string{"provider": provider}, nil)
}

// failingLinkSource is a link source that cannot answer — a trust store that
// cannot be read.
type failingLinkSource struct{ err error }

func (f failingLinkSource) Resolve(principal.Ref) (*Principal, error) { return nil, f.err }

func (f failingLinkSource) ResolveExternal(context.Context, string, string, time.Time) (*Principal, error) {
	return nil, f.err
}

// TestTrustSourcesResolveExternalWalksInOrder: the declared sources are walked
// in order and the FIRST hit wins; a later source is never consulted, and a
// source that does not implement LinkSource is skipped rather than failing the
// walk (ADR 0068 decision 3).
func TestTrustSourcesResolveExternalWalksInOrder(t *testing.T) {
	first := &linkSource{name: "first", links: map[string]principal.Ref{
		"discord:123456789012345678": principal.MustParse("user:alice"),
	}}
	second := &linkSource{name: "second", links: map[string]principal.Ref{
		"discord:123456789012345678": principal.MustParse("user:bob"),
		"github:42":                  principal.MustParse("user:carol"),
	}}
	// A source that cannot answer at all, declared first: it must not stop the
	// walk, exactly as an unreachable identity provider does not stop Resolve.
	// A reference-only source is skipped for a link and never consulted.
	referenceOnly, err := NewPrincipals()
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	ts, err := NewTrustSources(
		failingLinkSource{err: fmt.Errorf("%w: store is unreadable", ErrTrustSource)},
		referenceOnly,
		first,
		second,
	)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}

	got, err := ts.ResolveExternal(context.Background(), "discord", "123456789012345678", time.Now())
	if err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}
	if got.Ref() != principal.MustParse("user:alice") {
		t.Errorf("first hit = %s, want user:alice", got.Ref())
	}
	if len(second.calls) != 0 {
		t.Errorf("a later source was consulted after a hit: %v", second.calls)
	}

	// A link only the second source knows still resolves.
	got, err = ts.ResolveExternal(context.Background(), "github", "42", time.Now())
	if err != nil {
		t.Fatalf("ResolveExternal past an unknown link: %v", err)
	}
	if got.Ref() != principal.MustParse("user:carol") {
		t.Errorf("second source's link = %s, want user:carol", got.Ref())
	}

	// No source knowing the link fails closed, and the unavailable source is
	// reported inside the refusal rather than masking a later source.
	_, err = ts.ResolveExternal(context.Background(), "discord", "999", time.Now())
	if !errors.Is(err, ErrUnknownPrincipal) {
		t.Fatalf("unknown link = %v, want ErrUnknownPrincipal", err)
	}
	if !errors.Is(err, ErrTrustSource) {
		t.Errorf("an unavailable source should be reported: %v", err)
	}
}

// TestTrustSourcesResolveExternalWithoutLinkSource: a navi whose sources only
// resolve references (or bearer tokens) knows no link, and says so — fail
// closed, never a default principal.
func TestTrustSourcesResolveExternalWithoutLinkSource(t *testing.T) {
	compiled, err := NewPrincipals()
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	ts, err := NewTrustSources(compiled)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	if _, err := ts.ResolveExternal(context.Background(), "discord", "1", time.Now()); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("no link source = %v, want ErrUnknownPrincipal", err)
	}
}

// TestTrustSourcesResolveExternalRefusesEmptyHalves: a link needs BOTH halves,
// and a blank one is refused rather than matched (ADR 0068 decision 1).
func TestTrustSourcesResolveExternalRefusesEmptyHalves(t *testing.T) {
	source := &linkSource{name: "s", links: map[string]principal.Ref{}}
	ts, err := NewTrustSources(source)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	for _, tc := range []struct{ name, provider, subject string }{
		{"no provider", "", "123456789012345678"},
		{"no subject", "discord", ""},
		{"neither", "", ""},
		{"whitespace only", "  ", "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ts.ResolveExternal(context.Background(), tc.provider, tc.subject, time.Now()); !errors.Is(err, ErrUnknownPrincipal) {
				t.Errorf("an empty link half = %v, want ErrUnknownPrincipal", err)
			}
			if len(source.calls) != 0 {
				t.Errorf("an empty half reached a source: %v", source.calls)
			}
		})
	}
}

// TestFileTrustStoreResolveExternalAnswersFromTheIndex: the store answers a
// declared link with the principal it names, carrying that principal's claims
// and groups — the identity data the authorization that follows needs
// (ADR 0068 decisions 1 and 3).
func TestFileTrustStoreResolveExternalAnswersFromTheIndex(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    claims:
      email: alice@example.com
      team: platform
    groups:
      - group:readers
      - group:moderators
    identities:
      - provider: discord
        subject: "123456789012345678"
`)

	p, err := store.ResolveExternal(context.Background(), "discord", "123456789012345678", time.Now())
	if err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}
	if p.Ref() != principal.MustParse("user:alice") {
		t.Errorf("ResolveExternal = %s, want user:alice", p.Ref())
	}
	if got := p.Claims()["email"]; got != "alice@example.com" {
		t.Errorf("claims[email] = %q, want alice@example.com", got)
	}
	if got := p.Claims()["team"]; got != "platform" {
		t.Errorf("claims[team] = %q, want platform", got)
	}
	if !p.InGroup(principal.MustParse("group:readers")) || !p.InGroup(principal.MustParse("group:moderators")) {
		t.Errorf("groups = %v, want readers and moderators", p.Groups())
	}

	// The provider half is part of the key, and an undeclared subject resolves
	// nothing (ADR 0068 decision 7).
	if _, err := store.ResolveExternal(context.Background(), "gitlab", "123456789012345678", time.Now()); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("same subject on another provider = %v, want ErrUnknownPrincipal", err)
	}
	if _, err := store.ResolveExternal(context.Background(), "discord", "999", time.Now()); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("unknown subject = %v, want ErrUnknownPrincipal", err)
	}
	// A document that failed to load resolves nothing through the index.
	broken := writeTrustStore(t, "principals: [{ref: user:a, identities: [{provider: discord}]}]")
	if _, err := broken.ResolveExternal(context.Background(), "discord", "x", time.Now()); !errors.Is(err, ErrInvalidTrustStore) {
		t.Errorf("ResolveExternal over a malformed document = %v, want ErrInvalidTrustStore", err)
	}
}

// TestTrustSourcesResolveExternalCachesBriefly: a link-resolved principal is
// remembered for ResolvedCacheTTL — the same window a credential-resolved one
// gets — so the claims and groups survive to the authorization that follows,
// and a link revoked in the document is masked by at most that window
// (ADR 0068 decisions 1 and 6).
func TestTrustSourcesResolveExternalCachesBriefly(t *testing.T) {
	source := &linkSource{name: "s", links: map[string]principal.Ref{
		"discord:123456789012345678": principal.MustParse("user:alice"),
	}}
	ts, err := NewTrustSources(source)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	now := time.Now()
	if _, err := ts.ResolveExternal(context.Background(), "discord", "123456789012345678", now); err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}
	if len(source.calls) != 1 {
		t.Fatalf("source calls = %v, want one", source.calls)
	}

	// Inside the window the remembered principal answers, and the source is not
	// consulted again — the point of the cache.
	if _, err := ts.ResolveExternal(context.Background(), "discord", "123456789012345678", now.Add(ResolvedCacheTTL-time.Second)); err != nil {
		t.Fatalf("ResolveExternal inside the window: %v", err)
	}
	if len(source.calls) != 1 {
		t.Errorf("source consulted again inside the window: %v", source.calls)
	}

	// Past the window the source is consulted afresh, so a link revoked on disk
	// takes effect within the TTL rather than being masked by the cache.
	if _, err := ts.ResolveExternal(context.Background(), "discord", "123456789012345678", now.Add(ResolvedCacheTTL+time.Second)); err != nil {
		t.Fatalf("ResolveExternal past the window: %v", err)
	}
	if len(source.calls) != 2 {
		t.Errorf("source calls after expiry = %v, want two", source.calls)
	}
}

// TestTrustSourcesResolveExternalRecordsTheLedger: every link decision is
// recorded — a hit with the principal, a refusal with the link and a reason,
// the mechanism named, and never a credential (ADR 0021 decision 12, ADR 0068
// decisions 1 and 6, ADR 0027 decision 5).
func TestTrustSourcesResolveExternalRecordsTheLedger(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    identities:
      - provider: discord
        subject: "123456789012345678"
`)
	ts, err := NewTrustSources(store)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	now := time.Now()
	if _, err := ts.ResolveExternal(context.Background(), "discord", "123456789012345678", now); err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}
	if _, err := ts.ResolveExternal(context.Background(), "discord", "999", now); !errors.Is(err, ErrUnknownPrincipal) {
		t.Fatalf("unknown link = %v, want ErrUnknownPrincipal", err)
	}

	events := ts.Ledger().Events()
	if len(events) != 2 {
		t.Fatalf("ledger events = %d, want 2", len(events))
	}
	hit, refusal := events[0], events[1]
	if hit.Kind != TrustAuthenticated || hit.Principal != principal.MustParse("user:alice") {
		t.Errorf("hit = %+v, want authenticated user:alice", hit)
	}
	if hit.Scheme != TrustSchemeLink {
		t.Errorf("hit scheme = %q, want %q", hit.Scheme, TrustSchemeLink)
	}
	if hit.Detail != "discord:123456789012345678" {
		t.Errorf("hit detail = %q, want the link it resolved", hit.Detail)
	}
	if refusal.Kind != TrustRefused || !refusal.Principal.IsZero() {
		t.Errorf("refusal = %+v, want refused with no principal", refusal)
	}
	if refusal.Scheme != TrustSchemeLink {
		t.Errorf("refusal scheme = %q, want %q", refusal.Scheme, TrustSchemeLink)
	}
	if !strings.Contains(refusal.Detail, "discord:999") {
		t.Errorf("refusal detail = %q, want it to name the link", refusal.Detail)
	}
	// A refusal for a blank half is legible rather than a bare colon.
	if _, err := ts.ResolveExternal(context.Background(), "discord", "", now); !errors.Is(err, ErrUnknownPrincipal) {
		t.Fatalf("blank subject = %v, want ErrUnknownPrincipal", err)
	}
	last := ts.Ledger().Events()[2]
	if !strings.Contains(last.Detail, "no subject") {
		t.Errorf("blank-half refusal detail = %q, want it to say the subject was missing", last.Detail)
	}
}

// ── OIDC identity provider ──────────────────────────────────────────────

// idp is a fake OIDC provider: a discovery document and a JWKS.
type idp struct {
	srv    *httptest.Server
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
	kid    string
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	p := &idp{rsaKey: rsaKey, ecKey: ecKey, kid: "rsa-1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": p.srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(p.jwks())
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) jwks() map[string]any {
	return map[string]any{"keys": []map[string]any{
		{
			"kty": "RSA", "kid": p.kid, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(p.rsaKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.rsaKey.E)).Bytes()),
		},
		{
			"kty": "EC", "kid": "ec-1", "use": "sig", "alg": "ES256", "crv": "P-256",
			"x": base64.RawURLEncoding.EncodeToString(pad32(p.ecKey.X.Bytes())),
			"y": base64.RawURLEncoding.EncodeToString(pad32(p.ecKey.Y.Bytes())),
		},
	}}
}

func (p *idp) claims(t *testing.T, now time.Time) map[string]any {
	t.Helper()
	return map[string]any{
		"iss":   p.srv.URL,
		"aud":   "navi-client",
		"sub":   "alice",
		"email": "alice@example.com",
		"name":  "Alice",
		"exp":   now.Add(time.Hour).Unix(),
		"iat":   now.Unix(),
	}
}

func (p *idp) signRS256(t *testing.T, claims map[string]any) string {
	t.Helper()
	return signJWT(t, map[string]any{"alg": "RS256", "typ": "JWT", "kid": p.kid}, claims, func(signed []byte) []byte {
		digest := sha256.Sum256(signed)
		sig, err := rsa.SignPKCS1v15(rand.Reader, p.rsaKey, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatalf("SignPKCS1v15: %v", err)
		}
		return sig
	})
}

func (p *idp) signES256(t *testing.T, claims map[string]any) string {
	t.Helper()
	return signJWT(t, map[string]any{"alg": "ES256", "typ": "JWT", "kid": "ec-1"}, claims, func(signed []byte) []byte {
		digest := sha256.Sum256(signed)
		r, s, err := ecdsa.Sign(rand.Reader, p.ecKey, digest[:])
		if err != nil {
			t.Fatalf("ecdsa.Sign: %v", err)
		}
		return append(pad32(r.Bytes()), pad32(s.Bytes())...)
	})
}

// signJWT assembles a compact JWS with the given header and claims.
func signJWT(t *testing.T, header, claims map[string]any, sign func([]byte) []byte) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signed := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	return signed + "." + base64.RawURLEncoding.EncodeToString(sign([]byte(signed)))
}

func pad32(b []byte) []byte {
	if len(b) >= 32 {
		return b
	}
	out := make([]byte, 32)
	copy(out[32-len(b):], b)
	return out
}

func newOIDC(t *testing.T, p *idp, now time.Time) *OIDC {
	t.Helper()
	o, err := NewOIDC(OIDCConfig{
		Issuer:   p.srv.URL,
		Audience: "navi-client",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}
	return o
}

func TestOIDCVerifiesRS256AndDerivesAPrincipal(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	o := newOIDC(t, p, now)

	got, err := o.VerifyToken(context.Background(), p.signRS256(t, p.claims(t, now)), now)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if want := principal.MustParse("user:alice"); got.Ref() != want {
		t.Errorf("Ref = %s, want %s", got.Ref(), want)
	}
	if got.Claims()["email"] != "alice@example.com" {
		t.Errorf("Claims = %v, want email from the token", got.Claims())
	}
	// The provider supplies identity; it supplies no keys and no policy.
	if len(got.Keys()) != 0 {
		t.Errorf("Keys = %d, want none (a token is the credential)", len(got.Keys()))
	}

	// Resolve by reference is not how an OIDC principal is found.
	if _, err := o.Resolve(principal.MustParse("user:alice")); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("Resolve = %v, want ErrUnknownPrincipal", err)
	}
}

func TestOIDCVerifiesES256(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	o := newOIDC(t, p, now)
	if _, err := o.VerifyToken(context.Background(), p.signES256(t, p.claims(t, now)), now); err != nil {
		t.Fatalf("ES256 VerifyToken: %v", err)
	}
}

func TestOIDCRefusesBadTokens(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	o := newOIDC(t, p, now)
	ctx := context.Background()

	// A signature from another key.
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claims := p.claims(t, now)
	foreign := signJWT(t, map[string]any{"alg": "RS256", "kid": p.kid}, claims, func(signed []byte) []byte {
		digest := sha256.Sum256(signed)
		sig, _ := rsa.SignPKCS1v15(rand.Reader, other, crypto.SHA256, digest[:])
		return sig
	})

	// `none` and an HMAC algorithm are refused by name (no algorithm
	// confusion), and a token minted for another audience is not ours.
	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"`+p.srv.URL+`","aud":"navi-client","sub":"x"}`)) + "."

	expired := p.claims(t, now)
	expired["exp"] = now.Add(-2 * time.Hour).Unix()
	wrongAud := p.claims(t, now)
	wrongAud["aud"] = "someone-else"
	wrongIss := p.claims(t, now)
	wrongIss["iss"] = "https://evil.example.com"
	noSubject := p.claims(t, now)
	delete(noSubject, "sub")

	cases := map[string]string{
		"foreign signature": foreign,
		"alg none":          none,
		"not a jws":         "not-a-token",
		"expired":           p.signRS256(t, expired),
		"wrong audience":    p.signRS256(t, wrongAud),
		"wrong issuer":      p.signRS256(t, wrongIss),
		"no subject":        p.signRS256(t, noSubject),
	}
	for name, token := range cases {
		if _, err := o.VerifyToken(ctx, token, now); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s = %v, want ErrUnauthenticated", name, err)
		}
	}
}

func TestOIDCRejectsAlgorithmConfusion(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	o := newOIDC(t, p, now)
	// HS256 signed with the RSA public key's bytes: the classic confusion
	// attack. Refused before any signature work.
	hs := signJWT(t, map[string]any{"alg": "HS256", "kid": p.kid}, p.claims(t, now), func([]byte) []byte { return []byte("sig") })
	if _, err := o.VerifyToken(context.Background(), hs, now); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("HS256 = %v, want ErrUnauthenticated", err)
	}
}

func TestOIDCUnreachableProviderIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	o, err := NewOIDC(OIDCConfig{Issuer: srv.URL, Audience: "navi-client"})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}
	// A syntactically valid token, so verification reaches the key fetch the
	// provider cannot answer.
	token := signJWT(t, map[string]any{"alg": "RS256", "kid": "k"}, map[string]any{"iss": srv.URL, "aud": "navi-client"}, func([]byte) []byte { return []byte("sig") })
	if _, err := o.VerifyToken(context.Background(), token, time.Now()); !errors.Is(err, ErrTrustSource) {
		t.Errorf("unreachable provider = %v, want ErrTrustSource", err)
	}
}

func TestOIDCRequiresIssuerAndAudience(t *testing.T) {
	if _, err := NewOIDC(OIDCConfig{Audience: "x"}); !errors.Is(err, ErrTrustSource) {
		t.Errorf("missing issuer = %v, want ErrTrustSource", err)
	}
	if _, err := NewOIDC(OIDCConfig{Issuer: "https://idp.example.com"}); !errors.Is(err, ErrTrustSource) {
		t.Errorf("missing audience = %v, want ErrTrustSource", err)
	}
}

// oidcLinked builds an OIDC source whose verified tokens resolve through a
// declared link directory (ADR 0068 decision 9).
func oidcLinked(t *testing.T, p *idp, now time.Time, links LinkResolver) *OIDC {
	t.Helper()
	o, err := NewOIDC(OIDCConfig{
		Issuer: p.srv.URL, Audience: "navi-client", Links: links,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}
	return o
}

// oidcLinkStore writes a document whose principal `ref` links the OIDC account
// this provider names with `subject`, and returns the store.
func oidcLinkStore(t *testing.T, p *idp, ref, subject string) *FileTrustStore {
	t.Helper()
	return writeTrustStore(t, fmt.Sprintf(`
principals:
  - ref: %s
    claims:
      team: platform
    groups:
      - group:readers
    identities:
      - provider: "oidc:%s"
        subject: %q
`, ref, p.srv.URL, subject))
}

// TestOIDCLinkedTokenResolvesToTheLinkedPrincipal: with a link directory wired,
// a verified token resolves to the principal the directory links its
// issuer-and-subject to — NOT to a reference minted from the token's claims
// (ADR 0068 decision 9, option (b)). The subject is deliberately opaque, so a
// minted reference would be visibly a different principal.
func TestOIDCLinkedTokenResolvesToTheLinkedPrincipal(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	const subject = "auth0|abc123"
	store := oidcLinkStore(t, p, "user:alice@example.com", subject)
	o := oidcLinked(t, p, now, store)

	claims := p.claims(t, now)
	claims["sub"] = subject
	got, err := o.VerifyToken(context.Background(), p.signRS256(t, claims), now)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if want := principal.MustParse("user:alice@example.com"); got.Ref() != want {
		t.Errorf("Ref = %s, want the LINKED principal %s (a minted reference would be user:%s)", got.Ref(), want, subject)
	}
	// The token supplies the claims; the directory supplies the membership.
	if got.Claims()["email"] != "alice@example.com" {
		t.Errorf("claims = %v, want the token's claims", got.Claims())
	}
	if !got.InGroup(principal.MustParse("group:readers")) {
		t.Errorf("groups = %v, want the directory's membership", got.Groups())
	}
	if len(got.Keys()) != 0 {
		t.Errorf("Keys = %d, want none (a token is the credential)", len(got.Keys()))
	}

	// The link namespace is this source's own issuer, so the source answers it
	// and refuses a link that is not its own.
	if got, err := o.ResolveExternal(context.Background(), "oidc:"+p.srv.URL, subject, now); err != nil || got.Ref() != principal.MustParse("user:alice@example.com") {
		t.Errorf("ResolveExternal through the source = %v, %v", got, err)
	}
	if _, err := o.ResolveExternal(context.Background(), "github", subject, now); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("a foreign provider = %v, want ErrUnknownPrincipal", err)
	}
}

// TestOIDCLinkedTokenWithoutALinkResolvesNothing: a verified token whose
// account no link declares resolves to NOTHING — fail closed, never a minted
// reference (ADR 0068 decisions 6 and 9) — and a subject linked on ANOTHER
// provider is still unlinked, because the provider half is part of the key.
func TestOIDCLinkedTokenWithoutALinkResolvesNothing(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	ctx := context.Background()

	// A directory that carries the principal but links no OIDC account.
	noLink := writeTrustStore(t, `
principals:
  - ref: user:alice@example.com
`)
	o := oidcLinked(t, p, now, noLink)
	if _, err := o.VerifyToken(ctx, p.signRS256(t, p.claims(t, now)), now); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("an unlinked OIDC account = %v, want ErrUnauthenticated", err)
	}

	// A directory that links the subject on ANOTHER provider.
	otherProvider := writeTrustStore(t, `
principals:
  - ref: user:alice@example.com
    identities:
      - provider: github
        subject: alice
`)
	o = oidcLinked(t, p, now, otherProvider)
	if _, err := o.VerifyToken(ctx, p.signRS256(t, p.claims(t, now)), now); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("a subject linked on another provider = %v, want ErrUnauthenticated", err)
	}

	// A source declared with NO directory knows no links of its own and says
	// so, rather than minting one from the claim...
	unlinked := newOIDC(t, p, now)
	if _, err := unlinked.ResolveExternal(ctx, "oidc:"+p.srv.URL, "alice", now); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("a source with no directory = %v, want ErrUnknownPrincipal", err)
	}
	// ...and still mints a principal from the token's claim, exactly as it did
	// before links existed (the opt-in shape of ADR 0068 decision 4).
	if got, err := unlinked.VerifyToken(ctx, p.signRS256(t, p.claims(t, now)), now); err != nil || got.Ref() != principal.MustParse("user:alice") {
		t.Errorf("an unlinked source = %v, %v, want the minted user:alice", got, err)
	}
}

// TestTrustSourcesLinkCacheCannotMaskARemoval: the stage-2 link cache answers
// inside ResolvedCacheTTL and no longer, so a link removed from the document
// takes effect within the store's reload window plus at most that cache window
// — the cache bounds the staleness, it never extends it indefinitely
// (ADR 0068 decisions 1 and 6).
func TestTrustSourcesLinkCacheCannotMaskARemoval(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "trust.yaml")
	write := func(withLink bool) {
		t.Helper()
		link := ""
		if withLink {
			link = "    identities:\n      - provider: discord\n        subject: \"123456789012345678\"\n"
		}
		if err := os.WriteFile(path, []byte("principals:\n  - ref: user:alice\n"+link), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(true)
	store, err := NewFileTrustStore(FileTrustStoreConfig{
		Path: path, ReloadTTL: 10 * time.Second, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewFileTrustStore: %v", err)
	}
	ts, err := NewTrustSources(store)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	ctx := context.Background()
	if _, err := ts.ResolveExternal(ctx, "discord", "123456789012345678", now); err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}

	write(false)
	// Inside the cache window the remembered principal still answers: the
	// removal is masked, and only for this long.
	if _, err := ts.ResolveExternal(ctx, "discord", "123456789012345678", now.Add(ResolvedCacheTTL-time.Second)); err != nil {
		t.Errorf("inside the cache window = %v, want the remembered principal", err)
	}
	// Past the cache window the store is consulted afresh and re-reads, so the
	// removal is visible: the cache cannot mask it beyond its TTL.
	if _, err := ts.ResolveExternal(ctx, "discord", "123456789012345678", now.Add(ResolvedCacheTTL+time.Second)); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("past the cache window a removed link = %v, want ErrUnknownPrincipal", err)
	}
}

func TestNaviDeclaresTrustSources(t *testing.T) {
	ref := principal.MustParse("service:relay")
	p, err := NewPrincipal(ref)
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	compiled, err := NewPrincipals(p)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}

	n := New("trust-test", WithTrustSource(compiled))
	if n.Trust() == nil {
		t.Fatal("a declared trust source was not compiled into the navi")
	}
	if _, err := n.Trust().Resolve(ref); err != nil {
		t.Errorf("Resolve through the navi's trust set: %v", err)
	}

	// A nil declaration is refused rather than silently skipped.
	if err := New("trust-bad", WithTrustSource(nil)).Validate(); err == nil {
		t.Fatal("a nil trust source must fail validation")
	}

	// A navi that declares none has an empty (fail-closed) set, not a nil one.
	bare := New("trust-bare")
	if bare.Trust() == nil {
		t.Fatal("the compiled trust set is always present")
	}
	if _, err := bare.Trust().Resolve(ref); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("empty trust set = %v, want ErrUnknownPrincipal", err)
	}
}

// ── claims and groups on a principal ────────────────────────────────────

func TestResolvedPrincipalCarriesClaimsAndGroups(t *testing.T) {
	ref := principal.MustParse("user:alice")
	eng := principal.MustParse("group:eng")
	claims := map[string]string{"email": "alice@example.com"}
	p, err := NewResolvedPrincipal(ref, claims, []principal.Ref{eng})
	if err != nil {
		t.Fatalf("NewResolvedPrincipal: %v", err)
	}
	if p.Claims()["email"] != "alice@example.com" {
		t.Errorf("Claims = %v", p.Claims())
	}
	if !p.InGroup(eng) || p.InGroup(principal.MustParse("group:ops")) {
		t.Errorf("Groups = %v, want only %s", p.Groups(), eng)
	}

	// The identity data is not aliased: mutating the input or the output
	// cannot change the principal.
	claims["email"] = "mallory@example.com"
	got := p.Claims()
	got["email"] = "mallory@example.com"
	if p.Claims()["email"] != "alice@example.com" {
		t.Error("claims were aliased")
	}

	if _, err := NewResolvedPrincipal(ref, nil, []principal.Ref{{}}); !errors.Is(err, ErrInvalidPrincipal) {
		t.Errorf("zero group = %v, want ErrInvalidPrincipal", err)
	}
}

// ── the portal seam ─────────────────────────────────────────────────────

func TestPortalAuthenticatorResolvesCredentials(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	ref := principal.MustParse("service:cli")
	pub, priv := keypair(t)
	key, err := NewEd25519Key("k1", pub)
	if err != nil {
		t.Fatalf("NewEd25519Key: %v", err)
	}
	who, err := NewPrincipal(ref, key)
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	compiled, err := NewPrincipals(who)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	trust, err := NewTrustSources(compiled)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	auth := NewPortalAuthenticator(trust)

	message := []byte("POST\n/portal/control\n1\nabc")
	cred := portal.Credential{
		Scheme: portal.SchemeEd25519, Principal: ref, KeyID: "k1",
		Message: message, Proof: ed25519.Sign(priv, message), Now: now,
	}
	got, err := auth.Authenticate(ctx, cred)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got != ref {
		t.Errorf("principal = %s, want %s", got, ref)
	}

	bad := cred
	bad.Proof = ed25519.Sign(priv, []byte("another message"))
	if _, err := auth.Authenticate(ctx, bad); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("bad signature = %v, want ErrUnauthenticated", err)
	}

	absent := cred
	absent.Principal = principal.MustParse("service:absent")
	if _, err := auth.Authenticate(ctx, absent); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("unknown principal = %v, want ErrUnauthenticated", err)
	}

	// No credential, an unknown scheme, and a nil trust set are all refused.
	if _, err := auth.Authenticate(ctx, portal.Credential{Now: now}); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("no credential = %v, want ErrUnauthenticated", err)
	}
	if _, err := auth.Authenticate(ctx, portal.Credential{Scheme: "kerberos", Now: now}); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("unknown scheme = %v, want ErrUnauthenticated", err)
	}
	if _, err := NewPortalAuthenticator(nil).Authenticate(ctx, cred); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("nil trust set = %v, want ErrUnauthenticated", err)
	}
}

func TestPortalAuthenticatorVerifiesBearerTokens(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	p := newIDP(t)
	trust, err := NewTrustSources(newOIDC(t, p, now))
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}
	auth := NewPortalAuthenticator(trust)

	got, err := auth.Authenticate(ctx, portal.Credential{
		Scheme: portal.SchemeBearer, Token: p.signRS256(t, p.claims(t, now)), Now: now,
	})
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if want := principal.MustParse("user:alice"); got != want {
		t.Errorf("principal = %s, want %s", got, want)
	}

	if _, err := auth.Authenticate(ctx, portal.Credential{Scheme: portal.SchemeBearer, Token: "not-a-token", Now: now}); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("bad token = %v, want ErrUnauthenticated", err)
	}
}

// depsPortal records the Deps the navi hands a portal at Start, delegating the
// rest of the portal contract to the shared fakePortal.
type depsPortal struct {
	*fakePortal
	deps portal.Deps
}

func (p *depsPortal) Start(ctx context.Context, deps portal.Deps) error {
	p.deps = deps
	return p.fakePortal.Start(ctx, deps)
}

// TestNaviWiresPortalAuthenticator pins the seam NAVI-402 consumes: the
// composition root hands every portal an authenticator backed by the declared
// trust sources.
func TestNaviWiresPortalAuthenticator(t *testing.T) {
	ref := principal.MustParse("service:relay")
	who, err := NewPrincipal(ref)
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	compiled, err := NewPrincipals(who)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	trust, err := NewTrustSources(compiled)
	if err != nil {
		t.Fatalf("NewTrustSources: %v", err)
	}

	p := &depsPortal{fakePortal: newFakePortal(":0")}
	n := New("auth-wired", WithDefaultModel("ollama"), WithTrustSource(trust))
	if err := n.Models.Add(model.Provider{Name: "ollama", Model: "qwen3.8:27b"}); err != nil {
		t.Fatal(err)
	}
	if err := n.Portals.Add(p); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	waitFor(t, p.started, "portal start")

	if p.deps.Authenticator == nil {
		t.Fatal("the navi wired no portal authenticator")
	}

	// The wired authenticator resolves through the declared trust source: no
	// credential is refused, and an Ed25519 claim for a compiled principal
	// with a bad proof is refused too.
	if _, err := p.deps.Authenticator.Authenticate(ctx, portal.Credential{}); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("no credential = %v, want ErrUnauthenticated", err)
	}
	if _, err := p.deps.Authenticator.Authenticate(ctx, portal.Credential{
		Scheme: portal.SchemeEd25519, Principal: ref, KeyID: "absent",
	}); !errors.Is(err, portal.ErrUnauthenticated) {
		t.Errorf("unproven claim = %v, want ErrUnauthenticated", err)
	}

	cancel()
	<-done
}

// ── groups and policy bundles (ADR 0060 decisions 1 and 2a) ─────────────

// TestFileTrustStoreGroupMembershipIsTransitive: a group's members are
// principals or other groups, and membership is the transitive closure — a
// principal in the deepest group belongs to it AND to every group that reaches
// it (ADR 0060 decision 1).
func TestFileTrustStoreGroupMembershipIsTransitive(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    groups: [group:B]
  - ref: user:bob
  - ref: user:carol
groups:
  group:B:
    members: [user:bob, group:C]
  group:C:
    members: [user:carol]
`)

	carol, err := store.Resolve(principal.MustParse("user:carol"))
	if err != nil {
		t.Fatalf("Resolve carol: %v", err)
	}
	// carol is a direct member of C, and C is a member of B, so carol is in
	// both — the closure reaches upward.
	if !carol.InGroup(principal.MustParse("group:C")) || !carol.InGroup(principal.MustParse("group:B")) {
		t.Errorf("carol groups = %v, want group:C and group:B", carol.Groups())
	}
	if got := len(carol.Groups()); got != 2 {
		t.Errorf("carol groups = %d, want 2 (no duplicates)", got)
	}

	bob, err := store.Resolve(principal.MustParse("user:bob"))
	if err != nil {
		t.Fatalf("Resolve bob: %v", err)
	}
	if !bob.InGroup(principal.MustParse("group:B")) || bob.InGroup(principal.MustParse("group:C")) {
		t.Errorf("bob groups = %v, want only group:B", bob.Groups())
	}

	alice, err := store.Resolve(principal.MustParse("user:alice"))
	if err != nil {
		t.Fatalf("Resolve alice: %v", err)
	}
	if !alice.InGroup(principal.MustParse("group:B")) || alice.InGroup(principal.MustParse("group:C")) {
		t.Errorf("alice groups = %v, want only group:B (membership does not flow downward)", alice.Groups())
	}
}

// TestFileTrustStoreRefusesGroupCycle: a cycle among the groups the document
// DEFINES — including a group that names itself — is a load error, not a hang
// (ADR 0060 decision 1).
func TestFileTrustStoreRefusesGroupCycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"two-group cycle", `
principals:
  - ref: user:alice
groups:
  group:A:
    members: [group:B]
  group:B:
    members: [group:A]
`},
		{"self cycle", `
principals:
  - ref: user:alice
groups:
  group:S:
    members: [group:S]
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := writeTrustStore(t, tc.doc)
			_, err := store.Resolve(principal.MustParse("user:alice"))
			if !errors.Is(err, ErrInvalidTrustStore) {
				t.Fatalf("cyclic group load = %v, want ErrInvalidTrustStore", err)
			}
			if !strings.Contains(err.Error(), "cyclic") {
				t.Errorf("error %q does not name the cycle", err)
			}
		})
	}
}

// TestFileTrustStoreFlatMembershipUnchanged: a document with no `groups:`
// section — membership written only on each principal — resolves exactly as it
// always has, and a principal may name a group the document never defines (a
// leaf reference).
func TestFileTrustStoreFlatMembershipUnchanged(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: service:relay
    claims:
      team: infra
    groups:
      - group:eng
`)
	p, err := store.Resolve(principal.MustParse("service:relay"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if p.Claims()["team"] != "infra" {
		t.Errorf("claims = %v, want team=infra", p.Claims())
	}
	if !p.InGroup(principal.MustParse("group:eng")) {
		t.Errorf("groups = %v, want group:eng", p.Groups())
	}
	if got := len(p.Groups()); got != 1 {
		t.Errorf("groups = %d, want exactly 1", got)
	}
	if len(p.Policies()) != 0 {
		t.Errorf("policies = %v, want none", p.Policies())
	}
	// A group the document never defines has no entry.
	if _, err := store.Group(principal.MustParse("group:eng")); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("undefined group lookup = %v, want ErrUnknownPrincipal", err)
	}
}

// TestFileTrustStoreSurfacesPolicyBundles: a `policies:` list on a principal
// entry attaches bundles to the resolved principal, and a bundle attached to a
// group propagates to every transitive member (ADR 0060 decision 2a).
func TestFileTrustStoreSurfacesPolicyBundles(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    policies: [reader]
    groups: [group:B]
  - ref: user:carol
groups:
  group:B:
    members: [group:C]
    policies: [operator-full]
  group:C:
    members: [user:carol]
    policies: [auditor]
`)

	alice, err := store.Resolve(principal.MustParse("user:alice"))
	if err != nil {
		t.Fatalf("Resolve alice: %v", err)
	}
	// The principal's own bundle unions with the group's, in a deterministic
	// order.
	if got := alice.Policies(); !trustEqualStrings(got, []string{"operator-full", "reader"}) {
		t.Errorf("alice policies = %v, want [operator-full reader]", got)
	}

	// carol is in C, which is in B: she carries C's bundle and B's.
	carol, err := store.Resolve(principal.MustParse("user:carol"))
	if err != nil {
		t.Fatalf("Resolve carol: %v", err)
	}
	if got := carol.Policies(); !trustEqualStrings(got, []string{"auditor", "operator-full"}) {
		t.Errorf("carol policies = %v, want [auditor operator-full]", got)
	}

	// The identity data is not aliased: mutating the returned slice cannot
	// change the principal.
	got := alice.Policies()
	if len(got) > 0 {
		got[0] = "tampered"
	}
	if again := alice.Policies(); !trustEqualStrings(again, []string{"operator-full", "reader"}) {
		t.Errorf("policies were aliased: %v", again)
	}
}

// TestFileTrustStoreGroupLookup: the store answers a defined group's entry —
// its direct members, the groups it is itself a member of, and its own bundle
// attachments (ADR 0060 decisions 1 and 2a).
func TestFileTrustStoreGroupLookup(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
groups:
  group:B:
    members: [user:bob, group:C]
    policies: [operator-full]
  group:C:
    members: [user:carol]
`)

	g, err := store.Group(principal.MustParse("group:B"))
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	if g.Ref() != principal.MustParse("group:B") {
		t.Errorf("Ref = %s, want group:B", g.Ref())
	}
	if got := len(g.Members()); got != 2 {
		t.Errorf("Members = %v, want 2", g.Members())
	}
	if got := g.Policies(); !trustEqualStrings(got, []string{"operator-full"}) {
		t.Errorf("Policies = %v, want [operator-full]", got)
	}
	if len(g.Groups()) != 0 {
		t.Errorf("Groups = %v, want none (B has no ancestor)", g.Groups())
	}

	c, err := store.Group(principal.MustParse("group:C"))
	if err != nil {
		t.Fatalf("Group C: %v", err)
	}
	// C is a member of B, so B is C's ancestor.
	if got := c.Groups(); len(got) != 1 || got[0] != principal.MustParse("group:B") {
		t.Errorf("C groups = %v, want [group:B]", got)
	}

	if _, err := store.Group(principal.MustParse("group:absent")); !errors.Is(err, ErrUnknownPrincipal) {
		t.Errorf("absent group = %v, want ErrUnknownPrincipal", err)
	}
}

// TestFileTrustStoreRefusesMalformedGroups: a group key that is not a group
// reference, a member that is not a reference, and an empty bundle name are
// all load errors (ADR 0060 decisions 1 and 2a).
func TestFileTrustStoreRefusesMalformedGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"non-group key", `
principals:
  - ref: user:alice
groups:
  user:alice:
    members: [user:bob]
`},
		{"malformed member", `
principals:
  - ref: user:alice
groups:
  group:B:
    members: ["not a ref"]
`},
		{"empty bundle name", `
principals:
  - ref: user:alice
groups:
  group:B:
    members: [user:bob]
    policies: ["  "]
`},
		{"empty principal bundle name", `
principals:
  - ref: user:alice
    policies: [""]
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := writeTrustStore(t, tc.doc)
			if _, err := store.Resolve(principal.MustParse("user:alice")); !errors.Is(err, ErrInvalidTrustStore) {
				t.Fatalf("load = %v, want ErrInvalidTrustStore", err)
			}
		})
	}
}

// TestFileTrustStoreGroupClosureIsDeterministic: a diamond (two groups sharing
// a member) yields a deduplicated closure in a stable order, so a reload does
// not churn a principal's membership list.
func TestFileTrustStoreGroupClosureIsDeterministic(t *testing.T) {
	doc := `
principals:
  - ref: user:x
groups:
  group:all:
    members: [group:a, group:b]
  group:a:
    members: [user:x]
  group:b:
    members: [user:x]
`
	first, err := writeTrustStore(t, doc).Resolve(principal.MustParse("user:x"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	got := first.Groups()
	if len(got) != 3 {
		t.Fatalf("groups = %v, want 3 (deduplicated)", got)
	}
	want := []string{"group:a", "group:all", "group:b"}
	for i, g := range got {
		if g.String() != want[i] {
			t.Errorf("groups[%d] = %s, want %s (deterministic order)", i, g, want[i])
		}
	}
	second, err := writeTrustStore(t, doc).Resolve(principal.MustParse("user:x"))
	if err != nil {
		t.Fatalf("Resolve again: %v", err)
	}
	if fmt.Sprint(second.Groups()) != fmt.Sprint(got) {
		t.Errorf("membership changed across reloads: %v vs %v", second.Groups(), got)
	}
}

// TestFileTrustStoreIdentitiesResolveBesideGroups: the external-identity links
// (NAVI-941) keep resolving in a document that also declares groups and
// policies.
func TestFileTrustStoreIdentitiesResolveBesideGroups(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    groups: [group:B]
    identities:
      - provider: discord
        subject: "123456789012345678"
groups:
  group:B:
    members: [user:bob]
    policies: [reader]
`)
	p, err := store.ResolveExternal(context.Background(), "discord", "123456789012345678", time.Now())
	if err != nil {
		t.Fatalf("ResolveExternal: %v", err)
	}
	if p.Ref() != principal.MustParse("user:alice") {
		t.Errorf("ResolveExternal = %s, want user:alice", p.Ref())
	}
	if !p.InGroup(principal.MustParse("group:B")) {
		t.Errorf("groups = %v, want group:B", p.Groups())
	}
	if got := p.Policies(); !trustEqualStrings(got, []string{"reader"}) {
		t.Errorf("policies = %v, want [reader] (the group's bundle)", got)
	}
}

// TestOIDCLinkedTokenCarriesTheLinkedPolicies: the OIDC unification path
// (ADR 0068 decision 9) must carry the linked principal's policy bundles, not
// just its groups, or an OIDC-authenticated principal silently loses them.
func TestOIDCLinkedTokenCarriesTheLinkedPolicies(t *testing.T) {
	now := time.Now().UTC()
	p := newIDP(t)
	const subject = "auth0|abc123"
	store := writeTrustStore(t, fmt.Sprintf(`
principals:
  - ref: user:alice@example.com
    groups: [group:readers]
    policies: [reader]
    identities:
      - provider: "oidc:%s"
        subject: %q
groups:
  group:readers:
    members: [user:alice@example.com]
    policies: [auditor]
`, p.srv.URL, subject))
	o := oidcLinked(t, p, now, store)

	claims := p.claims(t, now)
	claims["sub"] = subject
	got, err := o.VerifyToken(context.Background(), p.signRS256(t, claims), now)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if want := principal.MustParse("user:alice@example.com"); got.Ref() != want {
		t.Errorf("Ref = %s, want the linked principal %s", got.Ref(), want)
	}
	if want := []string{"auditor", "reader"}; !trustEqualStrings(got.Policies(), want) {
		t.Errorf("policies = %v, want %v (the linked principal's bundles)", got.Policies(), want)
	}
}

// trustEqualStrings reports whether two string slices are equal element by element.
func trustEqualStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
