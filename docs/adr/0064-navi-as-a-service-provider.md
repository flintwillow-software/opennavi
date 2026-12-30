---
status: accepted
date: '2026-12-29'
supersedes: []
amends:
  - ./0032-service-exposure-over-p2p.md
tags:
  - adr
  - peer
  - p2p
  - service
  - policy
  - security
  - portal
---

# 0064 — A navi as a service provider: capabilities over the service protocol, state over the portal

## Context

[ADR 0032](./0032-service-exposure-over-p2p.md) decided how a **service** is
exposed over the navi p2p transport and consumed by a navi, and left six open
questions. Five of them are settled: framing and version negotiation (U1, ADR
0032 open question 2), the rendezvous record and the relay surface (U3, ADR
0061 — settling open question 1 and recording open question 3 as
declared-relays-only, pinned-key verification, no CA), the onboarding grant
flow (open question 4, settled as a portal capability, not a tool), and
streaming semantics (U5, ADR 0063 — settling open question 6). Every unit so
far assumed an **external** provider: a third party — GitHub, sruth, smial —
running the standalone SDK as its own process.

Open question 5 was the last one, and it is about **this** navi: "whether a navi
provider is a service or a portal — a navi exposing its tools over the service
protocol vs over the object surface; the overlap is real and should be settled".
A navi already has two surfaces that could plausibly expose it to someone else:

- the **portal object surface** (ADR 0017's typed objects, over ADR 0019's
  unified portal stream, reachable directly or over the p2p portal binding of
  ADR 0031 decision 10) — thoughts, the queue, todos, notes, memory records,
  and the actions declared on them, authorized against `read:`/`act:`
  capabilities; and
- the **service protocol** (`/opennavi/service/1.0.0`, ADR 0032 decision 1) —
  declared operations with `tool.Def` schemas, served by `service/server` and
  `service/p2p`.

The overlap is real: a navi's tools could be reached as object actions, and its
state could be reached as service operations. Both would be the navi exposing
itself, in two different vocabularies, and a reader could reasonably ask which
one is "the" navi surface.

The operator settled open question 5 on 2026-12-29, and this record is that
settlement: the five decisions below are recorded in substance as they were
given, and NAVI-563 U6 implements them. It is a **short amending record** — it
settles one question and reopens nothing.

## Decision

1. **A navi provider is BOTH, disjointly by object kind.** A navi's *state and
   steering* and its *capabilities* are two kinds of thing, and each has its own
   surface. Neither surface is the other's fallback, and neither is a second
   way to reach the same thing.

   - **State and steering → the portal object surface.** Thoughts, the queue,
     todos, notes, memory and their actions (steer, pause, resume, retry,
     complete, cancel, end, bump, remove) stay a **portal** concern: ADR 0017's
     typed object surface over the portal stream (ADR 0019), reached over the
     gateway or the p2p portal binding (ADR 0031 decision 10), and authorized
     against `read:`/`act:` capabilities. A portal is a **human's control plane
     for one navi**. It is state-shaped, and it is **not** a way to call a
     navi's tools.
   - **Capabilities (tools) → the service protocol.** A navi's tools are a
     service: a navi composes a `service.Declaration` from a subset of the
     tools it already declares at composition (ADR 0006/0013 — the import graph
     is the capability surface) and serves it through the existing
     `service/server` + `service/p2p` over `/opennavi/service/1.0.0`, exactly
     like an external provider. A consumer navi consumes it as an ordinary
     `connector/service` (ADR 0032 decision 2): the operations map 1:1 to
     tools, same names, same schemas, only the wire differs. No new component
     kind (ADR 0014 decision 2), no new wire contract (ADR 0032 decision 1).

   So the overlap open question 5 named is not two surfaces for the same thing
   — it is one of each for the one of each a navi has.

2. **A navi provider is opt-in by declaration, never implicit.** The service a
   navi serves is composed with an explicit declaration naming the operations —
   from the navi's **already-declared** tools — that are exposed, e.g.
   `navi.WithService(ops…)`. **Nothing is exposed by default, and nothing is
   adopted from the network** (ADR 0032 decision 8 holds unchanged). The power
   of the provider is *which tools are in the declaration*, visible in
   `main.go`, not a runtime flag. A navi that declares no service serves none,
   and a navi that is not declared cannot be reached over the service protocol
   at all.

3. **Exposure is governed by the navi's OWN compiled policy —
   `call:<service>.<op>` — on the existing admission seam.** This is ADR 0032
   decision 5's navi-provider clause, now realized: the navi already has the
   policy engine (ADR 0021). The caller is **verified by pinned key** first
   (ADR 0032 decision 4; ADR 0042 decision 2 — the `service.VerifyCall` step in
   `service/server`), and the policy step is then a **lookup against the
   compiled policy**: *may this verified principal call this operation of this
   service?* The two meet at the **existing** `server.Config.Allow`
   (`CallerAllowed(principal.Ref) error`) seam — wired to the compiled policy
   instead of a bespoke lambda — so a navi provider needs no new admission
   mechanism and no policy code of its own.

   The evaluation rules are ADR 0021 decision 11's, unchanged: **default deny;
   an explicit deny wins; an allow is required; the result intersects the
   compiled ceiling**. It is the same engine that decides `act:` on the object
   surface — **one capability vocabulary, two namespaces**: `act:` for state,
   `call:` for capability. Because groups, roles and principals are already
   ADR 0021 decision 2/3/5 subjects and `call:` is already a verb in the closed
   vocabulary (decision 11), a provider can say "only these people and groups
   may talk to me" as a **policy declaration** rather than bespoke code — e.g.
   grant `call:discord.post` to `group:moderators` and `principal:user:alice`,
   restricting a Discord-fronting provider to named people and groups. A
   **third-party** provider still brings its own policy (ADR 0032 decision 5);
   a **navi** provider uses its own.

4. **A navi provider is discoverable only if the operator declares the
   registration.** A navi registers a signed rendezvous record for its own
   service **only when its operator declares the registration** — default off,
   consistent with ADR 0031's discovery-off-by-default and with ADR 0061's
   registration path. Absent that declaration the provider is **direct-only**:
   a consumer reaches it by declaring the peer address, exactly as it reaches
   any peer (ADR 0044), and the discovery surface (ADR 0032 decision 8, ADR
   0061) lists nothing for it. Discovery still informs and never widens: a
   registration makes the provider *findable*, never *permitted*, and adding a
   service connector remains a human's act.

   **Wired by [ADR 0067](./0067-navi-service-registration.md)**: the
   declaration spelling is `navi.WithServiceRegistration(relays…)` — a distinct
   option, absent which nothing registers and the provider stays direct-only —
   reusing `WithPeerScopes` as the record's scope list, published at half the
   TTL.

5. **What this does NOT reopen.** Every unit of ADR 0032's decomposition — U1
   (the protocol and the standalone SDK), U1b (`service/p2p`), U2
   (`connector/service`), U3 (the rendezvous record and the relay surface), U4
   (the discovery surface), U5 (streaming) — assumed an **external** provider
   and is **reused unchanged** by a navi provider. Nothing is rebuilt. A navi
   provider is **composition** (`navi.WithService`) + **policy**
   (`call:<service>.<op>` on the existing `CallerAllowed` seam) + **the
   existing SDK serve path**. There is no new component kind, no new wire
   contract, no new protocol ID, and no new frame. The provider's backend is
   the navi's own runtime tool registry, so a declared operation dispatches to
   the same handler the navi's own thoughts call.

## Consequences

- **One navi, two surfaces, no overlap.** A human steers a navi's state through
  the portal; a peer calls a navi's capabilities through the service protocol.
  A reader no longer has to guess which surface is "the" navi surface — the
  kind of thing decides it.
- **Capability stays compiled in.** The exposed operations are the tools the
  navi declared at composition, named in `main.go`; nothing on the network adds
  one, and a navi that declares no service is unreachable over the protocol
  (ADR 0006/0013, ADR 0032 decision 8).
- **A navi provider's authorization is a policy declaration, not code.** Roles,
  groups and principals are the ADR 0021 subjects they already were, and
  `call:<service>.<op>` is the verb they were always able to carry, so
  restricting a provider to named people and groups needs no bespoke admission
  logic. The default-deny/deny-wins/ceiling-intersection rules are inherited
  rather than restated.
- **The seam is the SDK's own.** Because the policy is wired through the
  existing `server.Config.Allow` (`CallerAllowed`) hook, a navi provider is
  *the SDK with a different backend and a different gate* — a third-party
  provider and a navi provider share one serving core, one verification step,
  one dispatch, and one streaming path.
- **Direct-only by default, and that is a security property.** A navi provider
  is not listed anywhere unless its operator declares a registration, so a navi
  cannot become publicly discoverable as a side effect of serving a service.
- **State is not reachable over the service protocol, and capability is not
  reachable through the portal.** The separation is by object kind, so neither
  surface has to grow a second vocabulary: `act:` never names a tool, and
  `call:` never names a type or an action.
- **A navi provider inherits the service protocol's transport properties
  unchanged** — pinned-key caller verification (ADR 0042 decision 2), the clock
  skew, the frame bound, and, for a declared stream operation, ADR 0063's
  transport flow control and no-resumption semantics.

## Alternatives considered

- **A navi provider is a portal, not a service (state and tools both over the
  object surface).** Rejected: a portal is a human's control plane for one navi
  (ADR 0017/0019), state-shaped and not a tool-call surface; making it one
  would give a peer a human's surface and force the object vocabulary to grow a
  tool-call verb the service protocol already has.
- **A navi provider is a service, not a portal (state exposed as operations).**
  Rejected: steering a navi's queue and thoughts is a portal concern authorized
  by `act:`, and restating it as service operations would be a second
  vocabulary for the same thing — exactly the duplication the object surface
  (ADR 0017) exists to avoid.
- **Expose every declared tool by default when a peer host is declared.**
  Rejected: implicit exposure violates ADR 0006/0013 and ADR 0032 decision 8 —
  the exposed set must be visible in the composition, not a consequence of
  declaring a host.
- **A bespoke admission callback per provider.** Rejected: the navi already has
  the engine (ADR 0021) and the SDK already has the seam
  (`server.Config.Allow`); wiring the compiled policy there keeps one
  vocabulary and one evaluation, rather than a second authorization path beside
  the object surface's.
- **Register every serving navi at the rendezvous automatically.** Rejected:
  discovery is opt-in and off by default (ADR 0031, ADR 0061); a navi that
  serves a service is not thereby a navi that wants to be found, and
  discoverability must stay an operator's declaration.
- **A new component kind for a navi provider.** Rejected: it is composition
  plus policy plus the existing serve path; a new kind would mean a new wire
  contract or a new interaction surface, both of which ADR 0032 decision 1/2
  and ADR 0014 decision 2 refuse.

## Open questions

1. **The shape of the `navi.WithService` declaration.** Whether it names
   operations by tool name, by a service-qualified name, or by a small struct
   (name, kind, tool) — and whether a navi provider may rename an operation
   away from its tool name. The constraint is fixed (a subset of already-
   declared tools, `tool.Def` schemas reused); the spelling is U6's to choose
   and record.
2. **Whether a navi provider may stream.** U5 (ADR 0063) gives declared stream
   operations a shape; whether a navi's own tools can be exposed as streams
   (and how a navi tool's synchronous handler becomes a subscription) is
   settled by [ADR 0066](./0066-a-navi-provider-may-stream.md): yes — a navi
   provider MAY expose a declared stream operation built from its own declared
   tool, whose optional stream handler (sink-per-chunk, return-on-close)
   becomes the subscription, with `not_streaming` refusing a tool that declares
   none and ADR 0063's no-resumption and flow-control semantics unchanged.
3. **A portal-side view of a navi's own served declaration.** Whether an
   operator sees "what this navi exposes" as an object (a read-only view of the
   composed declaration) or only in `main.go` and the logs. Settled by
   [ADR 0069](./0069-portal-view-of-a-served-service.md): it is a read-only
   object on the ADR 0017 surface, declared at the navi level — the composed
   declaration projected as a singleton with its operations as a declared
   detail, no actions, no new capability, present only when the navi serves a
   service.

## Related

- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — capability by omission and the compiled ceiling
- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — build-time declarations; the import graph is the capability surface
- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — connectors, no new component kind, no generic payload
- [ADR 0017](./0017-navi-state-as-typed-objects.md) — the typed object surface a navi's state lives on
- [ADR 0019](./0019-portal-transport-bindings.md) — the portal stream the state surface rides
- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, roles, groups, and the closed capability vocabulary (`call:`, default deny, deny wins, ceiling intersection)
- [ADR 0022](./0022-delegated-authorization.md) — the enforcement seam; one engine, one acting principal
- [ADR 0031](./0031-navi-peer-network.md) — the peer network, the p2p portal binding (decision 10), discovery off by default
- [ADR 0032](./0032-service-exposure-over-p2p.md) — the record this amends; open question 5 settled here
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — pinned-key verification; the trust anchor
- [ADR 0044](./0044-the-peer-host-declaration.md) — the peer host a direct-only provider is reached on
- [ADR 0061](./0061-service-rendezvous-registration-and-relay-surface.md) — the rendezvous registration path a declared provider reuses
- [ADR 0063](./0063-service-streaming-semantics.md) — streaming semantics, reused unchanged
- [ADR 0067](./0067-navi-service-registration.md) — the service registration a declared provider publishes (decision 4 wired)
- [ADR 0069](./0069-portal-view-of-a-served-service.md) — the read-only object view of a served declaration (open question 3 settled)
- [NAVI-563](https://huly.flintwillow.software) — the issue tracking ADR 0032 and its decomposition
