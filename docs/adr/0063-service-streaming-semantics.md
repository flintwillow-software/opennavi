---
status: accepted
date: '2026-12-28'
supersedes: []
amends:
  - ./0032-service-exposure-over-p2p.md
tags:
  - adr
  - peer
  - p2p
  - service
  - streaming
  - connector
---

# 0063 — Streaming over the service protocol: declared streams, transport flow control, no resumption

## Context

[ADR 0032](./0032-service-exposure-over-p2p.md) decision 6 decided that a
service "may answer a call, or stream a result and publish
events/subscriptions", and said why streaming matters: it is what lets a p2p
service cover the inbound half a webhook binding covers over HTTP. The record
then left the shape of that streaming open — open question 6, "backpressure,
resumption, and how a streamed service composes with a connector's inbound
half" — and the first four units of the decomposition (`service/` and
`service/server/`, `service/p2p`, `connector/service`, and the rendezvous of
ADR 0061) shipped **request/response only**. There is a declared
`Declaration`, a wire codec with an explicit version handshake, a serving core
that dispatches one call to one result, a libp2p adapter, and a connector that
maps an operation 1:1 to an egress tool. What none of them carries is any
notion of a multi-frame answer.

The operator settled open question 6 on 2026-12-28, and this record is that
settlement: the four decisions below are recorded in substance as they were
given, and the code in NAVI-563 U5 implements them.

Two facts shape the settlement, and neither is negotiable:

- **The declaration is the contract.** Adding a service or an operation is a
  declaration, never a new wire contract (ADR 0032 decision 1). Streaming must
  not change that: whether an operation streams has to be *declared*, so a
  consumer learns it from the handshake it already performs, and the protocol
  ID does not move.
- **A connector is bidirectional, and its two halves share one
  connection** (ADR 0014 decision 1). The inbound half a streamed service
  covers is the *same* connector's inbound half — the HTTP webhook binding is
  the precedent, not a second component to invent.

## Decision

1. **Framing is declared, not implicit.** A streaming operation declares it in
   its `service.Operation` — a `kind` of `response` versus `stream`. The
   handshake's welcome already carries the `Declaration`, so a consumer knows
   which operations stream **before** it calls one; adding a stream operation
   is a declaration, not a new wire contract (ADR 0032 decision 1). An
   operation that does not declare streaming is request/response and nothing
   else, and the declared kind is what decides dispatch — the consumer never
   guesses an operation's shape from the frames it receives, and a
   non-streaming operation has no path to a chunk frame at all.

2. **Backpressure is the libp2p stream's own flow control.** Option (a): no new
   credit frames, no window frames, no second flow-control concept. A stream
   read blocks the consumer until it is ready, and the provider's write blocks
   on the transport's flow control; the consumer enqueues each chunk
   **synchronously, before reading the next frame**, so a queue that cannot
   keep up stops the reader, which stops the stream, which blocks the
   provider's write — a fast provider is slowed to the consumer's pace rather
   than buffered into unbounded memory. The existing frame bound
   (`service.DefaultMaxFrame`, checked before allocation in both directions)
   still bounds any single frame, so a chunk is bounded for free. The bound is
   **documented**, not re-implemented: the record says the transport's flow
   control is the answer, and there is no credit/window machinery to keep in
   step with it.

3. **There is no resumption.** A dropped stream **ends the subscription**: no
   cursor, no subscription resumption, no server-side per-subscription state.
   When a stream is cut the consumer is **told** — a stream reset, or an error
   frame — not left thinking it ended cleanly, which is why a clean end is an
   explicit terminal frame rather than an ambiguous EOF. Backfill of anything
   missed during a gap goes through the non-streaming request/response
   operations, and a re-subscription is a **new call** with a new id. This
   keeps the client's one-stream-per-call shape and keeps the server
   **stateless across drops**: nothing about a subscription outlives the call
   that carried it.

4. **A streamed service composes with a connector's inbound half through the
   SAME connector.** `connector/service` grows the inbound half: when a
   declared operation is a stream, the connector opens the subscription at
   `Start` and turns each chunk into a thought, exactly as its HTTP webhook
   binding turns a delivery into one (ADR 0014 decision 1 — a connector is
   bidirectional, and both halves share one connection, one config, and one
   set of credentials). The stream is a **new source for the connector's
   existing inbound path** — `connector.Deps.ThoughtSystem`, the handle cron,
   huly, and discord enqueue through — not a new component kind and not a
   second seam beside `connector.Deps.Webhooks`: a webhook binding registers an
   HTTP route on the navi's shared listener, while a subscription has no route
   and no listener to register, because it is an **outbound call whose answer
   arrives as many frames**. A fast stream against a bounded thought queue
   behaves as a busy webhook does — the policy is stated where the code is
   rather than invented anew, and the two halves of that policy land as: the
   **bound** is decision 2's transport flow control (enqueue synchronously, so
   the queue's pace reaches the provider), and a chunk that cannot be enqueued
   is **shed** (logged and dropped, never retried and never processed late) —
   because a subscription, unlike a webhook, has no one to refuse to and a
   provider does not retry a chunk it has already sent (decision 3). A
   duplicate chunk id is idempotency rather than a shed: the thought already
   exists and is skipped silently.

5. **Open question 5 is not settled here.** Whether a **navi provider** is a
   service or a portal (ADR 0032 open question 5) stays open, and U5 wires no
   navi-as-provider streaming. This record's scope is an **external** provider
   streaming to a navi consumer, the same scope as ADR 0032's first four
   units. Q5 does not block this settlement.

## Consequences

- **The wire contract does not move.** `ProtocolID` stays
  `/opennavi/service/1.0.0` and the wire version stays negotiated as before; a
  stream operation is a `kind` on a declaration, so a consumer that does not
  understand streaming sees an operation it simply does not call. Two new frame
  types carry the answer — a chunk frame and a terminal end frame — and a
  chunk reuses the existing call-correlation field and result payload, so no
  new frame fields are needed and a chunk is bounded by the same frame bound as
  any other frame.
- **A cut is distinguishable from a finish.** A clean end is the explicit end
  frame; the frame that never arrives is the signal, so the consumer reports a
  cut rather than mistaking a dropped transport for a completed subscription.
  This is the property that makes "no resumption" (decision 3) honest: a
  consumer that must not silently lose events is told when it did.
- **The server holds no subscription state**, so a restart, a drop, or a
  provider redeploy leaves nothing to reconcile; a consumer re-subscribes with
  a new call. The cost is that a consumer wanting exactly-once continuity
  across a gap must backfill through request/response ops, and a provider
  cannot assume a consumer remembers where it was.
- **The connector's inbound declaration is build-time**, like its egress tools
  and like a webhook binding: which operations a navi subscribes to is visible
  in `main.go`, and a subscription naming a request/response operation is a
  composition error rather than a runtime surprise (ADR 0032 decision 8 —
  nothing on the network widens capability).
- **`service/p2p`'s idle deadline applies to streams too, and that is the
  deliberate resolution.** Decision 2 refuses a second flow-control concept, so
  there is no keep-alive and no credit frame beside the transport's own flow
  control: a subscription whose provider sends no chunk for longer than the
  adapter's idle bound is **cut**, and the cut is a stream reset — a *signal*,
  not a clean end (decision 3) — so the consumer sees the stream fail rather
  than silently believe the subscription finished. A provider that must keep a
  quiet subscription alive sends a chunk. The bound is documented where the
  deadline is set, in `service/p2p` and in the connector's client, rather than
  re-implemented.

## Alternatives considered

- **An implicit stream — a consumer infers from the frames it receives.**
  Rejected: it puts the operation's shape in the runtime rather than the
  declaration, contradicts "the declaration is the contract" (ADR 0032
  decision 1), makes a non-streaming operation able to emit a chunk by
  accident, and leaves a consumer unable to decide anything about an operation
  until it has called one.
- **A new wire contract for streaming (a second protocol ID, or a version
  bump).** Rejected: a stream operation is a declaration, and adding one must
  not force every existing provider and consumer onto a new protocol. The
  version handshake exists to refuse a peer that does not speak the wire, not
  to gate a declared operation.
- **Credit/window flow control (a second flow-control concept).** Rejected:
  the libp2p stream already provides flow control, and a credit scheme would be
  a second bound to keep in step with the first, invented for a transport that
  does not need it. The frame bound stays the only *size* limit; the transport
  is the only *rate* limit.
- **Resumption: a cursor, or per-subscription server state.** Rejected: it
  makes the server stateful across drops, adds a cursor to the wire, and
  duplicates what the request/response operations already give for backfill. A
  re-subscription is cheaper and keeps the server stateless.
- **A separate inbound component (or a second `connector.Deps` seam) for
  streams.** Rejected: a streamed service is a source for the connector's
  existing inbound path, and the same connector already holds the connection,
  the identity, and the declaration the subscription needs. A new component
  kind, or a seam beside `Deps.Webhooks`, would split one bidirectional
  integration into two and give the navi a second way to do what it already
  does.
- **Treating a dropped transport as a clean end.** Rejected: it makes a lost
  subscription indistinguishable from a finished one, which is exactly the
  ambiguity decision 3 removes — the explicit end frame is what makes "no
  resumption" safe to rely on.

## Open questions

1. **Whether a stream operation needs a declared keep-alive or idle hint.**
   Decision 2 leaves the rate to the transport, and the idle deadline (which
   applies to streams too, per the consequence above) is the only local bound;
   whether a provider can *declare* a liveness expectation — so a consumer's own
   timeouts follow the service rather than a local constant — is not settled.
2. **Whether a shed chunk should be observable to the provider.** A shed chunk
   is logged and dropped (decision 4); whether the provider should learn it
   (a later flow-control signal, or a counter) is deliberately left open, since
   adding one would be the second flow-control concept decision 2 refuses.
3. **ADR 0032 open question 5 remains open** — whether a navi provider is a
   service or a portal (decision 5 above). It does not block this record.

## Related

- [ADR 0032](./0032-service-exposure-over-p2p.md) — the service protocol and
  decision 6 this record settles the shape of; this record settles its open
  question 6 and leaves question 5 open
- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — a
  connector is bidirectional and its two halves share one connection
  (decision 1), the shape decision 4 composes with
- [ADR 0029](./0029-webhook-inbound-binding.md) — the HTTP inbound binding
  whose policy a fast stream mirrors, and the "shed rather than queue
  unbounded work" reading (decision 12)
- [ADR 0020](./0020-egress-tools-lifecycle-gated-connector-seam.md) — the
  egress seam and the lifecycle gate the connector's inbound half shares
- [ADR 0004](./0004-component-packages-public-implementations-private.md) — why
  the stream vocabulary lives in the `service` contract package
- [ADR 0061](./0061-service-rendezvous-registration-and-relay-surface.md) — the
  rendezvous the fourth unit landed, and the sibling record that settled ADR
  0032's open questions 1 and 3
- `service/declaration.go`, `service/wire.go`, `service/server/server.go`,
  `connector/service/inbound.go` — the code this record governs
- NAVI-563 — the increment; U5 is this record's unit
