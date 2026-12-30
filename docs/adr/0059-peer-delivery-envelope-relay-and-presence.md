---
status: accepted
date: '2026-12-25'
supersedes: [0046]
amends:
  - ./0031-navi-peer-network.md
  - ./0041-go-libp2p-as-the-peer-transport-dependency.md
  - ./0042-peer-discovery-relay-trust-and-ingress.md
tags:
  - adr
  - peer
  - p2p
  - relay
  - protocol
  - security
---

# 0059 — Peer delivery: the envelope, the relay protocol, and presence

## Context

ADR 0031 fixed the peer network's transport (libp2p), identity (the
principal key as PeerID), topology (tiers), and authorization
(`pub:`/`sub:`/`send:` capabilities), and left its own decisions 8-9 —
**delivery semantics** and **presence** — plus the **message envelope**, to
NAVI-412. ADR 0042 fixed discovery's trust shape (signed assertions, pinned
keys, the relay as a refusable cache) and the E2E-encryption stance (the
relay sees an opaque blob). ADR 0044 scoped the first libp2p host to QUIC +
TCP listening, deferring relay and pubsub. This record is the piece those
deferrals named: what a peer message IS, how it is delivered, and how a navi
knows who is out there.

**The constraints carried forward.** The relay authenticates and routes but
never authorizes and never sees plaintext (ADR 0024 decision 5, ADR 0042
decision 4). Webhook semantics — forward and answer 2xx — are explicitly
not the peer protocol (ADR 0024 decision 8). Delivery must survive offline
peers. A signed timestamp is load-bearing, so clock agreement has a
concrete rule.

**This record supersedes ADR 0046.** ADR 0046 was proposed for this same
issue — the envelope, delivery, and outbox NAVI-412 scopes — and it decided
the outbox *durably* (a new `peer_outbox` datastore aggregate, its decision
7), which decision 3 below reverses: the outbox ships in memory and the
durable aggregate is the explicit deferral this record owes. Where 0046 and
this record differ, **this record governs**; 0046 is marked superseded so the
two no longer both claim NAVI-412.

## Decision

1. **The envelope is signed-then-sealed JSON.** One `Envelope` carries a wire
   version, a unique id, `from`/`to` principal references (addressing is by
   principal, never hostname — ADR 0021 decision 10), a `re` correlation id,
   `sentAt`/`expiresAt`, a per-sender sequence number, and the body. The
   sender signs the canonical encoding (binding the envelope to its Ed25519
   identity key AND its X25519 agreement key) and seals the signed form to
   the recipient's agreement key — nacl/box over an Ed25519-derived X25519
   scalar — so a relay and a mailbox see ciphertext and routing metadata
   only. The recipient opens with its own key, verifies the signature
   against the key its trust store PINS (the carried key identifies the pin;
   it never establishes trust — ADR 0042 decision 2), and refuses an
   envelope more than **two minutes** in the future or past its expiry.
   *Agreement keys travel inside signed material* — an envelope's signed
   payload and a presence assertion both carry the sender's X25519 key —
   because converting an Ed25519 public key to its X25519 form needs
   Edwards point decompression, a dependency the repo does not carry. The
   consequence is deliberate and fail-closed: **nothing is sealed to a peer
   whose agreement key was not learned from signed material** — no presence
   assertion seen, no message sent.

2. **Delivery is at-least-once, ack-gated, and ordered per sender — not
   webhook semantics.** A direct delivery opens a stream, pushes the sealed
   envelope, and waits for a synchronous ack (the accepted envelope id); it
   is the fast path. When the peer is unreachable, the sender hands the
   sealed envelope to the relay's **mailbox** and the **outbox** (in-memory,
   retried on a cadence) holds the copy until an **ACK envelope** comes back
   from the peer — the sender's copy is cleared on ack, and not before.
   The receiver dedups by envelope id, **orders per sender by sequence
   number** (a gap buffers, up to a bounded reorder window), and answers a
   redelivered envelope with a fresh ack (idempotent). A redelivery therefore
   collides on the queue rather than spawning a second thought.

3. **The outbox is in-memory in this increment; the durable outbox is an
   explicit deferral.** ADR 0031 decision 8 names the datastore as the
   outbox; making that real wants a new persistence aggregate (or a
   tool-state shape) with its own contract and conformance surface, which
   would grow this change past review. This record chooses the smaller
   increment honestly: the outbox is memory, a stop discards unsent mail,
   and the durable outbox is the first follow-up this record owes.

4. **The relay speaks two small stream protocols, and nothing else.**
   `/navi/presence/1`: a navi pushes its signed assertion (opaque blob +
   declared scope list + TTL, stored under the transport-authenticated
   PeerID; a submit ack makes the push synchronous), and a querier asks for
   a scope and receives the stored assertions back — the relay caches, it
   does not decide (ADR 0042 decisions 1-2). `/navi/mailbox/1`: deliver
   (ciphertext + envelope id + expiry), fetch (everything pending, oldest
   first), ack (delete one). Mail is capped per peer and expires; a
   redelivered id dedups at the relay. The relay also runs the **circuit
   relay v2 service** with a byte-and-duration limit, so a peer behind NAT
   can reserve a hop — the fallback ADR 0031 decision 4 names, direct
   remaining the goal. The relay service is `cmd/navi-relay` with its
   supporting package `internal/relay` (ADR 0024 decision 9): no principal,
   no policy, ephemeral state.

5. **Presence is pull-based, mirroring the remote-pi mesh.** A navi pushes
   its signed assertion on connect and refreshes at half the TTL (failed
   registrations retry on a short backoff, so a navi whose first push failed
   does not sit undiscovered for half a TTL); "who is out there" is a QUERY
   the navi makes when it wants the answer, answered from the relay's cached
   assertions, each verified by the querier against its own pins before it
   is believed. Nothing wakes a navi when a peer joins or leaves — the
   remote-pi mesh's `list_peers` shape, chosen over push-presence because
   the fleet is small, polling is simpler to reason about, and a message
   arriving is authorization enough. The heartbeat topic of ADR 0031
   decision 9 is deferred with pubsub (decision 7).

6. **Group addressing is application-layer fan-out in this increment;
   pubsub is deferred.** ADR 0031 decision 6 gives topics to floodsub, but
   floodsub messages are signed-not-encrypted, and ADR 0042 decision 4's
   E2E-encryption rule applies to group traffic too — doing it properly
   wants group keys, which is its own decision (a trust question, not a
   transport detail). This record ships the fan-out shape: broadcast to a
   scope's peers is a loop of sealed point-to-point sends over the same
   at-least-once path, so every group message keeps a per-recipient ack and
   the group's confidentiality equals pairwise confidentiality. Floodsub
   with group keys is the named follow-up.

   **Delivered by [ADR 0070](./0070-group-addressing-at-the-pubsub-layer.md):**
   the fan-out loop this decision described is now code (`peerLink.SendToScope`,
   the guaranteed path), and the floodsub-with-group-keys follow-up it named is
   built — declared topics under declared scopes, a group-key keyring with a
   rotation overlap window, and E2E secretbox sealing under the group key with
   the pairwise signature reused.

7. **The navi side is one link, one tool, one thought shape.** The **peer
   link** is a navi-built connector (the `peerHost` precedent — the author
   never adds it to `n.Connectors`): it runs presence, the mailbox poll, the
   outbox, and direct-delivery serving on the navi's ONE libp2p host (ADR
   0042 decision 10). The egress half is **`navi_send`**, built through
   `connector.SendTool` — explicit in `main.go`, lifecycle-gated
   (`ErrNotStarted` before the link serves), namespaced and provenance-stamped
   (ADR 0020). The inbound half turns a verified peer message into a
   **thought attributed to the peer principal** (`Origin` +
   `OriginInfo{Transport: "libp2p", Channel: "peer"}`), with a deterministic
   id (`peer-<from>-<envelope id>`). The receiving navi **authorizes by
   roster**: only declared peers deliver, and only with keys the trust store
   pins — being listed at a relay is not permission (ADR 0042 decision 5's
   third layer). The relay's answer is a hint; the roster is the policy.

8. **The relay command may import libp2p too.** ADR 0041's "navi/ and
   nothing else" was written before the relay existed; the dedicated relay
   (and a navi-hosted relay role, which lives in `navi/` anyway) must speak
   the same libp2p wire or it cannot serve the fleet. The dependency rule's
   POINT — contract packages stay stdlib-only — is untouched: `cmd/navi-relay`
   is a main binary, not a contract, and no navi links it by accident. This
   record amends ADR 0041 decision 1 accordingly.

## Consequences

- **A peer message is as trustworthy as the trust store.** Signature,
  identity binding (the claimed PeerID must derive from the pinned key), and
  the roster gate are all receiver-side; a relay can lose, withhold, or
  delay, and cannot forge.
- **Clock agreement is a real requirement** (ADR 0031's open question): a
  receiver tolerates two minutes of skew and refuses the rest. A navi with a
  broken clock loses peers loudly rather than accepting stale traffic.
- **Offline mail is capped and expiring.** A peer that never returns costs
  its mailbox entries until expiry; a sender learns at deliver time only if
  the mailbox is full, otherwise the envelope expires silently — the honest
  cost of unbounded retention with bounded relays (NAVI-363's prune owns the
  explicit answer).
- **A crash discards unsent mail.** Decision 3's deferral, stated plainly.
- **The peer path works with one relay or none.** Roster peers with declared
  addresses need no relay for direct delivery; the relay is rendezvous,
  mailbox, and NAT fallback.

## Alternatives considered

- **libp2p rendezvous for discovery.** The upstream package was removed from
  recent go-libp2p; the relay's presence protocol is smaller and matches ADR
  0042's signed-assertion shape exactly, which the generic rendezvous could
  not carry (it stores opaque records but has no scope filtering or
  verification story).
- **Webhook-style fire-and-forget delivery.** Rejected: ADR 0024 decision 8
  separates the classes precisely because peers need durable, ordered,
  acked delivery.
- **gossipsub now, with group encryption later.** Rejected as the first
  increment: shipping an unencrypted group channel against ADR 0042 decision
  4 to save a loop of sealed sends inverts the priority.
- **Ed25519→X25519 public conversion for agreement keys.** Rejected: it
  needs Edwards point decompression (a new dependency) to avoid one signed
  field. The X25519 key travels in signed material instead.
- **A durable outbox now.** Deferred with a named home (decision 3) rather
  than shipped small and wrong: the datastore aggregate it needs deserves
  its own change.

## Open questions

1. **Receiving policy beyond the roster** — whether a per-peer receive ACL
   (`recv:<peer>` grants the SENDER permission to deliver to me) should
   become a policy row the receiver evaluates, and how a receiver learns a
   sender's grants without a policy engine at the relay.
2. **Multi-relay publication consistency** (ADR 0042 open question 2): a
   navi registered at two relays has two presence shadows; whether the
   assertion should carry a monotonic publication counter.
3. **Whether ack envelopes should be coalesced** — a burst of ten inbound
   messages currently produces ten ack envelopes; a high-water mark per
   sender would collapse them (the ordered writer's trick, applied to the
   reverse path).
4. **The durable outbox's aggregate shape** — a new `peer` aggregate versus
   extending the tool-state view.

## Related

- [ADR 0021](./0021-principals-trust-and-policy.md) — principals and the pin
- [ADR 0024](./0024-navi-relay.md) — the relay's posture and the two traffic classes
- [ADR 0031](./0031-navi-peer-network.md) — the transport, capabilities, and the deferrals this settles
- [ADR 0041](./0041-go-libp2p-as-the-peer-transport-dependency.md) — where libp2p lives (amended)
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — discovery's trust shape and the three layers
- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — a peer link is a connector
- [ADR 0020](./0020-egress-tools-lifecycle-gated-connector-seam.md) — the egress tool seam `navi_send` uses
- NAVI-412 — this increment; NAVI-411 — the relay's webhook half; NAVI-396 — the principal model
- [ADR 0070](./0070-group-addressing-at-the-pubsub-layer.md) — group addressing at the pubsub layer (decision 6 delivered)
