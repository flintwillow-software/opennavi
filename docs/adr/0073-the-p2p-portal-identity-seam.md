---
status: accepted
date: '2026-12-31'
supersedes: []
amends:
  - ./0072-the-p2p-portal-binding.md
tags:
  - adr
  - portal
  - p2p
  - libp2p
  - transport
  - security
  - trust
---

# 0073 — The p2p portal identity seam

## Context

[ADR 0072](./0072-the-p2p-portal-binding.md) decided the p2p portal binding and
left two things to its stage 3: the **PeerID cross-check** on a direct dial
(decision 9) and the **relay-allowed gate** on a relayed one (decision 10). It
also left one thing unstated that the implementation could not decide for
itself, because it is a statement about the credential WIRE and not about the
transport.

**The auth preamble cannot sign itself.** ADR 0072 decision 6 put the credential
in an `FrameAuth` preamble frame, and decision 7 gave the stream the canonical
message `canonicalStreamRequest(verb, unixSeconds, sha256(frame))` — the digest
binding "the exact frame bytes the client sends". Read literally against the
auth preamble, that is circular: the credential (which contains the signature)
rides INSIDE the frame, so the signature would have to cover the bytes that
contain it. No such signature can be produced, so an Ed25519 credential — the
hub's `default_credential`, exactly the one decision 6 names — could never be
presented at all. The stage-2 binding wrote it that way, and the only credentials
that could authenticate were bearer tokens, which is not the hub's identity.

Two further facts had to be settled:

1. **Which peer the PeerID cross-check is about, and when.** The credential names
   a principal; the transport knows a PeerID. ADR 0031 decision 2 makes a
   principal's PeerID a fact about its key, so the two are comparable — but only
   for a principal that HAS an Ed25519 key (a bearer/OIDC principal is proven by
   its token and has none), and only on a direct dial (on a relayed one the
   remote peer is the relay).
2. **What "declared and trusted" means for a relay.** ADR 0072 decision 10 and
   ADR 0042 decision 9 say a navi must allow a relay before it forwards streams
   for p2p clients, and that being listed BY a relay is a hint, never permission.
   The navi already has a declaration that names relays: `WithPeerRelays`.

## Decision

**The navi owns the p2p portal stream's identity decision. The auth preamble's
signature binds the verb and the timestamp, never the frame that carries the
credential; the fine gate is the HTTP gateway's own credential path plus the
PeerID cross-check a direct dial makes possible; and the coarse gate refuses a
relayed stream unless the relay is one the navi declared.**

1. **`CanonicalStreamAuth(unixSeconds)` is the auth preamble's canonical
   message** — the verb `"attach"` and the client's timestamp, and nothing else.
   It is deliberately NOT a digest of the auth frame: the credential rides
   inside that frame, so a digest over it would be circular (see Context). The
   protection is the one an HTTP `Authorization` header already has — replay is
   bounded by `DefaultSignatureWindow` (5m), and a captured preamble is useless
   past it. A **call** frame carries no credential, so its signature still binds
   the frame's own bytes with the verb `"call"` (ADR 0072 decision 7 unchanged);
   that asymmetry is forced by where the credential sits, not chosen.

2. **The fine gate is the HTTP path, not a parallel one.** The navi's verifier
   calls `gateway.Core.Attach` — the ONE place a connection's identity is decided
   (ADR 0022 decision 8) — so the SAME `portal.Authenticator`
   (`navi.PortalAuthenticator`) resolves the credential, the SAME compiled policy
   engine authorizes the attachment, and a p2p client can do nothing an HTTP or
   in-process caller could not. The labels are the binding's own
   (`portal/p2p.DefaultTransport` = `"libp2p"`, `DefaultChannel` = `"api"`, ADR
   0021 decision 9), exported so the composition root cannot drift a second copy.

3. **The PeerID cross-check is asked of the principal the credential NAMES,
   before the credential is verified, and only on a direct dial.** A mismatch is
   refused without a false "authenticated" entry in the trust ledger, and the
   check weakens nothing: the signature must still verify against the pinned key
   for that principal afterwards. A principal with no Ed25519 key has no PeerID
   to bind, so the check does not apply and the credential stands, exactly as it
   does over HTTP. An unknown principal is left to the authenticator, which
   refuses it with the reason an operator expects.

4. **The coarse gate is `portal/p2p.Acceptor`**, a transport-level seam the
   binding runs BEFORE it reads the credential. The navi's acceptor refuses a
   relayed stream (`RemoteMultiaddr` contains `/p2p-circuit`) whose remote peer
   is not one of the relays the navi DECLARED with `WithPeerRelays` — the relay
   multiaddress names its PeerID, which is the fact compared. A direct stream
   passes (its peer is the client, decided by the fine gate). A navi that
   declares no relay allows no relay, which is the fail-closed default. A
   malformed relay address is skipped rather than tolerated, so a typo cannot
   silently WIDEN the gate.

5. **The peer host enables circuit relay only when a relay is declared.**
   `navi/peerhost.go` was `DisableRelay()` unconditionally (ADR 0044 decision 5's
   first-host posture). A relayed hop cannot be used at all — for presence OR for
   an inbound portal stream — until the host speaks the circuit-relay protocol,
   so the host now enables it exactly when `WithPeerRelays` names one and
   disables it otherwise. This is the mechanism ADR 0072 decision 10 required;
   the gate in decision 4 is the policy on top of it.

## Consequences

- **A host-level `ConnectionGater` and a fleet PSK/pnet remain deferred** (ADR
  0044 decision 5). When they land they compose with, and do not replace, the
  declared-relay check — the check is about which relays a navi allowed, not
  about the network the packet arrived on.
- **`portal/` stays stdlib-only.** The acceptor and verifier are plain function
  types in `portal/p2p`; the navi supplies the implementations from
  `navi/portalpeer_identity.go`, which imports libp2p and stays out of the
  contract closure (ADR 0004, ADR 0032 decision 3).
- **The hub's `default_credential` is now usable over p2p**, which is what makes
  a discovered navi dialable at all (ADR 0072, "Consequences"). Stage 4 builds
  that client; nothing here requires a change to the HTTP binding, whose
  credential path is untouched (ADR 0031 decision 10).
- **A relay the navi declared is allowed even if the relay is not in the navi's
  trust store.** Declaring a relay is the allow; pinning its key is what makes
  its presence assertions verifiable. The two are separate questions (ADR 0042
  decision 5: being listed is not permission, and permission is not
  reachability), and the gate asks the one that is about reachability.

## Alternatives considered

- **Sign the auth frame's own bytes and accept that Ed25519 cannot be used over
  p2p.** Refused: it makes the binding's own stated identity (the hub's
  `default_credential`, ADR 0072 decision 6) unusable, and a binding whose only
  working credential is a bearer token is not the one ADR 0058 decision 5
  describes.
- **A second, separate frame carrying the credential and a signature over it.**
  Refused: the credential would still be inside the frame it is signed over, and
  splitting it adds a wire element ADR 0072 decision 6 explicitly avoided ("no
  new credential type is invented").
- **Compare the credential's principal to the peer by NAME rather than by key.**
  Refused: a name is not a fact about a key; ADR 0031 decision 2's binding is
  exactly what makes the cross-check meaningful.
- **A `ConnectionGater` for the coarse gate.** Refused here: it is a host-level
  mechanism ADR 0044 decision 5 defers, it cannot see WHICH protocol is being
  opened, and the navi's own declaration is the narrower, more honest answer.
- **Trust the relay because a relay listed the navi.** Refused: ADR 0042
  decision 9 — being listed is a hint, never permission.

## Open questions

- Whether a navi should also require a relay to be in its TRUST STORE (pinned by
  key), not merely declared, is left open: today the declaration is the allow and
  the pin is what verifies presence, and no case has needed the stronger form.
- The relay's own circuit-relay service capacity and the reservation lifecycle
  (how long a navi keeps a hop open) are the relay deployment's concern
  (`cmd/navi-relay`), not this seam's.

## Related

- [ADR 0072](./0072-the-p2p-portal-binding.md) — the binding whose open
  questions 9-10 this settles, and whose decision 7 this amends for the auth
  preamble
- [ADR 0021](./0021-portal-identity-and-authorization.md) — the identity and
  authorization this reuses
- [ADR 0022](./0022-delegated-authorization.md) — the one decision seam a
  connection's identity reaches
- [ADR 0031](./0031-navi-peer-network.md) — one PeerID is the principal key
- [ADR 0042](./0042-relay-discovery-and-presence.md) — the relay-as-forwarder
  layering and "being listed is not permission"
- [ADR 0044](./0044-the-peer-host-declaration.md) — the host posture this relaxes for a
  declared relay
