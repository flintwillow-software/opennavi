---
status: accepted
date: '2026-12-31'
supersedes: []
amends:
  - ./0072-the-p2p-portal-binding.md
tags:
  - adr
  - hub
  - portal
  - p2p
  - libp2p
  - transport
  - dialling
---

# 0074 — The hub dials a peer over two transports

## Context

[ADR 0072](./0072-the-p2p-portal-binding.md) fixed the p2p portal binding — a
navi serves the unified portal stream on `/navi/portal/1` — and
[ADR 0073](./0073-the-p2p-portal-identity-seam.md) settled who may reach it.
Both are the NAVI half: a navi that declares `WithPortalPeer` is drivable over
p2p. Neither says anything about the CLIENT half, and the client half is the
one the hub needs.

The hub's problem is concrete. [ADR 0042](./0042-relay-discovery-and-presence.md)
discovery (NAVI-752) lets the hub learn which navis exist by asking a declared
relay, and every answer it accepts is a verified presence assertion. But an
assertion carries the navi's **multiaddresses** and its **PeerID** — never a
gateway URL. So `hub.PeerManager` recorded each discovered navi permanently
`unreachable` with the reason `DiscoveryNotDrivable` ("no p2p portal binding"),
because the only binding it had was HTTP and there was no url to fetch. "Being
listed is not reachability" was honest only until there was something to dial;
with the binding built, the row's reason became a lie.

Three facts force the design:

1. **A peer is not a transport.** `PeerManager`'s job is "dial a peer and track
   its stats"; which transport carries the dial is an implementation detail of
   that job, and a caller (the TUI's refresh, the fleet model) must not have to
   know it.
2. **The dial path is already implied by the endpoint's shape.** A configured
   navi's endpoint is an `http(s)` url; a discovered navi's is a libp2p
   multiaddress; a relay's is a multiaddress it is never portal-dialed on. No
   flag has to be declared and none can disagree with the address.
3. **One identity, two transports.** [ADR 0072](./0072-the-p2p-portal-binding.md)
   decision 6 and [ADR 0031](./0031-navi-peer-network.md) decision 2: the
   principal the hub presents over HTTP and the PeerID it dials with are the
   same `default_credential` key, so a navi's pin and a relay's `allow` entry
   name ONE principal. A second credential for the second transport would be a
   second identity, and the two would drift.

## Decision

**The hub reaches a peer over whichever binding the peer's endpoint SHAPE
names, behind ONE dialling seam, presenting ONE operator identity.**

1. **A shape-derived dial path, not a flag.** `PeerManager.dialPeer` selects
   the binding from the endpoint: a rooted address (a leading `/`, i.e. a
   libp2p multiaddress) is the p2p portal binding; anything else is the HTTP
   gateway. The selection is derived from the same fact the operator already
   wrote in `peers.yaml`, so it cannot disagree with the address, and no
   `transport:` field has to be kept in step with a url.

2. **ONE seam, TWO implementations.** `PeerManager` dials a `peerClient` — the
   portal stream (which carries its own `object.Surface`) plus the stream
   lifecycle. Both bindings satisfy it: `gateway.Client` over HTTP and the new
   `portal/p2p.Client` over libp2p. The stats reader takes the SURFACE, not a
   binding, so the numbers the fleet shows cannot differ by transport, and a
   third binding would be a new implementation of one interface rather than a
   change to the model.

3. **A discovered navi is DIALED, not stamped.** `Refresh` folds the discovery
   answers in and then dials every discovered navi over p2p
   (`refreshDiscovered`). The row's `DiscoveryPending` reason is TRANSIENT: it
   is overwritten by the dial's real outcome — a real status, or a real failure
   with its reason — so "unreachable" once again means a dial failed rather than
   "there is no binding". `DiscoveryNotDrivable` is removed.

4. **The dial facts are on the row.** `PeerState` carries the peer's `PeerID`
   and every advertised `Addrs`, because the p2p dial needs both and they come
   from the assertion (`Discovered` already held them). An address that names a
   PeerID supplies it; a bare transport address is paired with the assertion's
   own PeerID; a malformed address is skipped rather than fatal — one bad
   address must not make a reachable navi undialable — and a target with no
   peer at all is refused rather than dialed anonymously.

5. **One operator identity.** The p2p client presents the SAME credential
   reference HTTP uses — the peer's own, else `default_credential`, else
   nothing — built into a `p2p.CredentialFunc` that signs the attachment's
   canonical message (`gateway.CanonicalStreamAuth`, verb `"attach"` and the
   timestamp — [ADR 0073](./0073-the-p2p-portal-identity-seam.md)). The hub
   dials on the SAME host its discovery queries speak on
   (`Discovery.Host`), so it has one PeerID, and it enables the circuit-relay
   CLIENT so a navi that advertises a `/p2p-circuit` address is reachable
   through the relay it named. The hub registers no stream handler, so enabling
   the client half widens nothing on the inbound side.

6. **A relay is not portal-dialed.** A relay serves the relay's own protocols,
   not `/navi/portal/1`; its row's state is whether it answered the presence
   query ([ADR 0042](./0042-relay-discovery-and-presence.md) decision 5). A
   portal dial against it could only ever fail, so the model does not attempt
   one.

## Consequences

- **The discovered-navi row is finally honest.** A navi learned from a relay
  and verified against the hub's pinned trust store now reports its real queue
  and memory over p2p; before this it reported a permanent "not dialable yet".
- **The HTTP binding is untouched.** A hand-listed navi's url still dials the
  gateway, and the whole HTTP client path is unchanged (ADR 0031 decision 10
  keeps it). A navi may serve both bindings and a hub may reach it by either.
- **A hub with no credential can reach no discovered navi.** No
  `default_credential` means no host and nothing to present, so the p2p dial is
  refused with a reason that says so — fail closed, not anonymous. This is the
  same fail-closed default discovery already has (no credential, no discovery).
- **A dropped p2p stream is reported, not silently re-opened.** The HTTP client
  reconnects and resumes because an SSE connection drops routinely; a p2p
  stream's lifecycle is the dialer's, and the hub re-dials on every refresh, so
  `p2p.Client` surfaces the failure (through `Watch`) rather than re-opening
  under the caller. Re-opening is a new `OpenStream`, which re-snapshots the
  surface.
- **`portal/` stays stdlib-only.** The p2p client lives in `portal/p2p` beside
  the adapter, so the contract package and the serving core never import
  libp2p ([ADR 0004](./0004-the-import-graph-is-the-capability-surface.md),
  [ADR 0032](./0032-the-service-protocol.md) decision 3).

## Alternatives considered

- **A `transport:` field on a peer entry.** Refused: the endpoint's shape
  already states it, and a second source of truth can disagree with the address
  it describes.
- **Give a discovered navi a synthesized gateway url.** Refused: the assertion
  carries no gateway address, and inventing one (a hostname, a port) would be a
  guess the hub then dials — the exact class of "being listed is not
  reachability" the row was careful about.
- **A second credential for the p2p transport.** Refused: ADR 0031 decision 2
  and ADR 0072 decision 6 — one principal, one identity, on every transport. A
  second credential would make a navi's pin and the hub's presentation name two
  principals.
- **A separate p2p host for portal dials.** Refused: ADR 0042 decision 10 — one
  host, one PeerID. The hub dials on the host its discovery already speaks on.
- **Dial a relay peer too, for symmetry.** Refused: a relay does not serve
  `/navi/portal/1`; the dial could only fail, and its row's honest state is
  whether it answered the presence query.
- **Reconnect the p2p client like the HTTP one.** Refused for now: the hub
  re-dials on every refresh, so a reconnect loop inside the client would be a
  second lifecycle answering the same question. Left open below.

## Open questions

- Whether a long-lived p2p attachment (a hub that holds a stream open rather
  than re-dialing per refresh) should reconnect with a cursor the way the HTTP
  client does. The frame dialect already supports it (`Call.After`, the
  `from`/`events` cursors); the trigger would be a consumer that needs a live
  push rather than a periodic read.
- Whether a relay's `presence.allow` should be the thing that authorizes the
  hub's p2p dial, or whether the navi's own pin alone suffices. Today the navi's
  declared-relay gate and its trust pin decide (ADR 0073); the relay's table
  decides only what it will LIST.

## Related

- [ADR 0072](./0072-the-p2p-portal-binding.md) — the binding this dials, whose
  consequence "the discovered-navi row becomes dialable" this delivers
- [ADR 0073](./0073-the-p2p-portal-identity-seam.md) — the identity seam the
  credential presentation here reuses
- [ADR 0042](./0042-relay-discovery-and-presence.md) — discovery, the
  one-host rule, and "being listed is not reachability"
- [ADR 0058](./0058-portal-shipped-from-the-sdk.md) — the hub model this
  extends
- [ADR 0031](./0031-navi-peer-network.md) — one PeerID is the principal key
- [ADR 0021](./0021-portal-identity-and-authorization.md) — the credential the
  hub presents on either transport
