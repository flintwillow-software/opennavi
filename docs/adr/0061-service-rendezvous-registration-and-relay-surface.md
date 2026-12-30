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
  - rendezvous
  - relay
  - discovery
  - security
---

# 0061 — The service rendezvous: the registration record and the relay's service surface

## Context

[ADR 0032](./0032-service-exposure-over-p2p.md) decided that a service exposed
over the navi p2p transport is **consumed like any other connector** (decisions
1-6), and that discovery is a **federated rendezvous network** (decision 7)
which **informs and never widens capability** (decision 8). It left the
rendezvous mechanism itself open — open question 1, "what a service record
carries (name, provider, operations, version), its TTL, and how a consumer
verifies a provider's claim (a signed record, presumably)" — and open question
3, "whether a consumer may use only relays it declares, and how a relay's
results are verified".

The first three units of the decomposition have since landed: `service/` (the
protocol contract and the standalone provider SDK), `service/p2p` (its libp2p
adapter), and `connector/service` (the client half). So there is now a concrete
`Declaration` for a record to publish, and a concrete call for a consumer to
make once it has found a provider. What is missing is the middle: **how a
provider says it exists, and how a consumer finds it**.

Three pieces already exist and this record reuses rather than reinvents:

- **The relay's posture and its opaque-blob discipline.** `internal/relay`
  serves `/navi/presence/1` and `/navi/mailbox/1`: a navi PUSHES a signed
  assertion, the relay stores and forwards the **opaque, signed blob** under the
  connecting peer's PeerID with a TTL, a querier asks for a scope and gets the
  stored blobs back, and **the relay caches — it does not decide**. ADR 0042
  decision 2 gives this its name: the **Tor v3 descriptor** discipline, where
  the middleman is untrusted by construction. ADR 0059 decision 5 is the
  presence assertion implemented (`navi/presence.go`).
- **The pinned trust store.** ADR 0042 decision 3: keys are provisioned out of
  band, TOFU is the onboarding path, and there is **no certificate authority**.
  `navi/trust.go` is that store; a verifier resolves a reference against it.
- **The identity binding.** ADR 0031 decision 2: a navi's PeerID **is** its
  Ed25519 principal key. `navi/presence.go` already derives the PeerID a pinned
  key yields and refuses an assertion that claims another — because a claimed
  PeerID that does not derive from the pinned key is a forgery attempt.

**The constraints.**

- **The relay is infrastructure, not an authority** (ADR 0024 decision 5, ADR
  0042). It has no principal, holds no policy, and must not be able to forge a
  provider or a claim about one.
- **Discovery informs; it never widens** (ADR 0032 decision 8). A discovery
  answer tells a human that a service exists and how to add it; it never adds a
  connector, a tool, or a grant.
- **The provider SDK is standalone** (ADR 0032 decision 3). A provider that is
  not a navi — GitHub, sruth, smial — must be able to register without
  importing the composition root.
- **Trust mutation is never a runtime path an agent can reach** (ADR 0006,
  ADR 0013, ADR 0042 decision 11). Verifying a record against a pin is not
  trust mutation; **creating** a pin is, and stays the operator's act.

## Decision

1. **The rendezvous surface is one relay protocol, `/navi/service/1`, with two
   verbs.** It sits beside `/navi/presence/1` and `/navi/mailbox/1` and follows
   their naming and their framing: a one-byte verb, then length-prefixed frames.
   A **register** pushes a signed record; a **query** names a scope and a name
   and receives the matching records. It is deliberately NOT
   `/opennavi/service/…`: `/opennavi/service/1.0.0` is the **provider↔consumer**
   protocol (ADR 0032 decision 1) and a second ID under the same prefix would
   invite exactly the confusion this record exists to prevent. The rendezvous
   surface is the **relay's**, so it takes the relay's namespace.

   ```
   register: 0x01 <u16 scopeCount>{<scope>} <u32 ttlSecs> <name> <record>
             → submit ack: one frame, [0x01] = stored
   query:    0x02 <scope> <name>
             → each matching record as one frame, then an empty frame (end marker)
   ```

   An empty `<name>` on a query means "every name in the scope"; an empty
   `<scope>` means "everything this relay holds". The push is synchronous — the
   relay acks a stored record — exactly as presence is.

2. **The registration record is the service's `Declaration`, plus who is
   publishing it and for how long.** The record **carries `service.Declaration`
   rather than restating it**, so the operations a consumer sees in a discovery
   answer are the very `Operation`s (name + `tool.Def`) it will bind as tools —
   one schema, not two (ADR 0032 decision 1), and adding an operation remains a
   declaration rather than a wire change.

   ```go
   // service/rendezvous: the record, and the signed form the relay stores.
   type ServiceRecord struct {
       Version     int                  `json:"v"`              // the rendezvous wire version
       Name        string               `json:"name"`           // the service name (Declaration.Name)
       Provider    string               `json:"provider"`       // the publisher's principal ref (navi:<name> | service:<name>)
       PeerID      string               `json:"peer_id"`        // the publisher's libp2p PeerID
       Declaration service.Declaration  `json:"declaration"`    // name, version, operations — REUSED, not duplicated
       Addrs       []string             `json:"addrs,omitempty"`// where the provider can be dialed (see decision 3)
       Scopes      []string             `json:"scopes,omitempty"`// the scopes this record is published to
       PublishedAt time.Time            `json:"published_at"`
       ExpiresAt   time.Time            `json:"expires_at"`     // the TTL, as an absolute instant
   }
   type signedServiceRecord struct {
       Record ServiceRecord `json:"r"`
       Sig    []byte        `json:"sig"`
   }
   ```

   `Version` is the **record** wire version (negotiated by refusal, never
   guessed — the `service.WireVersion` discipline). The service's own version
   is `Declaration.Version`, advisory, and is not restated. `Addrs` and `Scopes`
   are the two fields beyond the operator's list, and each earns its place:
   **`Addrs`** because a discovery answer that cannot be dialed is not a
   discovery answer (a consumer with only a PeerID and no address has nothing to
   connect to), and **`Scopes`** because a scope is ADR 0042 decision 6's
   discoverability vocabulary — reusing it rather than inventing a second one is
   what keeps the relay holding a label instead of a rule.

3. **The record is stored and forwarded as an OPAQUE SIGNED BLOB. The relay
   never re-signs, edits, or interprets it.** The publisher signs the canonical
   JSON of the record with its principal key (the same key that **is** its
   PeerID, ADR 0031 decision 2), and the relay stores the signed form verbatim.
   The relay indexes the blob only by **labels the publisher declared in the
   clear beside it** — the service name, the scope list, the TTL — and never by
   reading the record, exactly as presence indexes by the publisher's declared
   scopes. This is ADR 0042 decision 2 reused verbatim: the Tor v3 descriptor
   shape, where the middleman is untrusted by construction. The relay **caches
   with a TTL and never decides**; a restart loses warmth, never correctness.

4. **A querier verifies each record against a key it ALREADY PINS, and drops
   expired or unverifiable ones.** Verification is the querier's job and runs in
   this order, each step fail-closed:

   - decode the signed form; an undecodable blob is dropped;
   - `Version` must be the rendezvous version the querier speaks;
   - resolve `Provider` against the querier's **own** trust store
     (`navi/trust.go`); an **unknown principal is refused** — discovery never
     onboards trust (ADR 0042 decision 3: TOFU is the trust store's decision,
     made by an operator, not a discovery answer's);
   - verify `Sig` over the canonical record against the **pinned** key. The
     carried identity **identifies which pin to use; it never establishes
     trust** (ADR 0042 decision 2). A record that arrived with its own key
     proves nothing;
   - the identity binding: `PeerID` must be the PeerID the **pinned** Ed25519
     key derives, or the record is a forgery attempt (ADR 0031 decision 2, the
     check `navi/presence.go` already performs);
   - drop a record past `ExpiresAt`, or published more than the clock skew in
     the future (the two-minute agreement of ADR 0059 decision 6);
   - `Declaration.Validate()` must pass — a record whose declaration is
     malformed (no operations, an operation with no input schema) is dropped,
     because a declaration that cannot be served is not one to hand a human.

   One bad record never poisons the others: each is verified independently and
   a refusal is reported, not swallowed.

5. **The query names a scope and a name, and the relay answers only within
   them.** A relay holds a label, not a rule (ADR 0042 decision 6): the scope a
   publisher chose **is** its discoverability decision. A record registered to
   no scope is listed to nobody. The relay may withhold a record and the design
   tolerates it (ADR 0042 decision 9) — a relay's answer is a **hint**, and a
   consumer that knows a provider's address from its own configuration can
   still reach it.

6. **A consumer uses only relays it declares, and there is no CA.** Open
   question 3 is settled as follows, and it is the **operator's** decision,
   recorded here rather than guessed in code:

   - **Declared relays only.** A consumer queries the relays its own
     configuration declares (`navi.WithPeerRelays`), never a relay a result
     pointed it at. A relay can therefore withhold or lie about *what exists*,
     but cannot extend the set of parties the consumer trusts.
   - **Pinned-key verification, per decision 4.** Every returned record is
     verified against a key the consumer already pins; the relay is never a
     source of keys.
   - **No certificate authority.** There is no authority that signs keys or
     attests a provider's identity — the pin is the anchor (ADR 0042 decision 3,
     and the alternative ADR 0042 already rejects). Onboarding a new provider's
     key is **TOFU or out-of-band provisioning, an operator's act**, and adding
     a service connector remains a rebuild or a config change (ADR 0032
     decision 8). Discovery proposes; a human grants.

7. **The record type and the codec are a public contract package;
   `internal/relay` is only the serving half.** The layering follows ADR 0004
   and the `service/` ÷ `service/p2p` split already established:

   - **`service/rendezvous/`** — the contract: the protocol ID, the verbs, the
     TTL and size bounds, `ServiceRecord` and its signed form, `SignServiceRecord`
     / `VerifyServiceRecord` (a pure crypto seam over a caller-supplied key
     resolver, so a provider verifies too), and the frame codec. Closure:
     stdlib + `service` + `principal` — **no libp2p, no navi** — because a
     provider that runs the SDK as its own process must be able to build, sign,
     and frame a record without pulling in a host (ADR 0032 decision 3).
   - **`service/p2p/`** — gains the libp2p **client** half beside its existing
     server adapter: `Register` and `Query` over a `host.Host`, so a standalone
     provider registers from its own process and a navi registers from its own
     host. Keeping libp2p here is what keeps it out of `service/rendezvous`'s
     closure, the same reason `service/p2p` exists at all.
   - **`internal/relay/`** — the **serving** half: `ProtocolService =
     rendezvous.ProtocolID`, the two verbs, the TTL cache, the opaque store, and
     the scope/name index built from the publisher's declared labels. It never
     parses the record. `relay.Start()` registers it alongside presence and
     mailbox, so `cmd/navi-relay` and a navi-hosted relay (ADR 0042 decision 8)
     both gain it with no new flag.
   - **`navi/servicereg.go`** — the navi's **querier**: query the declared
     relays over the navi's host, verify each record against the pinned trust
     store, drop the rest, and dedupe. It reuses `navi/peerlink.go`'s relay dial
     and frame helpers rather than writing a second client, and it is what
     ADR 0032 decision 8's discovery surface (a later unit) reads.

   **What this record does NOT settle: whether a navi registers itself.** Open
   question 5 — a navi provider as a service or as a portal — is the operator's
   and is not decided here, so U3 wires **no** navi-as-provider registration.
   The register path is exercised by the provider SDK and by tests; a navi that
   exposes a service reuses it when question 5 lands. Flagged, not guessed.

## Consequences

- **A provider can be found without being trusted for it.** Registration costs a
  signed blob; being listed is not permission, and permission is not
  reachability (ADR 0042 decision 5).
- **The relay stays disposable and dumb.** It holds an opaque blob, a declared
  name, a declared scope list, and an expiry — no policy, no plaintext, no
  ability to forge. A restart re-registers.
- **The record cannot drift from the contract.** It *carries* the
  `Declaration`, so a discovery answer's operations are the operations a
  consumer binds — one schema, not two.
- **Verification is a cost the querier pays, per record.** Pinned-key
  verification and the PeerID binding are not free, and a relay can return many
  records; the bound is the same one presence already carries (a per-relay cap
  on what is stored and what a query returns).
- **A registration is only as good as the clock.** An absolute `ExpiresAt`
  makes the signer↔verifier clock agreement load-bearing again (ADR 0042, ADR
  0059 decision 6), which is why the skew is shared with the envelope and the
  presence assertion rather than invented a third time.
- **Discovery still cannot widen anything.** The answer names a provider and its
  operations and explains how to add it; adding it is a human's act (ADR 0032
  decision 8).

## Alternatives considered

- **One protocol ID under `/opennavi/service/…`, e.g.
  `/opennavi/service/register/1`.** Rejected: `/opennavi/service/1.0.0` is the
  provider↔consumer protocol, and a second ID sharing the prefix reads as the
  same protocol with a different version. The rendezvous surface belongs to the
  relay, so it takes the relay's namespace and framing.
- **The relay parses the record to index it by service name.** Rejected: it
  makes the relay a reader of signed material and a candidate authority on its
  contents. The publisher declares the name and scopes **in the clear beside the
  blob**, exactly as presence declares its scopes — the relay holds a label, not
  a rule (ADR 0042 decision 6).
- **A record that restates name/version/operations instead of carrying the
  `Declaration`.** Rejected: it would be a second schema for the same contract
  and would drift the moment an operation changed — the mistake ADR 0032
  decision 1 exists to prevent.
- **The relay verifying records, so a querier can skip the check.** Rejected:
  a relay that could attest a provider would be the authority ADR 0024 decision
  5 and ADR 0042 exclude, and a compromised relay could then forge a provider.
- **A certificate authority for service providers.** Rejected for the same
  reason ADR 0042 rejects one for peers: an authority that signs keys is a trust
  authority, and the design has none. The pin is the anchor.
- **Querying any relay a result names (transitive discovery).** Rejected: it
  lets one relay extend the trust set by pointing at another, which is the
  opposite of "declared relays only". Cross-relay fan-out stays opt-in and
  declared (ADR 0042 decision 7).
- **A single shared directory the relay keeps, keyed by name.** Rejected as the
  primary shape: it is a central registry with a central operator, and it
  reintroduces the "one point of failure, one trust anchor" ADR 0042 refuses.
  Scope-keyed, per-publisher records keep it federated.
- **No TTL, relying on re-registration to overwrite.** Rejected: an ephemeral
  relay is expected to lose state, and a record with no expiry would make a
  stale listing indistinguishable from a live one after a relay restart.

## Open questions

1. **Whether a query should return a bounded page** (a limit plus a cursor) once
   a scope holds many services, or whether a per-relay cap on the answer is
   enough.
2. **Whether a record should carry a monotonic publication counter**, so a
   provider registered at two relays has an ordering between two shadows —
   ADR 0042 open question 2 and ADR 0059 open question 2, now with a third
   consumer.
3. **How a scope is authorized** — whether publishing to `team/alpha` is a
   `pub:` grant in the navi's own policy (ADR 0042 open question 5), which would
   make service discoverability itself a capability. Carried forward, not
   settled here.
4. **Whether a navi registers itself** — ADR 0032 open question 5, and the
   reason U3 wires no navi-as-provider registration.
   Settled: a navi registers itself only when its operator declares it
   ([ADR 0064](./0064-navi-as-a-service-provider.md) decision 4), and the
   declaration spelling and cadence are [ADR 0067](./0067-navi-service-registration.md).
5. **The onboarding flow's shape** (ADR 0032 open question 4): the discovery
   tool is decided (decision 8); whether the grant is a portal view or a
   composition/config change follows ADR 0042 decision 11's precedent (trust
   mutation is a portal capability, never a tool) and awaits confirmation.

## Related

- [ADR 0032](./0032-service-exposure-over-p2p.md) — the service protocol and
  the rendezvous decision this implements; this record settles its open
  questions 1 and 3
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — the Tor v3
  descriptor discipline (decision 2), the pinned trust store (decision 3), the
  scope vocabulary (decision 6), and the three layers (decision 5)
- [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) — the presence
  assertion and relay protocol this surface sits beside, and the clock skew
- [ADR 0031](./0031-navi-peer-network.md) — the transport, and the PeerID-is-the-key
  binding the record's verification relies on
- [ADR 0024](./0024-navi-relay.md) — the relay's posture: authenticates and
  routes, never authorizes
- [ADR 0004](./0004-component-packages-public-implementations-private.md) — why
  the record and codec are a public contract package and the relay is not
- `navi/presence.go`, `navi/trust.go`, `internal/relay/relay.go` — the
  precedents this record reuses rather than restates
- NAVI-563 — the increment; U3 is this record's unit
