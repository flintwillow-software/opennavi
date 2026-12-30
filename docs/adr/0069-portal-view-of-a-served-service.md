---
status: accepted
date: '2026-12-30'
supersedes: []
amends:
  - ./0064-navi-as-a-service-provider.md
tags:
  - adr
  - service
  - portal
  - objecttypes
  - navi
  - provider
---

# 0069 — A portal view of a navi's served service declaration: a read-only object on the object surface

## Context

[ADR 0064](./0064-navi-as-a-service-provider.md) settled whether a navi provider
is a service or a portal (ADR 0032 open question 5) and left three questions
open. Its **open question 3** is the one this record settles:

> **A portal-side view of a navi's own served declaration.** Whether an operator
> sees "what this navi exposes" as an object (a read-only view of the composed
> declaration) or only in `main.go` and the logs. A presentation question, not a
> capability one; the portal lane owns it.

The question was real because the fact it asks about — what a navi exposes as a
service — was readable only by reading `main.go` and the logs. `navi.WithService`
(ADR 0064 decision 2, extended with the declared kind by
[ADR 0066](./0066-a-navi-provider-may-stream.md)) composes a
`service.Declaration` at assembly, and `navi.ServiceDeclaration()` exposes it to
Go callers, but nothing put it on the surface a portal already reads. A portal
that wanted to show it would have had to reach into the service provider or the
libp2p host — the private data path ADR 0017's typed-object surface exists to
avoid.

The pieces were already in place and reused rather than invented.
[ADR 0017](./0017-navi-state-as-typed-objects.md) decision 2 declares object
types at the navi level, visible in `main.go`, and decision 3 makes one surface
(`Types`/`List`/`Get`/`Detail`/`Act`/`Watch`) the way a portal reads a navi's
state; [ADR 0038](./0038-the-portal-tui-is-a-richer-client.md) decision 2 fixes that presentation
is **not** part of the portal ABI, so a new type needs no new screen — the
generic toolkit renders it from its descriptor. `navi_config` (NAVI-705) and
`peer_state` (NAVI-594) are the precedents: read-only singletons/aggregates on
the ordinary object surface, with no bespoke portal code.

The operator settled open question 3 on 2026-12-30: **the view is a read-only
object on the object surface, declared at the navi level.** This is a **short
amending record** — it settles one question and reopens nothing.

## Decision

1. **The view is a read-only object type on the ADR 0017 surface, declared at
   the navi level.** `navi/objecttypes.go` gains `service_declaration`, a
   singleton (id `declaration`) whose fields are the service name, its version,
   and the registration facts (`registration_declared`, `relays`), plus a
   declared **`operations` detail collection** of a second type
   `service_operation` (fields: name, kind, capability). Declaring it at the navi
   level (ADR 0017 decision 2) is what makes "what this navi exposes" visible in
   `main.go` and on the surface at once. The operations are a **declared detail**
   rather than an opaque JSON blob, so the generic toolkit renders them as rows
   with zero screen code and each row carries the `call:<service>.<op>`
   capability the operation is authorized as (ADR 0064 decision 3).

2. **It projects the composed declaration and nothing else.** Every value comes
   from the declaration the navi composed at assembly — read **lazily at request
   time** through `navi.ServiceDeclaration()` (which is nil when the navi serves
   nothing) and `navi.ServiceCapabilities`, never captured at registration time,
   because `builtinTypes()` runs inside `New` while the declaration is composed
   later at `validate`/`compilePolicy`. It reaches into neither the running
   service provider nor libp2p: the declaration is the fact, the door is the
   lifecycle. The registration fields project the
   [ADR 0067](./0067-navi-service-registration.md) declaration
   (`serviceRegistrationOn`/`serviceRegistrationRelays`), not the running
   registration door.

3. **It creates no capability and no action.** Every field is `ReadOnly` and the
   type declares no actions: reading a type is already authorized by the existing
   `read:<type>` object gate (ADR 0006/0013, ADR 0021), so the view adds no
   capability to the vocabulary and no admission path. It is a report, not a
   control surface — changing what a navi exposes is a source change and a
   redeploy, never an object write.

4. **Presentation is the generic toolkit's (ADR 0038 decision 2), so there is no
   bespoke screen and no reach into the provider.** A portal consumes the type
   through the descriptor-driven surface and renders it with `portal/view`'s
   toolkit; the declaration gets a list view and a detail view, and the
   operations get a list view with columns, so the type switcher offers it and
   the rows render with no per-type code. The portal lane's only work is that the
   type appears — it touches nothing in `navi/serviceprovider.go`, `service/p2p`,
   or libp2p.

5. **It is present only when the navi serves a service.** The type is registered
   only when `WithService` declared a non-empty service name — the
   peer/peer_state opt-in precedent (ADR 0031 decision 3, fail closed): a navi
   that serves no service has no declaration to show, and an always-empty type
   would put a service on its surface.

## Consequences

- **ADR 0064 open question 3 is settled.** An operator sees "what this navi
  exposes" on the object surface a portal already reads — the service name, its
  version, the operations with their declared kinds, the `call:<service>.<op>`
  capability each is authorized as, and the registration facts — with no
  `main.go` reading and no private data path.
- **No new capability, no new action, no new wire contract.** The view is a
  descriptor plus a provider that reads the declaration the navi already
  composed; the object surface, the `read:` gate, and the view toolkit are reused
  unchanged.
- **The fail-closed default holds.** A navi that serves no service exposes no
  `service_declaration` type; a navi that serves one exposes it read-only, with
  its operations as a declared detail and no action.
- **A new type needs no new screen.** ADR 0038 decision 2 holds: the descriptor
  is the whole interface, and the toolkit renders it.

## Alternatives considered

- **A bespoke portal screen reaching into the service provider (or libp2p).**
  Rejected: it is the private data path ADR 0017's object surface exists to
  avoid, it puts a navi's exposure in one portal instead of the surface every
  portal reads, and it duplicates the fact rather than projecting it (decision 1).
- **An operations JSON blob instead of a declared detail collection.** Rejected:
  the portal would render an opaque value it cannot size, sort, or link, and the
  declared kind and capability per operation would be invisible to the toolkit. A
  declared detail gives the generic renderer rows for free (decision 1).
- **Exposing it unconditionally (an always-present, possibly-empty type).**
  Rejected: a navi that serves nothing has no declaration to show, and an
  always-empty type would put a service on its surface — the peer/peer_state
  fail-closed precedent (decision 5).
- **Reading the running service provider rather than the declaration.**
  Rejected: the declaration is the fact composed at assembly (and present for a
  navi that is validated but not served), while the provider is the lifecycle.
  Reading the declaration keeps the view correct across assembly order and keeps
  the view off the running door (decision 2).

## Open questions

1. **Whether the surface should also show a service's LIVE reachability** — which
   peers are connected and may call which operation — beside the declaration it
   serves. `peer_state` (NAVI-594) already projects the live transport, and the
   two would read well together; a portal-lane question, carried forward.
2. **Whether the operations detail should carry the operation's `tool.Def`
   argument schema** (ADR 0032 decision 1) so a portal can render the arguments a
   consumer binds. Deliberately not shown here — the schema is large and the
   declaration is the contract, not a form; carried forward.

## Related

- [ADR 0017](./0017-navi-state-as-typed-objects.md) — the typed object surface a navi's state lives on; descriptors declared at the navi level (decision 2), one surface (decision 3)
- [ADR 0038](./0038-the-portal-tui-is-a-richer-client.md) — presentation is not part of the portal ABI; a new type needs no new screen (decision 2)
- [ADR 0032](./0032-service-exposure-over-p2p.md) — the service protocol and the declaration a consumer binds
- [ADR 0064](./0064-navi-as-a-service-provider.md) — the record this amends; open question 3 settled here
- [ADR 0066](./0066-a-navi-provider-may-stream.md) — a declared stream operation, whose kind this view shows
- [ADR 0067](./0067-navi-service-registration.md) — the registration facts this view projects
- [NAVI-947](https://huly.flintwillow.software) — the issue tracking this settlement
