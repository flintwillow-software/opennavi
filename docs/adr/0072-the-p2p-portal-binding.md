---
status: accepted
date: '2026-12-30'
supersedes: []
tags:
  - adr
  - portal
  - p2p
  - libp2p
  - transport
  - protocol
  - binding
---

# 0072 — The p2p portal binding

## Context

[ADR 0019](./0019-the-unified-portal-stream.md) fixed the unified portal
stream: **one** stream per portal carrying the bounded opening snapshot,
observation events, object deltas, and Surface call results, in a frame dialect
whose compatibility point is `portal.StreamVersion`. It named SSE-downstream +
POST-upstream as the **first** remote binding and left the door open for
another, "added only when a named consumer needs it".

The named consumer is now here. [ADR 0042](./0042-relay-discovery-and-presence.md)
decision 10 and [ADR 0058](./0058-portal-shipped-from-the-sdk.md) decision 5
put the hub and the portal commands on the navi's peer network: the hub
discovers a navi over a relay and learns its **multiaddresses**, not a gateway
URL. The relay-discovery slice (NAVI-752) lists such a navi `via:
relay:<name>` but records it **unreachable**, because the only binding that
exists is HTTP and the assertion carries no HTTP address. "Being listed is not
reachability" is honest only until there is something to dial.

Two facts force the design rather than leaving it a free choice:

1. **The frame dialect is the compatibility point, not the transport.** The
   HTTP binding carries the version out of band as the `X-Navi-Stream-Version`
   response header; a raw libp2p stream has no headers.
2. **One stream interleaves calls and pushes.** Over HTTP a call is a POST
   transaction and its result is that transaction's response, so calls and
   pushes cannot be confused; on one stream they can.

## Decision

**A navi serves the SAME unified portal stream over libp2p, on the SAME host
its peer traffic speaks on, under a distinct protocol, sharing ONE
transport-neutral serving core with the HTTP binding.**

1. **Protocol id `/navi/portal/1`.** It is the navi's OWN stream namespace (the
   precedent is the peer delivery protocol `/navi/deliver/1`). It is
   deliberately NOT under `/opennavi/service/`, which is the
   provider↔consumer **service** protocol (ADR 0032 decision 1, ADR 0061
   decision 1): a second id under that prefix would read as the same protocol
   at another version. It is distinct from the relay-facing presence, mailbox,
   and service protocols so one stream handler cannot drift between jobs and a
   relay cannot mistake portal traffic for presence traffic (ADR 0042 decision
   10). The version belongs to the FRAME dialect (`StreamVersion`), not to the
   protocol id — the same rule the HTTP binding follows.

2. **One host, one PeerID.** The binding registers its stream handler on the
   navi's existing libp2p host (`WithPeerHost`); it never builds a second host.
   One PeerID is the navi's principal key (ADR 0031 decision 2), and a policy
   that pins the navi by PeerID and a relay's `allow` entry that names the same
   PeerID name ONE principal.

3. **One serving core.** The transport-neutral half — dispatch, the opening
   snapshot, the push discipline, the credential wire form, the canonical
   signed message — is extracted into `portal/gateway.Core`, which both
   bindings drive. The HTTP gateway keeps only its transport; the libp2p
   adapter (`portal/p2p`) keeps only its transport. They cannot drift into two
   dialects because they are one implementation.

4. **The version preamble.** A stream binding writes a `FrameVersion` preamble
   frame FIRST, carrying `Version = portal.StreamVersion`; a client REFUSES the
   stream when it is not the version it speaks, exactly as the HTTP client
   refuses a mismatched `X-Navi-Stream-Version` header. No handshake, no
   assumption that the SDK versions match (ADR 0058 decision 5's last line).

5. **Call correlation is additive.** `Call.Req` and `Result.Re` (both
   `omitempty`) let a client match each result to its call on a stream that
   interleaves calls and pushes. This is a compatible, additive frame change —
   `StreamVersion` is bumped only for an **incompatible** change (ADR 0019
   decision 9). The field is named `Req` rather than `ID` because `Call.ID`
   already addresses the OBJECT the call acts on; the correlation is a second,
   independent fact.

6. **The credential rides an auth preamble frame, the SAME fields as HTTP.**
   `FrameAuth` carries the credential's wire form (`scheme`, `principal`,
   `key-id`, `signed-at`, `signature`) — the same fields the `Authorization`
   header carries — JSON-encoded, so no new credential type is invented. The
   **same** `portal.Authenticator` (`navi.PortalAuthenticator`) resolves it and
   the **same** compiled policy engine authorizes `Attach` and every call, so a
   p2p client can do nothing an HTTP or in-process caller could not. Fail
   closed is identical: no authenticator refuses every attachment; no credential
   is refused.

7. **The canonical signed message differs in shape only.** HTTP signs
   `canonicalRequest(method, path, unixSeconds, sha256(body))`; a stream has no
   method or path, so it signs `canonicalStreamRequest(verb, unixSeconds,
   sha256(frame))` — the verb is the frame's method name and the digest binds
   the exact frame bytes, so a captured signature cannot be replayed with
   different content. The same replay window (`DefaultSignatureWindow`, 5m) and
   the same clock-agreement caveat apply.

8. **The transport label is `libp2p`.** `RequestInfo.Transport` names this path
   distinctly (the gateway's default is `http`), so a policy scoped to a
   transport can tell the bindings apart; `Channel` stays `api`; `RemoteAddr`
   is the peer's multiaddr. Relayed-ness is a CONDITION on the request, never
   folded into the identity label (ADR 0021 decision 9: host and network are
   conditions, never identities).

9. **Strictly stronger than HTTP where it can be.** On a DIRECT dial the
   transport identity is authenticated by libp2p's Noise handshake, so the navi
   can additionally require the credential's principal's PeerID to EQUAL
   `s.Conn().RemotePeer()` (ADR 0031 decision 2's binding). HTTP has no such
   cross-check. This is the FINE gate, and it is stage 3's to add.

10. **The relay must be allowed as a peer before it forwards streams.** On a
    RELAYED dial (a circuit-relay hop) the transport identity the navi sees is
    the RELAY, and the client's identity exists only in the credential. So BOTH
    are checked and neither substitutes for the other: a COARSE gate refuses an
    inbound stream whose remote peer is a relay the navi has not declared and
    trusted, BEFORE the credential is read — a relay it has not allowed must not
    become a transparent conduit to its portal (ADR 0042 decision 5, 9) — and
    the FINE gate verifies and authorizes the requester's principal as in 9.
    A host-level `ConnectionGater` and a fleet PSK/pnet remain deferred (ADR
    0044 decision 5). This is also stage 3's to add.

## Consequences

- **The discovered-navi row becomes dialable.** `hub.PeerManager.mergeDiscovered`
  no longer stamps `DiscoveryNotDrivable`/unreachable unconditionally: with the
  binding in place, `Refresh` attempts the p2p dial and keeps the honest
  unreachable/reason path only for a real failure. A hand-listed peer still wins
  over a discovered one (ADR 0042 decision 9).
- **Two bindings, one contract.** The p2p binding serves ONLY the stream — there
  are no object routes (`/_types`, `/{type}`) and no `/portal/control` channel
  on it. Those are a convenience API for non-portal clients (ADR 0019 decision
  2); every action goes through `Act` on the stream (ADR 0019 decision 7).
- **`portal/` stays stdlib-only.** The libp2p code lives in `portal/p2p`, so
  the contract package and the serving core never import libp2p (ADR 0004, ADR
  0032 decision 3). The core is exercised without a host.
- **The shared framing is factored.** The u32-length-prefixed frame codec the
  navi's libp2p protocols share is `internal/framing`, so a new protocol speaks
  the same discipline rather than a fourth near-copy.
- **The HTTP binding is unchanged** (ADR 0031 decision 10 keeps it): a navi may
  serve both, one core behind two transports.

## Alternatives considered

- **Reuse `/opennavi/service/1.0.0` or a version of it.** Refused: that prefix
  is the provider↔consumer service protocol, and a second id under it reads as
  the same protocol at another version.
- **Carry the version in the protocol id (e.g. `/navi/portal/1` vs `/2`).**
  Refused: the version belongs to the FRAME dialect, and the HTTP binding
  already carries it out of band as a header; a protocol-id version would
  version the transport, not the dialect, and could not express an additive
  frame change.
- **A second libp2p host for the portal.** Refused: ADR 0042 decision 10 says
  one host, one PeerID, one connection gater; a second host would give the navi
  two network identities.
- **Fold the p2p binding into `portal/gateway`.** Refused: the gateway would
  then import libp2p, breaking `portal/`'s stdlib-only rule.
- **A bespoke p2p frame dialect.** Refused: the whole point of ADR 0019 is ONE
  dialect; the binding differences (version preamble, call correlation) are
  additive and forced, not a new dialect.

## Open questions

- The relay-allowed gate (decision 10) is implemented in stage 3; the exact
  declared-relay check (roster membership vs trust store) is settled there.
- A host-level `ConnectionGater` and a fleet PSK/pnet remain deferred (ADR 0044
  decision 5); when they land they compose with, and do not replace, the
  declared-relay check.

## Related

- [ADR 0019](./0019-the-unified-portal-stream.md) — the stream this binds
- [ADR 0021](./0021-portal-identity-and-authorization.md) — the identity and
  authorization this reuses
- [ADR 0031](./0031-navi-peer-network.md) — one PeerID is the principal key
- [ADR 0042](./0042-relay-discovery-and-presence.md) — relay discovery, the
  one-host rule, and the relay-as-forwarder layering
- [ADR 0058](./0058-portal-shipped-from-the-sdk.md) — the portal the SDK ships
