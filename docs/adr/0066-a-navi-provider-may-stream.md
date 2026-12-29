---
status: accepted
date: '2026-12-29'
supersedes: []
amends:
  - ./0064-navi-as-a-service-provider.md
tags:
  - adr
  - service
  - streaming
  - navi
  - provider
---

# 0066 — A navi provider may stream: a declared stream operation built from a navi tool's subscription half

## Context

[ADR 0064](./0064-navi-as-a-service-provider.md) settled whether a navi provider
is a service or a portal (ADR 0032 open question 5) and left three questions
open. Its **open question 2** is the one this record settles: *"whether a navi
provider may stream. U5 (ADR 0063) gives declared stream operations a shape;
whether a navi's own tools can be exposed as streams (and how a navi tool's
synchronous handler becomes a subscription) is deliberately not settled here —
the first U6 slice is request/response, and a stream-exposed navi tool is a
later decision if it is wanted."*

The pieces were already in place and reused rather than invented.
[ADR 0063](./0063-service-streaming-semantics.md) decision 1 made a stream a
**declared** shape — an `Operation` carries a `kind` of `response` versus
`stream`, advertised in the handshake's welcome so a consumer knows an
operation's shape *before* it calls one — and decisions 2 and 3 gave it the
transport's own flow control and **no resumption**. ADR 0064 decision 5 fixed
that a navi provider reuses U1–U5 **unchanged**: it is composition
(`navi.WithService`) + policy (`call:<service>.<op>` on the existing
`CallerAllowed` seam) + the existing SDK serve path, with **no new component
kind, no new wire contract, no new protocol ID**. The only thing open was
whether a *navi's own tool* could be the backend of such a declared stream.

The operator settled open question 2 on 2026-12-29: **yes**. This is a **short
amending record** — it settles one question and reopens nothing.

## Decision

1. **A navi provider MAY expose a declared stream operation, built from its own
   declared tool.** This is ADR 0063 decision 1's declared stream, with the
   navi's own tool registry as the backend — exactly as ADR 0064 decision 5
   already serves request/response. The declaration spelling
   (`navi.WithService`) grows the **kind** beside the tool name, so
   `navi.WithService("demo", navi.Op("demo_ping"), navi.Stream("demo_watch"))`
   reads the exposed set — and which of it streams — off `main.go`. The
   constraint ADR 0064 fixed is unchanged: an operation is still a subset of
   the tools the navi **already declares**, still carries each tool's own
   `tool.Def` (one schema, not two; ADR 0032 decision 1), and still **does not
   rename**. The kind is the only thing the spelling adds, and it is what lets
   a stream be declared rather than guessed.

2. **A navi tool's synchronous handler becomes a subscription by the tool
   declaring a stream handler BESIDE it.** A tool declares streaming by
   declaring a `tool.StreamHandler` — the sink-per-chunk, return-on-close
   counterpart of the synchronous `tool.Handler` — and **not** by widening
   `Handler`. The two are separate and optional, so a tool that answers once
   keeps declaring `Handler` alone, and the streaming half is as visible in the
   composition as the rest of the capability surface (ADR 0006/0013). The
   provider's backend turns that handler into a subscription — it calls the
   sink **once per chunk** and returns when the subscription ends — through the
   registry's streaming dispatch, which validates arguments against the
   declared schema exactly as the synchronous dispatch does. So a navi tool's
   subscription is the same handler the navi's own thoughts would call, on the
   same registry, under the same compiled ceiling: there is no second
   implementation to keep in step.

3. **The declared kind decides the dispatch, and a tool that cannot stream is
   REFUSED, never silently empty.** `service.ErrNotStreaming` (ADR 0063
   decision 1) is the refusal a stream operation over a tool that declares no
   stream handler gets, on the wire as the protocol's own `not_streaming` code.
   The registry mirrors that refusal one layer down (its own `ErrNotStreaming`,
   mapped by the provider's backend to `service.ErrNotStreaming`) so a
   request/response tool is a **named refusal** and never an empty answer or a
   chunkless clean end. One rule in one place: the navi provider adds no second
   kind-check of its own — where the declaration says `stream` and the tool
   declares no stream handler, the serving core refuses, exactly as it refuses
   a stream against any backend that cannot stream.

4. **No resumption, and the policy gate is the same gate.** A stream a navi
   provider serves carries ADR 0063 decision 3 unchanged: no cursor, no
   per-subscription server state, a dropped stream **ends** the subscription,
   and a re-subscription is a **new call** with a new id. Backpressure is
   ADR 0063 decision 2's transport flow control and nothing else — the sink
   writes synchronously and blocks on the transport when the consumer is not
   reading. Authorization is ADR 0064 decision 3's, unchanged: the caller is
   verified by **pinned key first** (ADR 0042 decision 2), and the policy is
   then consulted for `call:<service>.<op>` on the **existing**
   `server.Config.Allow` (`CallerAllowed`) seam — one capability vocabulary,
   two namespaces (`act:` state, `call:` capability), no new admission path for
   a stream. A stream acts as the verified caller, exactly as a request does.

## Consequences

- **A navi provider is no longer request/response only.** A navi can expose a
  tool as a subscription, and a `connector/service` consumer's declared
  `Subscriptions` half consumes it — each chunk becoming a thought through the
  connector's existing inbound path (ADR 0063 decision 4) — so the inbound half
  a p2p service covers is reachable from a navi's own capability surface.
- **Streaming stays a declaration, not a wire change.** The kind rides the
  existing declaration, the handshake's welcome advertises it, and the protocol
  ID does not move: a consumer that does not understand streaming sees an
  operation it simply does not call (ADR 0063 decision 1; ADR 0032 decision 1).
- **The refusal is honest.** A stream declared over a tool that declares no
  stream handler fails as `not_streaming`, not as a clean finish with no
  chunks — the class the caller can act on is not lost, and the serving core
  now preserves a backend's own classified refusal on the wire rather than
  reporting it as a generic cut.
- **Nothing else is reopened.** ADR 0064's decisions 1–5 stand, including
  discovery staying opt-in (decision 4) and the reuse of U1–U5 unchanged
  (decision 5); open questions 1 and 3 remain the spelling's and the portal
  lane's, respectively.

## Alternatives considered

- **Widen the synchronous `tool.Handler` to carry a sink.** Rejected: it would
  force every request/response tool to acknowledge a shape it does not use, and
  it would blur the two halves the declared kind keeps distinct (ADR 0063
  decision 1). A separate optional `tool.StreamHandler` keeps "answers once" the
  default and streaming the declaration.
- **Expose every declared tool as a stream too, since the kind is declared.**
  Rejected: the declared kind is the contract (ADR 0063 decision 1), and a tool
  that declares no stream handler has no subscription to offer — the honest
  answer is the `not_streaming` refusal, not a fabricated empty stream.
- **A second, navi-only streaming path beside the SDK's serve path.**
  Rejected: ADR 0064 decision 5 already fixed that a navi provider reuses
  U1–U5 unchanged; a second path would be a second dispatch and a second
  refusal to keep in step, for no capability the declared kind does not already
  give.
- **Buffer a navi stream server-side so a slow consumer does not slow the
  provider.** Rejected: ADR 0063 decision 2 chose the transport's own flow
  control and no server-side buffering, and a navi provider inherits that
  unchanged — a fast provider is slowed to the consumer's pace rather than
  buffered into unbounded memory.

## Open questions

1. **The streaming half of the declaration's ergonomics** — whether a tool's
   stream handler should be settable through a helper beside the tool
   constructor (rather than a struct field), mirroring `navi.Op`/`navi.Stream`
   on the declaration side. A presentation question; the capability is settled.
2. **Whether a navi provider's served declaration should be visible to its own
   operator as an object.** This is ADR 0064 open question 3, unaddressed here;
   the portal lane owns it.

## Related

- [ADR 0064](./0064-navi-as-a-service-provider.md) — the record this amends;
  its open question 2 is settled here
- [ADR 0063](./0063-service-streaming-semantics.md) — declared stream
  operations, transport flow control, no resumption; reused unchanged
- [ADR 0032](./0032-service-exposure-over-p2p.md) — the service protocol;
  decision 1 (the declaration is the contract) and decision 6 (streaming is
  supported) are what a declared stream rides
- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — capability
  by omission and the compiled ceiling a stream is bounded by
- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) —
  build-time declarations; the import graph is the capability surface
- [ADR 0021](./0021-principals-trust-and-policy.md) — the closed capability
  vocabulary (`call:`, default deny, deny wins, ceiling intersection)
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — pinned-key
  caller verification; the trust anchor
- [NAVI-946](https://huly.flintwillow.software) — the issue tracking this
  settlement
