package navi

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// This file is the RUNTIME half of ADR 0060 (decisions 2, 5, 6 and 8): where
// the policy DOCUMENT comes from at runtime, how it is re-read, and what
// happens when a read or a reload is refused.
//
// It is deliberately split from the loader (policydocload.go) and the engine
// (policyengine.go), which are both pure. Here is the only place in the
// policy path that touches the world: the store reads bytes, the loader turns
// bytes into a compiled document, and the engine turns a compiled document and
// a resolved principal into a Decision. Nothing downstream of this file can
// perform I/O, so every rule below is testable on its own.
//
// Three properties are load-bearing:
//
//   - FAIL CLOSED, NEVER ALLOW-ALL. A store declared but never loaded, a
//     document that is empty, and a reload that is refused all leave the navi
//     with ZERO TRUST (NewPolicyEngine(nil)): a principal holds nothing until a
//     statement grants it (ADR 0060 decision 2). There is no "permit unless".
//
//   - THE LAST VALID DOCUMENT STAYS IN FORCE. A reload that fails to parse or
//     fails the ceiling clamp is refused LOUDLY (an Error log naming the
//     store's path and the reason) and the previously compiled document keeps
//     answering. A broken edit never opens the navi up and never closes it
//     down.
//
//   - THE CHANGE APPLIES FROM THE NEXT DECISION. The engine is immutable per
//     document, so a Decision already returned is never retroactively
//     refused; a revocation is narrowing, and it lands on the first decision
//     taken after the re-read (ADR 0060 decision 8).
//
// The navi READS this store and never writes it. Trust and policy mutation is
// never a tool (ADR 0060 decision 6, ADR 0042 decision 11): this file adds no
// tool, no portal write, and no CLI path.

// Policy-store errors. Callers test with errors.Is.
var (
	// ErrPolicyStore is a policy store that is misconfigured or cannot be
	// read. It is distinct from a document that is INVALID: the store could
	// not answer, rather than answering with something unusable.
	ErrPolicyStore = errors.New("navi: policy store unavailable")
	// ErrInvalidPolicyDocument is a policy document that does not parse or
	// does not survive the ceiling clamp. It names the category a refusal is
	// logged under.
	ErrInvalidPolicyDocument = errors.New("navi: invalid policy document")
)

// DefaultPolicyStoreReloadTTL is how long a loaded policy document is reused.
// Zero would re-read on every decision; this bounds the read rate while
// keeping a revocation's effect bounded by the TTL (ADR 0060 decision 8). It
// mirrors DefaultTrustStoreReloadTTL — the two stores are re-read on the same
// cadence so an operator reasons about one number.
const DefaultPolicyStoreReloadTTL = 30 * time.Second

// PolicyStore is a source of policy-document BYTES (ADR 0060 decision 6). It
// is the same shape as TrustSource: a declared source whose contents are
// resolved at runtime, so a database- or KV-backed policy store implements
// this interface and the file-backed FilePolicyStore is one form of it.
//
// It is a pure READER and cannot compile: only the navi holds the compiled
// capability surface a document is clamped against (ADR 0060 decision 5), so
// the store hands out bytes and the navi compiles them.
type PolicyStore interface {
	// Document returns the policy document as written, re-reading it when
	// its cache is stale. now is the instant the decision is being made.
	Document(now time.Time) ([]byte, error)
}

// FilePolicyStoreConfig configures a file-backed policy store (ADR 0060
// decision 6): a policy document read from disk and re-read so a revocation
// narrows what is permitted at runtime.
type FilePolicyStoreConfig struct {
	// Path is the ADR 0008 reference: an environment variable name whose
	// value is the document path, else the path itself.
	Path string
	// ReloadTTL bounds how often the document is re-read. Default
	// DefaultPolicyStoreReloadTTL. A shorter TTL narrows a revocation
	// sooner.
	ReloadTTL time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// FilePolicyStore is a policy store backed by a document on disk. The
// document is the IAM-shaped policy of ADR 0060 decision 2a/3; it is not a
// secret, but it is an authority, so its path is a reference (an environment
// variable name or a path) resolved at runtime like every other ADR 0008
// reference.
//
// A missing or unreadable file is a runtime refusal rather than an assembly
// failure: the navi keeps serving with the last valid document it compiled, or
// with zero trust if it never compiled one. A navi that cannot read its policy
// must not stop running — it must stop PERMITTING.
type FilePolicyStore struct {
	ref       string
	reloadTTL time.Duration
	now       func() time.Time

	mu       sync.Mutex
	data     []byte
	loadedAt time.Time
	loaded   bool
}

// NewFilePolicyStore builds a file-backed policy store. Path is required; the
// document itself is read at decision time, so a missing file is a runtime
// refusal rather than an assembly failure.
func NewFilePolicyStore(cfg FilePolicyStoreConfig) (*FilePolicyStore, error) {
	ref := strings.TrimSpace(cfg.Path)
	if ref == "" {
		return nil, fmt.Errorf("%w: policy store path is required", ErrPolicyStore)
	}
	s := &FilePolicyStore{ref: ref, reloadTTL: cfg.ReloadTTL, now: cfg.Now}
	if s.reloadTTL == 0 {
		s.reloadTTL = DefaultPolicyStoreReloadTTL
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Path reports the resolved document path, so a running navi can say where its
// policy came from.
func (s *FilePolicyStore) Path() string { return resolvePathRef(s.ref) }

// Document implements PolicyStore: it returns the document, re-reading it when
// the cache is stale. The bytes are copied out, so a caller cannot mutate the
// cache. A read failure is wrapped in ErrPolicyStore and leaves the cache
// untouched — a transient unreadable file does not discard the last document
// the navi read, and the runtime above keeps the last document it compiled.
func (s *FilePolicyStore) Document(now time.Time) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded && now.Sub(s.loadedAt) < s.reloadTTL {
		return append([]byte(nil), s.data...), nil
	}
	path := resolvePathRef(s.ref)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrPolicyStore, path, err)
	}
	s.data, s.loadedAt, s.loaded = data, now, true
	return append([]byte(nil), data...), nil
}

// ── the last-valid runtime ──────────────────────────────────────────────

// policyRuntime owns the last valid document the navi compiled (ADR 0060
// decisions 2 and 8). It is the one place the policy path performs I/O, and it
// is safe for concurrent use: the mutex guards the engine and the last
// attempted bytes, so two decisions racing a reload compile the new document
// once rather than twice.
//
// The engine it hands out is IMMUTABLE (NewPolicyEngine holds a compiled
// document and nothing else), so a Decision already returned stands: a
// revocation takes effect from the NEXT decision, never retroactively.
type policyRuntime struct {
	source  PolicyStore
	compile func([]byte) (*CompiledDocument, error)
	log     *slog.Logger
	now     func() time.Time

	mu sync.Mutex
	// engine is the last VALID document's engine, or nil when none ever
	// compiled — which is zero trust, not "no decision".
	engine *PolicyEngine
	// attempted is the last byte sequence this runtime compiled or refused,
	// so a document that does not change is not recompiled (and a refusal is
	// not logged) on every decision.
	attempted []byte
	// seen reports whether attempted has been set at all: an empty document
	// is a legal zero-trust document, so "no bytes" and "empty bytes" must
	// not be confused.
	seen bool
}

// newPolicyRuntime builds the runtime over a source. compile is the navi's
// loader (Navi.LoadPolicyDocument), so the runtime cannot compile a document
// without the compiled surface the clamp needs. A nil logger falls back to
// slog.Default(), so a refusal is always recorded somewhere.
func newPolicyRuntime(source PolicyStore, compile func([]byte) (*CompiledDocument, error), log *slog.Logger, now func() time.Time) *policyRuntime {
	if log == nil {
		log = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &policyRuntime{source: source, compile: compile, log: log, now: now}
}

// engineNow returns the engine the next decision must be evaluated against
// (ADR 0060 decision 8): the current document's engine, reloading it when the
// store says the bytes are stale. It NEVER returns nil — a navi with no valid
// document gets the zero-trust engine, which denies everything — so every
// failure mode here is fail closed.
func (r *policyRuntime) engineNow() *PolicyEngine {
	r.mu.Lock()
	defer r.mu.Unlock()

	data, err := r.source.Document(r.now())
	if err != nil {
		// The store could not answer. Keep the last valid document in force
		// (zero trust if there never was one) and say so loudly: a policy the
		// navi cannot read is an operator problem, not a silent downgrade.
		r.log.Error("policy document unreadable; keeping the last valid policy",
			"err", err)
		return r.current()
	}
	if r.seen && bytes.Equal(data, r.attempted) {
		// The document has not changed since the last attempt, valid or
		// refused. Recompiling would be wasted work and, for a refused
		// document, would repeat the same error on every decision.
		return r.current()
	}

	doc, cerr := r.compile(data)
	if cerr != nil {
		// A reload that fails validation is refused and the PREVIOUS valid
		// document keeps answering. The refusal is loud, and the bytes are
		// remembered so it is logged once rather than per decision.
		r.log.Error("policy document refused; keeping the last valid policy",
			"err", fmt.Errorf("%w: %w", ErrInvalidPolicyDocument, cerr))
		r.attempted, r.seen = data, true
		return r.current()
	}

	r.engine = NewPolicyEngine(doc)
	r.attempted, r.seen = data, true
	r.log.Info("policy document reloaded")
	return r.engine
}

// current returns the engine in force: the last valid document's, or the
// zero-trust engine when nothing valid has ever compiled.
func (r *policyRuntime) current() *PolicyEngine {
	if r.engine == nil {
		return NewPolicyEngine(nil)
	}
	return r.engine
}

// assemblePolicyStore builds the runtime policy-document store at assembly
// (ADR 0060 decisions 2 and 6). A nil declaration is a configuration error
// reported the way every other assembly failure is; a declared store is wired
// to the navi's own loader, so the runtime compiles each reload against the
// compiled ceiling the loader clamps to (decision 5).
//
// The loader is called through Navi.LoadPolicyDocument, so the compile the
// runtime performs is exactly the compile an author can perform by hand — there
// is one definition of what "a valid document" means, and the runtime cannot
// accept a document the loader would refuse.
func (n *Navi) assemblePolicyStore() error {
	if n.policyDocs == nil {
		return nil
	}
	n.policyRuntime = newPolicyRuntime(n.policyDocs, n.LoadPolicyDocument, n.log, n.policyClock)
	return nil
}
