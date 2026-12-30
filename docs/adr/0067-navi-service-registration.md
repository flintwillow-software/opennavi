---
status: accepted
date: '2026-12-30'
supersedes: []
amends:
  - ./0064-navi-as-a-service-provider.md
tags:
  - adr
  - service
  - rendezvous
  - discovery
  - navi
  - provider
---

# 0067 — A navi publishes its service registration: a declared rendezvous record, off by default

## Context

[ADR 0064](./0064-navi-as-a-service-provider.md) settled whether a navi provider
is a service or a portal (ADR 0032 open question 5) and left three questions
open. Its **decision 4** is the one this record wires:

> **A navi provider is discoverable only if the operator declares the
> registration.** A navi registers a signed rendezvous record for its own
> service **only when its operator declares the registration** — default off,
> consistent with ADR 0031's discovery-off-by-default and with ADR 0061's
> registration path. Absent that declaration the provider is **direct-only** …
> Discovery still informs and never widens: a registration makes the provider
> *findable*, never *permitted* …

The pieces were already in place and reused rather than invented.
[ADR 0061](./0061-service-rendezvous-registration-and-relay-surface.md) built
the register path — the record (`rendezvous.ServiceRecord`, carrying the
service's `Declaration` rather than restating it), `SignServiceRecord` /
`VerifyServiceRecord` over a caller-supplied key resolver, the TTL bounds, and
the relay's `/navi/service/1` surface — and decision 7 explicitly left
*"whether a navi registers ITSELF"* to the operator (ADR 0061 open question 4),
which ADR 0064 decision 4 answered. `service/p2p`'s `Client.Register` is the
libp2p client half, and `navi/servicereg.go` is the navi's QUERY half. Nothing
wired a navi's own SERVE path (ADR 0064, NAVI-563 U6) to the register path; U3
exercised it only from tests and the standalone SDK.

What was left open was the **spelling** — how an operator declares the
registration — and the cadence. ADR 0064 decision 4 fixed the behaviour (opt-in,
findable-not-permitted) but not the API. This is a **short amending record**: it
wires decision 4, chooses the public spelling, and reopens nothing.

## Decision

1. **The registration is a distinct composition option,
   `navi.WithServiceRegistration(relays…)` — not a clause on `WithService`.**
   `WithService`'s variadic list is a list of `ServiceOp` (the SERVED surface,
   ADR 0064 decision 2); a registration clause there would be a second kind of
   thing in one list and would read as an operation. The registration has its
   own failure modes (no service to register, no host, no identity, no scope)
   and its own lifecycle (an outbound refresh loop rather than an inbound
   handler), so a separate option names it honestly. **Absent it, behaviour is
   byte-for-byte unchanged**: nothing registers, the provider stays direct-only,
   and no registration door appears — the fail-closed default (ADR 0031
   decision 3, ADR 0064 decision 4). The chosen form is `WithServiceRegistration`
   rather than an option on `WithService` for the same reason the ADR 0064
   spelling was chosen narrowest: the declaration reads off `main.go`.

2. **The scopes a record is published to are the navi's EXISTING discoverability
   vocabulary — `WithPeerScopes` (ADR 0042 decision 6) — not a second scope
   list.** ADR 0061 decision 5 makes the declared scope *the* discoverability
   decision and says a record registered to no scope is listed to nobody, so a
   declared registration with **no declared scope fails at assembly**, naming the
   missing declaration, rather than silently registering into the void. A second
   scope argument on `WithServiceRegistration` was rejected: two vocabularies for
   one question, when ADR 0042 decision 6 already fixed the vocabulary. (If
   service scopes are ever to be decoupled from presence scopes, that is a new
   option and a new ADR.)

3. **The record is built FRESH and re-signed at each push, and the push
   refreshes at HALF the TTL.** The record carries an absolute
   `PublishedAt`/`ExpiresAt` window (ADR 0061 decisions 2-3), so a stale blob is
   a refused blob at a verifier — the window must be re-anchored to now. The TTL
   is `navi.DefaultAssertionTTL` (one hour), matching `rendezvous.DefaultTTL`
   and the presence assertion, and the door refreshes at half of it with a short
   (~5s) retry backoff while a push fails — the exact shape
   `navi/peerlink.go`'s `refreshLoop` uses for the presence assertion (ADR 0042
   decision 1). A failed first push is not a Start failure: the refresh loop
   retries, and a navi whose relay is down still serves its service directly.

4. **The register path is U3's, reused unchanged; the door is the navi's own.**
   The push is `rendezvous.NewServiceRecord` → `rendezvous.SignServiceRecord`
   with the navi's **own identity key** (the key that IS its PeerID, ADR 0031
   decision 2) → `service/p2p`'s `Client.Register` at **each declared relay**
   (ADR 0061 decision 6, declared-relays-only). The relay holds the **opaque
   signed blob** and the labels declared **in the clear beside it** — the service
   name, the scope list, the TTL — and never parses, re-signs, or edits the
   record (ADR 0061 decision 3). The record carries the composed
   `service.Declaration` (the `WithService` operations), so the operations a
   consumer reads in a discovery answer are the very ones it will bind as tools
   — one schema, not two (ADR 0032 decision 1). The door
   (`navi/serviceregister.go`) is a `connector.Connector` **built by the navi**,
   a deliberate sibling of the QUERY half (`navi/servicereg.go`) rather than a
   clause on `serviceProvider`: serving (an inbound handler) and publishing (an
   outbound refresh loop) are different lifecycles, and folding them would make
   a registration failure look like a serve failure.

5. **Discovery still cannot widen anything.** A registration makes the provider
   **findable, never permitted**: a consumer verifies the record against a key it
   **already pins** (ADR 0042 decision 2, ADR 0061 decision 4), so an unpinned
   provider is listed to nobody, and adding a service connector stays a human's
   act (ADR 0032 decision 8). A direct-only navi — one that declares no
   registration — is listed by nobody, exactly as ADR 0064 decision 4 requires.

## Consequences

- **ADR 0064 decision 4 is wired.** An operator declares
  `navi.WithServiceRegistration(relayAddr)` beside `navi.WithService` and
  `navi.WithPeerScopes`, and the navi publishes a signed record for its served
  service to each declared relay — findable by any consumer that pins its key.
  Absent the option, the provider is direct-only and nothing changes.
- **The register half and the query half sit beside each other.**
  `navi/serviceregister.go` (REGISTER) and `navi/servicereg.go` (QUERY) share the
  same relay-dial discipline and the same "declared relays only, opaque blob,
  pinned-key verification" rules, so the two halves of the rendezvous read as one
  surface.
- **No new wire contract, no new protocol ID, no new frame.** U3's record, codec,
  relay surface, and `service/p2p` client are reused unchanged (ADR 0064 decision
  5). The door is composition plus the existing register path.
- **The fail-closed default holds.** A registration with no relay, no service to
  register, or no scope fails at assembly; one that cannot reach a host or a key
  fails when the door is built — never a silent no-op. A navi that declares no
  registration is byte-for-byte unchanged, and the existing U6 serve checks
  (a malformed or undeclared service) still fail.
- **What this does NOT reopen.** ADR 0064 decisions 1–5 stand; ADR 0064 open
  questions 1 and 3 (the served-surface spelling, the portal-side view) remain as
  they were. ADR 0061 open question 3 (whether a scope is authorized by a `pub:`
  grant) is carried forward, not settled here — a registration currently trusts
  the operator's own declaration.

## Alternatives considered

- **A clause on `WithService`, e.g.
  `WithService(name, ops…, WithRegistration(relays…))`.** Rejected: it makes the
  registration's presence invisible in a signature whose type is `...ServiceOp`,
  and it puts a second kind of thing in one list — a registration would read as
  an operation. A separate option names the distinct declaration and its distinct
  failure modes (decision 1).
- **A second scope argument on `WithServiceRegistration`.** Rejected: two
  vocabularies for one question. ADR 0042 decision 6 already fixed the
  discoverability vocabulary, and the presence assertion and the peer link
  already assert the same scopes — reusing them keeps "what I publish to" one
  declaration (decision 2).
- **Folding the register half into `serviceProvider`.** Rejected: serving and
  publishing are different lifecycles with different failure modes; folding them
  would make a registration failure look like a serve failure, and the health
  view could not tell the two apart (decision 4).
- **A single push at Start, relying on a long TTL.** Rejected: the record carries
  an absolute window (ADR 0061 decision 2), so a single push guarantees only that
  the provider is listed for one TTL and then vanishes silently. The half-TTL
  refresh keeps it listed without the operator thinking about it, and matches the
  presence assertion's cadence (decision 3).
- **Signing with a fresh key, or re-signing the blob at the relay.** Rejected:
  the key that signs the record IS the navi's PeerID (ADR 0031 decision 2), which
  is what a consumer pins; and a relay that could re-sign would be the authority
  ADR 0061 decision 3 excludes. The relay holds an opaque blob and re-signs
  nothing.
- **Registering by default, so a serving navi is always discoverable.** Rejected:
  ADR 0064 decision 4 and ADR 0031 fix discovery-off-by-default. A registration
  is an operator's declaration, and a navi that declares none is exactly what it
  was before discovery existed.

## Open questions

1. **Whether publishing to a scope should be a `pub:` capability in the navi's
   own policy** (ADR 0042 open question 5, ADR 0061 open question 3), which would
   make service discoverability itself an authorized act rather than a
   declaration the operator trusts. Carried forward, not settled here.
2. **Whether the record should carry a monotonic publication counter**
   (ADR 0061 open question 2), so a provider registered at two relays has an
   ordering between two shadows. Carried forward.
3. **Whether the discovery surface (ADR 0032 decision 8, ADR 0061) should show
   the relay a registration came from** as a first-class fact in the navi's own
   health view, beside the provider's own listen addresses. A portal-lane
   question, not settled here.
