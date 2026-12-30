---
status: accepted
date: '2026-12-30'
supersedes: []
amends:
  - ./0059-peer-delivery-envelope-relay-and-presence.md
  - ./0031-navi-peer-network.md
tags:
  - adr
  - peer
  - p2p
  - pubsub
  - floodsub
  - group-keys
  - security
---

# 0070 — Group addressing at the pubsub layer: declared topics, group keys, and the fan-out that delivers

## Context

[ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) decision 6 fixed
the shape group addressing would take and deferred the mechanism:

> **Group addressing is application-layer fan-out in this increment; pubsub is
> deferred.** … This record ships the fan-out shape: broadcast to a scope's peers
> is a loop of sealed point-to-point sends over the same at-least-once path, so
> every group message keeps a per-recipient ack and the group's confidentiality
> equals pairwise confidentiality. Floodsub with group keys is the named
> follow-up.

[ADR 0031](./0031-navi-peer-network.md) decision 6 named the transport for it
("**Communication is streams and pubsub** … **Pubsub** is for topics — presence,
fleet notices, group addressing. **Floodsub first**"), and decision 7 fixed its
authorization ("A topic is **declared** at composition … the ceiling derives
`pub:<topic>` and `sub:<topic>` … Enforcement is at both points: **subscribe**
checks `sub:<topic>` for the peer's principal, and **publish** checks
`pub:<topic>` with `StrictSign` binding the message to its sender").
[ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) decision 4 fixed the
confidentiality rule group traffic has to meet — **end-to-end encrypted, the
relay sees an opaque blob** — and the reason group keys were deferred to a
decision of their own is that a group key is a trust question, not a transport
detail.

Two facts made this the right increment. First, every transport piece was
already present: `navi/peerlink.go` runs the navi's ONE libp2p host, the
envelope is signed-then-sealed (ADR 0059 decision 1), the roster and the pinned
trust store are the receiver's gate, and the compiled policy already derives
`pub:`/`sub:` capabilities (ADR 0021 decision 11, ADR 0042 decision 5). Second,
and the reason the deferral was honest: ADR 0059 decision 6 described a "loop of
sealed point-to-point sends" that **did not exist in code** — `navi_send`
reaches exactly one peer, so there was no way to address a group at all. This
record delivers both halves: the pubsub path the deferral named, and the fan-out
loop it described.

This is a **short amending record**. It delivers ADR 0059 decision 6 and the
floodsub-with-group-keys follow-up it named; it amends ADR 0031 decisions 6-7
(the transport and the authorization are now realized, unchanged in shape); it
applies ADR 0042 decision 4 to a group. It reopens nothing and invents no new
capability vocabulary.

## Decision

1. **The group transport is floodsub behind an unexported seam, with signing and
   strict verification on.** The topic channel speaks through a `topicTransport`
   seam (`Publish`/`Subscribe`/`Peers`/`Close`) whose only production value is
   floodsub; `newFloodSubTransport` builds `pubsub.NewFloodSub` with
   `WithMessageSigning(true)` and `WithStrictSignatureVerification(true)`, so
   every delivered message names a **verified sender PeerID** — the `StrictSign`
   binding ADR 0031 decision 7 requires, and the reason a group message is never
   anonymous. The router choice is one line (`newTopicTransport`, a variable so a
   test can substitute a transport without a network); swapping to gossipsub, or
   to a tier-bridging relay role, is a new value and a new ADR, not a rewrite of
   the channel (ADR 0031 decision 6: gossipsub is designed for large,
   geodistributed networks and is explicitly not recommended for small ones).
   pubsub has no `Close`, so the transport stops when the run context it was
   built with is cancelled — the context `Stop` cancels.

2. **A topic is a name under a declared scope, declared at composition.**
   `navi.WithTopics(...)` names the topics this navi JOINS. A topic is a scope
   name under a scope the navi already declares with `WithPeerScopes`
   (`team/alpha/notices` under `team/alpha`), so ADR 0031 decision 7's `pub:`/
   `sub:` vocabulary covers it with **no new declaration kind**, and ADR 0042
   decision 6's scope vocabulary is reused rather than re-invented. Validation is
   fail-closed: a topic that is not a well-formed scope name, or that falls under
   no declared scope (`ScopeMatches`, prefix on segment boundaries), fails at
   assembly — a topic outside every declared scope is outside the ceiling, which
   is what keeps discoverability a capability rather than an ambient property
   (ADR 0042 open question 5). `TopicCapabilities(topics)` contributes
   `pub:<topic>` and `sub:<topic>` to the navi's derived ceiling (ADR 0021
   decision 11, `navi/policywiring.go`), by the same referential rule every other
   capability obeys.

3. **A group key is a declaration, and the key is a reference, never a value.**
   `navi.WithGroupKey(topic, keyRef)` names an environment variable whose value
   is 32 bytes of key material, base64 — a reference, exactly as every credential
   in this workspace is, and the reference IS the key id that rides the wire in
   the clear beside the box. The declared keys are RESOLVED into a **keyring**
   (`topicKeyring`: topic → key id → key), not a single key per topic, so
   **rotation is a declaration**: declare a second id and the first-declared
   stays the key for publishing while the older ids remain in the ring so a
   message sealed under the previous key still opens during the overlap window —
   the same shape the trust store's key-set rotation already has. **An unknown
   key id is a refusal, never a fallback** to "whatever key we have", which is
   what makes a rotated key's overlap honest and a stale one's replay impossible.
   Resolution is fail-closed in both directions: an unset, empty, or not-32-byte
   key is a peer-link **START failure** (a topic that cannot be sealed must not
   become a plaintext channel by omission), and `validateTopics` refuses a
   declared topic with no key and a declared key for an undeclared topic. Key
   distribution is out of band (ADR 0042 decision 3); there is no key authority,
   by construction.

4. **The group envelope is signed-then-sealed, and the signature is the pairwise
   one, reused.** `groupEnvelope{v, topic, key_id, nonce, box}` carries the wire
   version, the topic, the key id, and the sealed box; the plaintext inside the
   box is the SAME `signedPeerEnvelope` the pairwise path signs, produced by
   `SignPeerEnvelope` — the signature binds the sender's Ed25519 identity AND its
   X25519 agreement key, and only the **seal** differs: nacl/secretbox under the
   shared group key instead of nacl/box to one recipient. This is ADR 0042
   decision 4 applied to a group: the box opens only under a key a member holds,
   so a relay and any non-member see ciphertext, and the two paths do not nest —
   a group message is signed once and sealed once. `openGroupMessage` verifies in
   a fixed order and refuses on any failure: the wire version is spoken; the key
   id is one this navi holds **for that topic** (an unknown id is refused, never
   guessed at); the box opens under that key (a tampered box fails); the
   signature verifies against the sender's **pinned** key (never a key the
   message carried — ADR 0042 decision 2); the envelope is a group envelope for
   the topic it arrived on; and the timestamp window holds.

5. **The ACL is enforced at BOTH ends against the navi's own compiled policy.**
   The PUBLISHER's half is `topicPubGate`: the navi's own ceiling is consulted
   for `pub:<topic>` before a byte leaves, and outside the ceiling the message
   never leaves. The RECEIVER's half is `topicSubGate`: before accepting an
   inbound topic message the navi re-checks `sub:<topic>` **for the SENDER's
   principal** against its OWN policy — a peer's grants are not visible to other
   navis (there is no policy engine at the relay, ADR 0059 open question 1), so
   the receiver's own decision is the fail-closed direction, and a sender this
   navi has not granted `sub:` cannot deliver to that topic even if it published.
   Both gates are the navi's compiled policy through the same `policyGate` seam
   the pairwise path uses — one engine, one vocabulary (ADR 0022). On top of the
   ACL the inbound path applies the same two layers the pairwise path does: the
   sender must be a **declared roster peer** (ADR 0042 decision 5's third layer —
   only declared peers deliver), and the signature must verify against the pinned
   key. Being listed is not permission; a capability is.

6. **An inbound group message becomes a thought, by the pairwise path's own
   rules.** A verified topic message is turned into a thought attributed to the
   sender's principal with `OriginInfo{Transport: "libp2p", Channel: "topic",
   RemoteAddr: topic}`, a deterministic id (`peer-<from>-<envelope id>`) so a
   redelivery collides on the queue rather than spawning a second thought, and
   metadata naming the envelope and the topic — the SAME inbound path the
   pairwise message uses (ADR 0059 decision 3's dedup rule, unchanged). floodsub
   delivers a locally published message back to the publisher's own subscription,
   so a navi skips its own message. The verified signature **vouches for the
   sender's agreement key**, so the receiver LEARNS it and can seal a pairwise
   reply without a relay round trip — ADR 0059 decision 1's "agreement keys
   travel inside signed material" rule, satisfied by the group path too.

7. **Group addressing has two paths, and they do not make the same promise.**
   `SendToScope` is the **guaranteed** path — the fan-out ADR 0059 decision 6
   described and this record delivers: it resolves the scope's MEMBERS (the
   roster peers whose declared scopes COVER the scope, `ScopeMatches`; a navi is
   not a member of its own group) and loops the **existing pairwise `Send`** over
   them, so each member keeps its own synchronous ack, its own durable outbox
   entry, its own per-sender ordering, and its own expiry (ADR 0059 decisions
   3-4). Nothing pairwise is re-implemented: a broadcast is N sends. One
   unreachable member does not cost the others — its envelope is staged and
   retried, and the caller is told which members failed (an id is reported for
   every envelope created, because the envelope exists and is staged even when
   delivery is pending). An empty scope is an empty result, not an error.
   `Publish` is the **best-effort** path — one floodsub publish to whoever is
   subscribed at that instant, no ack, no retry, no durable record.
   `navi_broadcast` is the egress tool for both, built through
   `connector.SendTool` exactly like `navi_send` (explicit in `main.go`,
   namespaced, lifecycle-gated, provenance-stamped, ADR 0020), and its
   `guaranteed` flag **defaults to TRUE** — the honest default is the
   acknowledged fan-out, and a caller must ask for best-effort. Silently
   downgrading a group send to floodsub would break the at-least-once, ack-gated
   promise ADR 0059 decision 3 makes to the fleet.

8. **The group channel rides the navi's ONE peer link.** The topic channel is
   built in `peerLink.Start` (a key failure is a Start failure, not a silent
   plaintext fallback) and torn down in `Stop`; it shares the navi's ONE libp2p
   host (ADR 0042 decision 10) and the ONE live-handle lifecycle gate `navi_send`
   uses, so a `navi_broadcast` call before the link serves returns `ErrNotStarted`
   and one after it stops does too. The channel is unexported; the egress seam is
   the navi's.

## Consequences

- **ADR 0059 decision 6 is delivered, not superseded.** Group traffic now has the
  pubsub path the deferral named AND the fan-out loop it described (which did not
  exist in code). The fan-out remains the guaranteed path; pubsub is the
  best-effort one, and the two are never confused — `navi_broadcast` defaults to
  the guarantee.
- **A group message's confidentiality equals a pairwise message's.** The box
  opens only under a key a member holds, so the relay and any non-member see
  ciphertext and routing metadata only (ADR 0042 decision 4) — the property ADR
  0059 decision 6 promised and this record makes real at the pubsub layer.
- **Rotation is a declaration, not a flag day.** A new key id is declared beside
  the old one; the overlap window is the keyring's, and an unknown id is refused
  rather than guessed.
- **A group channel is a capability, not an ambient property.** `pub:`/`sub:` are
  derived from the declared topics and enforced at both ends against the navi's
  own compiled policy; a topic outside every declared scope is outside the
  ceiling, and a sender the receiver has not granted `sub:` cannot deliver.
- **The transport is a seam, and the router is one line.** gossipsub or a
  tier-bridging relay role is a new value for `newTopicTransport` and a new ADR.
- **The dependency stays where ADR 0041 put it.** go-libp2p-pubsub is imported
  only by `navi/peertopic.go`; no contract package gains it, and the NAVI-355
  contract-purity check is untouched.
- **gossipsub is still deferred.** ADR 0031 decision 6's "floodsub first" holds;
  the fleet has not outgrown floodsub.

## Alternatives considered

- **gossipsub with group keys now.** Rejected for the same reason ADR 0031
  decision 6 gives: gossipsub is designed for large, geodistributed networks and
  is explicitly not recommended for small ones. The transport seam keeps the swap
  cheap (decision 1).
- **Unencrypted floodsub, with integrity left to `StrictSign`.** Rejected:
  signing proves who sent a message, not who may read it, and ADR 0042 decision 4
  applies to group traffic. Group keys are the named follow-up's whole point
  (decision 4).
- **A single key per topic, with rotation as a flag day.** Rejected: rotation
  would drop messages sealed under the previous key, and a coordinated cutover is
  exactly what the trust store's key-set rotation already avoids. A keyring makes
  the overlap window honest (decision 3).
- **The group key's value in configuration rather than an env-var reference.**
  Rejected: every credential in this workspace is a reference to the environment,
  never a value in a file. The reference doubles as the key id on the wire
  (decision 3).
- **Making `navi_broadcast` best-effort by default.** Rejected: a group send of
  work that quietly became lossy would break the at-least-once, ack-gated promise
  ADR 0059 decision 3 makes. The guarantee is the default and best-effort is asked
  for (decision 7).
- **A second ACL engine on the topic channel.** Rejected: the navi's compiled
  policy already answers `pub:`/`sub:`; the channel delegates through the same
  `policyGate` seam rather than growing a parallel one (decision 5).
- **A new declaration kind for topics.** Rejected: a topic is a name under a
  declared scope, so ADR 0031 decision 7's `pub:`/`sub:` vocabulary already covers
  it. A second kind would duplicate the namespace (decision 2).

## Open questions

1. **Cross-team topic bridging (tier 1).** ADR 0031 decision 5's tier-1 relay
   navis are not built; `fleet/*` bridging relay-to-relay and how a topic floods
   across teams are a later decision, carried forward.
2. **Whether a receiver should require a presence assertion before learning a
   sender's agreement key from a group message.** The group path learns it from
   the verified signature, which is signed material (decision 6); whether that is
   enough without a prior presence assertion is a trust question, carried forward.
3. **Whether group membership should be visible on the object surface** — the
   topics a navi joins and the peers that share them — beside `peer_state`
   (NAVI-594) and `service_declaration` (NAVI-947). A portal-lane question,
   carried forward.

## Related

- [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) — the peer envelope, delivery, and presence; decision 6 (group addressing) delivered here
- [ADR 0031](./0031-navi-peer-network.md) — the peer network; the pubsub transport (decision 6) and topic authorization (decision 7) realized here
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — the E2E-encryption rule (decision 4) applied to a group; the scope vocabulary (decision 6) reused
- [ADR 0021](./0021-principals-trust-and-policy.md) — the compiled ceiling `pub:`/`sub:` capabilities join (decision 11)
- [ADR 0022](./0022-delegated-authorization.md) — one enforcement engine, the `policyGate` seam
- [ADR 0020](./0020-egress-tools-lifecycle-gated-connector-seam.md) — the egress tool seam `navi_broadcast` uses
- [ADR 0041](./0041-go-libp2p-as-the-peer-transport-dependency.md) — where the libp2p dependency lives (pubsub stays in `navi/`)
- [NAVI-761](https://huly.flintwillow.software) — the issue tracking this delivery
