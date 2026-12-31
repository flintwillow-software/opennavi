# 0075 — Multi-tier relays: a relay may push a downstream relay's assertions upstream

- Status: accepted
- Date: 2026-12-31
- Supersedes: none
- Amends: ADR 0042 (decisions 1, 2, 5, 6, 9), ADR 0058 decision 5

## Context

ADR 0042 makes relay discovery one tier deep: a navi PUSHES a signed presence
assertion to a relay, and a querier (the hub, or another navi) asks that relay
for a scope. The querier asks only the relays the operator DECLARED, and it
verifies every blob against a key it already pins. The relay forwards; it never
verifies, and it holds a LABEL (the scope list a publisher declared in the clear
beside the opaque blob), never a rule.

That is enough while every navi publishes to a relay the querier can ask
directly. It stops being enough when navis publish to a relay the querier
cannot or should not ask — a team relay behind a home relay, a site relay that
is not reachable from the hub, a relay that only its own tier's operator is
willing to let the hub query. Today the hub sees nobody from that tier: it will
not ask a relay it was not told about, and a relay has no way to hand another
relay's navis up.

Three questions had to be answered before code: may a relay point at another
relay at all, who declares that, and may a querier follow a relay's pointer.

## Decision

**D1 — A relay may PUSH UP, declared on both sides; it may not POINT a querier
at another relay.** A downstream relay B, configured with a declared
`presence.upstream:` list of relay multiaddrs, pushes the assertions it holds to
an upstream relay A, byte-identically, with the publisher's scope labels in the
clear beside the blob. A accepts a forward only from a pusher its own
`presence.forward:` list names (by transport PeerID). Neither side learns
anything from the other, and neither can widen what the other may ask. The
forward verb is `VerbForward` (`0x03`) on `/navi/presence/1`: a new verb, not a
new protocol and not a mutation of `VerbAssert`, because the verb dispatch is
this protocol's versioning seam and an old relay's refusal of an unknown verb is
fail-closed (it closes the stream rather than half-honouring it).

**D2 — The hub never follows a relay's pointer.** `hub/discovery.go`'s DECLARED
RELAYS ONLY rule stands verbatim: the querier asks the relays `peers.yaml`
declares, never a relay a result named. A second-tier relay is reached because
the operator wrote a `via:` entry (D3), not because a relay suggested it. A
relay that could extend the querier's relay set would be exactly the discovery
authority ADR 0042 decisions 2-3 exclude.

**D3 — A chained relay is a declared `kind: relay` entry with `via: <name>`.**
The entry's `url` is the downstream relay's own multiaddr; `via:` names the
DECLARED upstream relay entry to dial it through — a name, never an address, so
a hop is always through a relay the operator declared. It is validated at load:
the named entry must exist and be `kind: relay`, and the `via:` chain must not
cycle. A `via:` on a `kind: navi` entry is refused (a navi is not hopped). No new
dial code is needed: `peer.AddrInfoFromP2pAddr` splits the LAST `/p2p` component,
so a circuit address yields the transport half plus the downstream relay's ID,
and the hub's host already runs `libp2p.EnableRelay()`.

**D4 — The presence store is keyed by the clear ORIGIN label, and the answer
frame carries provenance.** `VerbForward` carries `(origin PeerID, scope list,
ttl, blob)`, where the origin is the publisher the forwarding relay holds in its
own store. A stores the record under that origin label and remembers the
FORWARDER (`s.Conn().RemotePeer()`), so a record is `origin` + optional `via`.
Withholding filters by the ORIGIN label, so `presence.withhold` composes one
tier down unchanged. A query answer is a BARE frame when the answering relay
held the assertion directly (unchanged from today) and a TAGGED frame
(`0x00`, origin, via, blob) when it was forwarded — so an old querier, which
skips a frame it cannot parse as an assertion, lists nothing extra rather than
something false, and a new querier reads both. `Discovered`/`PeerState` gain
`Through`, the forwarding relay's PeerID, empty for a direct answer.

**D5 — No new authority, stated plainly.** A forwarding relay still forwards and
never authenticates: it holds no principal, resolves no reference, and verifies
nothing. The querier verifies each blob against the NAVI's pinned key, never the
pusher's, so a relay that forwards an unpinned navi has changed nothing.
`presence.forward` says whose FEED I accept, not who a requester IS. The forward
surface is fail-closed independently of the rest of the table: a relay that
declared no `presence:` section at all still refuses every forward, because an
undeclared relay must not be an open sink for another relay's feed.

**D6 — The navi's relay allow-list stays per-relay and is never widened by
discovery.** On a chained path the transport identity a navi sees is the relay
that TERMINATES the hop — the one it reserved with — so `portalPeerAcceptor`
compares it against `WithPeerRelays`, a DECLARATION read from the navi's own
composition. The acceptor reads no assertion, so discovery can never add a relay
to the allowed set, and a navi that declares no relay runs with the circuit
relay transport disabled, so no hop can be attempted at all. The only
clarification worth recording is that `WithPeerRelays` names the relay the navi
RESERVES with; it never has to name an upstream tier.

**D7 — Scope queries compose by PUSH-UP, not by pointer.** B answers for its own
list to a caller allowed to ask B; A answers for A's own list PLUS whatever a
declared forwarder pushed up. Each answer is per-scope and per-caller exactly as
today (`presenceAnswer`/`scopeOverlaps` unchanged); the tier boundary is crossed
by the push. A querier that wants B's list unfiltered by A declares B itself
(D3). POINTER COMPOSITION IS REJECTED: an answer saying "ask B at <multiaddr>"
would need a new frame kind and would contradict D2.

**D8 — The querier checks the requested scope against the VERIFIED assertion's
signed `Scopes`.** The relay's scope label is in the clear, outside the
signature, so a lying pusher can relabel a navi into a scope it never published.
The querier knows the scope it asked for and the verified assertion carries the
navi's signed `Scopes`, so the check is one comparison — the check
`VerifyPresenceAssertion`'s own doc comment already claimed.

## Consequences

- A tier boundary is crossed by a push, so the upstream relay needs no route to
  the downstream relay and no new frame kind is added to the query path.
- Withholding composes PER TIER, and this is a bound rather than a bug: an
  upstream relay cannot withhold an individual navi inside a downstream relay's
  feed (it holds the origin label of a forwarded blob and never parses it). It
  can refuse the whole feed (drop the downstream relay's PeerID from
  `presence.forward`) and the downstream relay withholds at the source. The same
  is true of the scope grant: it is per caller, per tier.
- TRANSPORT chaining is NOT part of this decision. A hop to B through A only
  works when A runs the circuit-v2 SERVICE (`cmd/navi-relay` does; an embedded
  navi-hosted relay does not) and B holds a RESERVATION at A, and nothing
  reserves today. Discovery chaining needs neither, so this ADR settles discovery
  chaining plus the declared chained entry, and the reservation half is left as
  its own decision.
- A forwarding relay can shadow a navi's own direct push under the same origin
  label (last write wins). Bounded: both are the navi's signed blobs and the
  querier verifies, so the worst case is a stale-but-valid listing, never a
  forged one.

## Alternatives considered

- **A pointer frame** (A answers "ask B at <addr>"), rejected in D7: it needs a
  new frame kind and hands a relay the power to extend the querier's relay set.
- **A new protocol `/navi/presence/2`** instead of the `VerbForward` verb,
  rejected: the verb dispatch is already this protocol's versioning seam, and an
  unknown verb is refused fail-closed by every deployed relay, while a new
  protocol id would silently look like "this relay speaks nothing" to an old
  querier.
- **Keying the store by the PUSHER's PeerID** (today's shape) with the origin
  inside the blob: rejected, because the relay must not parse the blob, and
  because withholding would then filter the forwarder instead of the publisher.
- **An undeclared relay accepting forwards** (treating the forward surface like
  the query surface, where no `presence:` section means no filtering): rejected
  as widening — an open sink lets any relay inject a feed into a relay that
  declared nothing.

## Open questions

- Who reserves with whom on a chained transport hop, and whether a relay should
  offer the circuit-v2 service in its embedded role. Deferred to its own
  decision, deliberately not smuggled into NAVI-754.
- Whether a forwarded record should carry the forwarder's expiry policy rather
  than the publisher's TTL. Today the TTL the forward frame declares is clamped
  to the relay's own bounds, which is enough while the only forwarders are
  relays the operator declared.
