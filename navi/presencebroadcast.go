package navi

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// This file is the navi half of relay discovery (NAVI-752; ADR 0042 decisions
// 1-2, ADR 0059 decision 5): what a navi BROADCASTS to its relays, and when.
//
// ADR 0042 decision 1 is the shape: discovery is a query the relay answers
// from navi-PUSHED answers, so the push is what keeps the common path warm —
// "on connect a navi pushes its assertion; a navi whose policy changes pushes
// an update". The assertion itself (PresenceAssertion, NewPresenceAssertion)
// and the wire that carries it (peerLink.pushAssertion) already existed
// (NAVI-412); what was missing was the SECOND half of decision 1 — the update
// on a policy change — and the permissions an assertion advertises.
//
// Two boundaries this file keeps deliberately:
//
//   - The relay is a FORWARDER, not a trust authority (ADR 0024 decision 5).
//     What a navi pushes is a signed, opaque blob the relay stores and hands
//     back byte-identical; nothing here asks the relay to decide anything, and
//     nothing here trusts an answer the relay supplies.
//
//   - Navis never write the hub's peers.yaml. The assertion is the ONLY
//     channel by which a navi announces itself (NAVI-752 scope): the hub learns
//     a navi by verifying a pushed assertion against its OWN pinned trust
//     store, never by reading a file a navi wrote. There is no such write path
//     here and none is added.
//
// The permissions an assertion carries are ADVERTISED, not authoritative. ADR
// 0042 decision 2 lists "the permissions it advertises" as part of the
// assertion, and decision 5 says what they are worth: being listed is not
// permission. A receiving navi authorizes an arriving request against its OWN
// compiled policy (ADR 0042 decision 5), so what is advertised here can never
// grant anything at the receiver — it is a hint a querier may use to decide
// whether a peer is worth talking to at all.
//
// The one shape decision 5 does make load-bearing is the relay's: it holds a
// LABEL, not a rule (ADR 0042 decision 6). So what is advertised is the
// navi's OWN declared vocabulary — the capabilities it compiled from its
// declarations — and never a resolved decision about some other principal. A
// navi that advertised a resolved grant table would be handing the relay a
// rule to hold, which is exactly what decision 6 refuses.

// DefaultPresenceRefreshInterval is how often a running peer link checks
// whether what it advertises has changed and re-pushes its presence when it
// has (NAVI-752; ADR 0042 decision 1).
//
// It is deliberately the SAME number as DefaultPolicyStoreReloadTTL, so an
// operator reasons about one cadence: the runtime policy document is re-read on
// the store's TTL, and the assertion that advertises the navi's surface is
// re-pushed on the same beat. A navi with no policy store declared never sees
// its advertised set change (its compiled declarations are fixed at assembly),
// so the check costs a string comparison and nothing else.
const DefaultPresenceRefreshInterval = DefaultPolicyStoreReloadTTL

// presencePermissionCeiling bounds how many capabilities an assertion
// advertises. A navi whose declared surface is larger than this advertises the
// first N in a stable order plus a single marker, so the assertion stays well
// inside the relay's MaxAssertionSize (8 KiB) instead of being refused at the
// relay for being too large. The marker says "there are more" rather than
// silently truncating a list a reader would take as complete.
const presencePermissionCeiling = 64

// presencePermissionMore is the marker appended when the advertised set was
// truncated at presencePermissionCeiling. It is NOT a capability the navi
// holds (there is no such verb); it is an honesty marker on a list, which is
// why it is spelled as a bare token rather than as a capability string.
const presencePermissionMore = "*more*"

// declaredSurface reports the capability set this navi DECLARES: the facts it
// states about ITSELF — every declared tool (`call:<tool>`), every operation of a
// service it serves (`call:<svc>.<op>`, ADR 0064 decision 3), every topic it
// joins (`pub:`/`sub:`, ADR 0070), and every peer it may send to (`send:<ref>`).
// It is the navi's compiled vocabulary, bounded by what the binary built.
func (n *Navi) declaredSurface() map[string]bool {
	set := map[string]bool{}
	add := func(c Capability) {
		if c.IsZero() {
			return
		}
		set[c.String()] = true
	}

	if n.registry != nil {
		for _, name := range n.registry.AllNames() {
			add(Call(name))
		}
	}
	for _, cap := range ServiceCapabilities(n.serviceDecl) {
		add(cap)
	}
	for _, topic := range n.peerTopics {
		add(Pub(topic))
		add(Sub(topic))
	}
	for _, p := range n.peerList.All() {
		add(Send(p.Ref().String()))
	}
	return set
}

// advertisedCapabilities reports the capability set this navi ADVERTISES in its
// presence assertion (ADR 0042 decision 2), sorted and deduplicated so two
// pushes of the same navi produce the same list.
//
// It is the navi's DECLARED surface (declaredSurface) narrowed by its runtime
// policy document when one is declared (ADR 0060 decision 2): ADR 0042's
// consequence names this exactly — "Permissions are re-derived rather than
// stored authoritatively, so a revocation takes effect at the next assertion
// rather than at a sync — with the cost that a navi's assertion must be
// re-pushed when its policy changes". So the advertised set follows the
// document, and the link re-pushes when the document changes it.
//
// The narrowing asks the engine about the navi's OWN service principal, so the
// result is a pure allow-list over the navi's own capabilities — never a
// resolved decision about some other principal — which is what keeps the relay
// holding a LABEL rather than a rule (ADR 0042 decision 6). It is fail closed
// in the ADR 0060 decision 2 direction: a document that grants nothing leaves
// the navi advertising an EMPTY permission list (it is still listed to the
// scopes it declares, so it remains discoverable — only the hint about what it
// offers goes quiet).
//
// The advertised list is a HINT a querier may use to decide whether a peer is
// worth talking to at all; it grants nothing, because a receiving navi
// authorizes an arriving request against its OWN policy (ADR 0042 decision 5).
//
// It is computed LIVE, at each push, so a declaration or policy the navi grows
// or drops is reflected by the next push rather than by a captured snapshot.
func (n *Navi) advertisedCapabilities() []string {
	set := n.declaredSurface()
	if n.policyRuntime != nil {
		if engine := n.policyRuntime.engineNow(); engine != nil {
			if who, err := NewPrincipal(n.serviceRef()); err == nil {
				for cap := range set {
					c, err := parseCapability(cap)
					if err != nil || !engine.Evaluate(PolicyRequest{Principal: who, Capability: c}).Allowed {
						delete(set, cap)
					}
				}
			}
		}
	}

	out := make([]string, 0, len(set))
	for cap := range set {
		out = append(out, cap)
	}
	sort.Strings(out)
	if len(out) > presencePermissionCeiling {
		out = append(out[:presencePermissionCeiling], presencePermissionMore)
	}
	return out
}

// parseCapability turns an advertised capability string back into a
// Capability, so the document can be asked about it.
func parseCapability(s string) (Capability, error) {
	verb, target, _ := strings.Cut(s, ":")
	c := Capability{Verb: Verb(verb), Target: target}
	if err := c.Validate(); err != nil {
		return Capability{}, fmt.Errorf("presence: advertised capability %q: %w", s, err)
	}
	return c, nil
}

// presenceFingerprint is the stable identity of an advertised permission set:
// what the link compares between pushes to answer "did the surface change?".
// A comma-joined sorted list is enough — the sets are small and the comparison
// is exact.
func presenceFingerprint(perms []string) string { return strings.Join(perms, ",") }

// RepublishPresence re-pushes this navi's signed presence assertion to every
// declared relay (NAVI-752; ADR 0042 decision 1: "a navi whose policy changes
// pushes an update").
//
// It is the explicit half of the broadcast: the running link ALSO checks for a
// change on DefaultPresenceRefreshInterval and re-pushes itself, so a navi
// whose declared surface or runtime policy changed narrows what it advertises
// without an operator touching it. This method is for a caller that already
// knows a change landed and does not want to wait out the interval.
//
// A navi with no declared relay is not an error: it broadcasts to nobody, and
// it is reachable directly as it always was (the fail-closed default, ADR 0031
// decision 3).
func (l *peerLink) RepublishPresence(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if len(l.relays) == 0 {
		return nil
	}
	return l.republishPresence(ctx, "explicit republish")
}

// republishPresence pushes to each relay, reporting the first failure. One
// unreachable relay does not stop the others: a navi registered with several
// relays keeps the ones that answer (ADR 0042 open question 2 leaves the
// multi-relay consistency question open; this is the honest behaviour until it
// is settled — each relay holds the assertion the navi last pushed to IT).
func (l *peerLink) republishPresence(ctx context.Context, why string) error {
	var firstErr error
	for _, relayAddr := range l.relays {
		rctx, cancel := context.WithTimeout(ctx, l.ackTimeout)
		err := l.connectRelay(rctx, relayAddr)
		cancel()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			l.deps.Log.Warn("peer-link: presence republish failed",
				"relay", relayAddr, "why", why, "err", err)
		}
	}
	if firstErr == nil {
		l.noteSurfacePublished()
		l.deps.Log.Info("peer-link: presence republished", "why", why, "relays", len(l.relays))
	}
	return firstErr
}

// noteSurfacePublished records the fingerprint of the set just pushed, so the
// refresh loop does not re-push an unchanged assertion. Guarded by mu because
// a caller may republish while the loop runs.
func (l *peerLink) noteSurfacePublished() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.permissions == nil {
		return
	}
	l.surfacePublished = presenceFingerprint(l.permissions())
}

// surfaceChanged reports whether the advertised permission set differs from
// the one the last push carried. It never mutates: the refresh loop calls it on
// every tick.
func (l *peerLink) surfaceChanged() bool {
	// l.permissions and l.surfacePublished are both guarded by l.mu: the loop
	// runs on its own goroutine while a caller (or a test) may swap the
	// permission source, so the source is snapshotted under the lock and the
	// closure is called after it is released (it must not run under l.mu).
	l.mu.Lock()
	perms := l.permissions
	last := l.surfacePublished
	l.mu.Unlock()
	if perms == nil {
		return false
	}
	return last != presenceFingerprint(perms())
}

// policyRefreshLoop re-pushes the assertion when the advertised permission set
// changes (NAVI-752; ADR 0042 decision 1). It is the second broadcast trigger
// beside the half-TTL refresh: the TTL loop keeps the registration WARM, this
// one keeps it TRUE.
//
// A navi with no permission source (nothing declared to advertise) never
// reports a change, so the loop is a no-op ticker — which is the honest
// outcome: a navi whose discoverability cannot change has nothing to re-push.
func (l *peerLink) policyRefreshLoop(ctx context.Context) {
	// Snapshot the cadence under the lock: the field is guarded by l.mu (a
	// test or a caller may set it) and the loop reads it from its own
	// goroutine.
	l.mu.Lock()
	interval := l.policyRefresh
	l.mu.Unlock()
	if interval <= 0 {
		interval = DefaultPresenceRefreshInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !l.surfaceChanged() {
				continue
			}
			_ = l.republishPresence(ctx, "policy change")
		}
	}
}

// ── the assertion's advertised permissions ──────────────────────────────

// presenceAssertion builds this navi's signed presence assertion with the
// advertised permission set attached (NAVI-752; ADR 0042 decision 2). It is the
// one place the assertion is composed, so the connect push, the half-TTL
// refresh, and the policy republish all carry the same fields.
//
// On a multi-tier path (ADR 0075) the assertion a navi pushes is the SAME
// signed blob whichever relay ends up holding it: a downstream relay forwards
// it byte-identically and the querier verifies it against this navi's pinned
// key, so the navi needs to know nothing about the tier its assertion crosses
// and declares nothing new. Its own allow-list rule is unchanged and stays
// PER-RELAY (ADR 0075 D6): WithPeerRelays names the relay this navi RESERVES
// with — the one that terminates an inbound hop — and discovery can never add a
// relay to it, because the acceptor that compares it reads no assertion.
func (l *peerLink) presenceAssertion() ([]byte, error) {
	addrs := make([]string, 0, len(l.h.Addrs()))
	for _, a := range l.h.Addrs() {
		addrs = append(addrs, a.String())
	}
	// The permission source is guarded by l.mu; snapshot it under the lock and
	// call it outside, so a concurrent swap (or the closure own state) is not
	// raced.
	l.mu.Lock()
	permsFn := l.permissions
	l.mu.Unlock()
	var perms []string
	if permsFn != nil {
		perms = permsFn()
	}
	return NewPresenceAssertion(l.id, l.h.ID(), addrs, l.selfScopes, l.assertTTL, l.now(), WithAssertionPermissions(perms...))
}
