---
status: accepted
date: '2026-12-30'
supersedes: []
amends:
  - ./0023-connector-inbound-subscriptions-and-transport.md
tags:
  - adr
  - identity
  - trust
  - connector
  - security
  - authorization
  - oidc
---

# 0068 — Cross-provider identity links: a connector resolves an author to a principal through the trust directory

## Context

A navi receives work from people who are not in its binary. A Discord message, a
GitHub comment, a Huly issue assignment, an OIDC session: each arrives through a
connector, and each is *someone's* act — but today the navi cannot say whose. The
pieces that answer the question already exist and were left deliberately
unjoined.

[ADR 0021](./0021-principals-trust-and-policy.md) fixed the shape. Its
**decision 4** is the anchor:

> **Identity data is resolved at runtime.** Which principals exist, their
> authenticators, their group membership, and their claims come from a trust
> source. Runtime resolution never introduces a capability or a policy.

Its **decision 6** names the sources (*"principals inline in the navi definition,
an OIDC identity provider, or a keyed trust store"* — the reference compiled, the
contents resolved at runtime), its **decision 7** draws the boundary a link must
not cross (*"the identity provider supplies identity and claims; the navi
supplies policy"*), its **decision 8** types the credential per principal kind
(*"humans authenticate through an OIDC session; services and peer navis present
an Ed25519 keypair"*), its **decision 10** gives the navi its own service
principal `navi:<name>`, and its **decision 12** requires that every trust event
be audited, separately from the interaction record.
[ADR 0060](./0060-runtime-trust-and-policy-documents.md) **decision 1** then
named the trust store for what it already is — *"The trust store is the identity
directory, and it is pluggable"* — and decision 8 made it read at each decision,
so a change lands on the next request.

What the trust directory holds **today** is principals and keys:
`navi/trust.go`'s `trustStoreDoc` is `principals: [{ref, claims, groups, keys}]`,
each key typed, windowed and revocable. There is **no record that says a provider
account belongs to a principal** — no `discord:<snowflake>`,
`github:<user id>`, `huly:<Person id>`, `oidc:<issuer>/<sub>`.

**The gap is real and recorded here.** A connector's inbound path enqueues its
thought with `thought.Origin` left **zero** — the connector stamps
`Metadata["principal"]` and nothing else — so authorization and attribution fall
back to the navi's own service principal `navi:<name>` (`navi/access.go`
`serviceRef`, ADR 0021 decision 10): an inbound event is attributed to *the navi
itself*, not to the human who caused it. ADR 0023 **decision 2** recorded exactly
this as a deliberate retrofit point:

> Each inbound stimulus is attributed to a principal named at composition
> (ADR 0021 decision 10) … A connector may act as its own principal or as
> `navi:<name>`. **Until the principal model lands, the origin is the current
> identity string — this is the retrofit point, recorded so it is deliberate.**

The peer path shows what the joined version looks like. ADR 0059 **decision 7**
(and the envelope rules of the superseded ADR 0046, decisions 1 and 3) makes an
inbound peer message *"a thought attributed to the peer principal (`Origin` +
`OriginInfo{Transport: "libp2p", Channel: "peer"}`)"*, resolved through the
receiver's own trust store — verify, then attribute, then enqueue. Connector
inbound is the one inbound path that does not do this, because until now there
was nothing to resolve *against*.

What was left open was the spelling of a link, where it lives, who may write one,
and how a connector hands up the evidence for it. This record decides those. It
is a **design record only — no code**: it fixes the shape the linking slices
(NAVI-941, NAVI-939, NAVI-942/943/944) implement, and it discharges the retrofit
point ADR 0023 decision 2 left.

## Decision

1. **The trust directory is the ONE place a provider account links to a
   principal.** A link is a record in the trust store — the identity directory of
   ADR 0021 decision 4 and ADR 0060 decision 1 — carrying a **provider** and a
   **stable subject** on the provider's side, and a `principal.Ref` on the navi's
   side: `discord:<snowflake>`, `github:<numeric user id>`, `huly:<Person id>`,
   `oidc:<issuer>/<subject>` → `user:alice@example.com`. A provider's *account
   identifier* is the **subject**, never a display name or a handle that can be
   changed by its owner; the provider's *namespace* names the service the account
   lives on. Links are **operator-declared**, **reloaded at runtime** with the
   rest of the trust document (ADR 0021 decision 4, ADR 0060 decision 8 — the
   document is read per decision, so a new link lands without a rebuild), and
   **audited in the trust ledger** when they are exercised or refused (ADR 0021
   decision 12). One surface, because two would drift: a link table on a
   connector could not be audited with the trust store's other events, and a
   principal resolved from one table could not be checked against the other.

2. **A link is identity data, never a permission.** Linking `discord:<snowflake>`
   to `user:alice` grants nothing on its own: it says *who acted*, and
   authorization still runs against the compiled policy as that principal, with
   ADR 0021 decision 11's rules unchanged (default deny, explicit deny wins, an
   allow required, intersect the ceiling). Runtime resolution never introduces a
   capability or a policy (ADR 0021 decision 4, ADR 0060 decision 1); a link
   that carried a grant would be exactly the runtime-granted capability ADR 0006
   forbids.

3. **A connector hands up EVIDENCE; the navi resolves it through a narrow seam.**
   A connector presents `(provider, subject)` — facts about the request it
   received, not an assertion of identity — and receives a `principal.Ref` back
   (or a refusal). The seam is the **`portal.Authenticator` shape**
   (`portal/credential.go`): `Authenticate(ctx, cred) (principal.Ref, error)`,
   satisfied structurally by the navi, exactly as ADR 0022 decision 8 resolves
   trust for portals (*"a portal asks the navi to authenticate a connection …
   Portals do not evaluate policy"*). The connector **never names a principal
   itself** and never holds the link table; the navi owns resolution, refusal,
   and the ledger entry. A connector that could resolve identity itself would be
   a second policy engine beside the navi's.

4. **Per-connector opt-in is a build-time subscription declaration, off by
   default.** Following ADR 0023 decision 1 (*"a subscription is a build-time
   declaration … runtime may narrow … and may never add"*), whether a connector's
   inbound work resolves its author is declared **where the subscription is
   declared**. Absent the declaration the connector behaves exactly as it does
   today: its inbound work acts as its declared service principal (ADR 0023
   decision 2) and no link is consulted. A runtime setting may **narrow** this
   (disable a declared resolver) and may never add one — the injection boundary
   of ADR 0013 that ADR 0023 decision 1 protects: a prompt cannot open an inbound
   path, and it must not be able to open an *identity* path either.

5. **On a hit, `thought.Origin` is the resolved principal and `OriginInfo`
   carries the facts.** A resolved inbound event produces a thought whose origin
   is the **human's** principal, with `OriginInfo` naming the binding facts (the
   connector, its transport, and the channel/provider the account lives on) —
   the shape the peer path already uses (ADR 0059 decision 7, ADR 0046 decision
   2: verify, then attribute, then enqueue). Nothing else has to change for the
   rest of the system to follow: `originActor`/`toolAuthorize` authorize as that
   principal (ADR 0022 decisions 2 and 9), principal-scoped memory partitions to
   it (ADR 0053 decision 2 — *"a thought's acting subject is `t.Origin` when
   non-zero"*), the interaction record attributes the work to the person who
   asked, and policy conditions over transport and channel (ADR 0060) see the
   real context. **One mechanism, not a second one beside the fallback.**

6. **On a miss, fail closed — and record it.** No link matching
   `(provider, subject)`: the event falls back to the subscription's **declared
   service principal** (ADR 0023 decision 2), or is **dropped** when the
   subscription requires a known author — either way the miss is **logged** and
   appended to the **trust ledger** as a refusal-shaped event (ADR 0021 decision
   12), naming the identity, the mechanism and the outcome and never a credential
   (ADR 0027 decision 5). Authorization fails closed on a missing principal
   (ADR 0022 decision 9); the declared service principal is what keeps that from
   disabling the runtime's own machinery (ADR 0021 decision 10), and it stays the
   fallback rather than becoming a silent success.

7. **Duplicate links are refused at load; an unknown subject resolves nothing.**
   One `(provider, subject)` maps to **exactly one** principal: a document
   declaring the same provider-and-subject twice **fails to load**, the way
   `navi/trust.go`'s `parseTrustStore` already fails a malformed document rather
   than silently taking the last entry — fail closed at load, not at request, so
   an ambiguous link is an operator's error and never a race. A subject with no
   link resolves to nothing (decision 6), and a link naming a principal the trust
   store does not carry resolves to nothing either — the link indexes principals,
   it does not create them.

8. **No self-asserted linking.** A connector, a peer, a tool, or a model can
   never create or mutate a link. Links come from the operator's trust document
   (decision 1), and — if a grant flow is ever built — from an **authorized
   portal capability** under the compiled policy (ADR 0042, ADR 0058: trust
   mutation is a portal capability, never a tool call), with the acting operator
   recorded as `By` in the ledger (ADR 0021 decision 12). In particular **a chat
   command can never link an account**: ADR 0021 rejects trust-on-first-use and
   any prompt-reachable mutation of trust, and a message that could say "link me
   to Alice" would be precisely that. Linking is an operator's act, out of band,
   exactly as onboarding a provider key is (ADR 0042 decision 3).

9. **OIDC unification: the principal is `user:<name>`, and the token's issuer and
   subject are among its links (option (b)).** A verified OIDC token resolves to
   a principal named for the **user**, with `oidc:<issuer>/<subject>` listed
   among its links, so `VerifyToken` (`navi/trust.go`) consults the **link
   index** instead of minting a principal reference from the token's claims. This
   is chosen over naming the principal after the token's subject (option (a))
   because it keeps **one link vocabulary** — a Discord account, a GitHub account
   and an OIDC login are the same kind of fact about the same principal — and
   because the principal's **reference then does not change** when the IdP or its
   subject claim changes. **No concrete blocker was found in ADR 0021, 0022, 0023,
   0046, 0053, 0059 or 0060 to force option (a)**: decision 8 of ADR 0021 types
   the human credential as an OIDC session and does not require the reference to
   be derived from the claims, and ADR 0060 decision 1 already treats the store
   as the identity directory. So (b) is recorded as the decision, and (a) is
   rejected in the alternatives below rather than left ambiguous.

10. **The recorded existing gap, stated plainly.** Today a connector's inbound
    path leaves `thought.Origin` zero, so its work is authorized as
    `navi:<name>` (`navi/access.go` `serviceRef`, ADR 0021 decision 10) — the
    navi is credited with what a person did. **This record does not fix it in
    code** (docs only): it names the gap as the thing the linking seam closes and
    fixes the shape that closes it. Until the seam lands, the service-principal
    fallback remains the behaviour, and a reader should treat every
    connector-originated thought's origin as the navi's own.

## Consequences

- **One link surface, one resolution seam, no new permission vocabulary.** Links
  live in the trust directory (ADR 0060 decision 1); a connector presents
  evidence to the `portal.Authenticator`-shaped seam and receives a
  `principal.Ref`; authorization, memory, attribution and conditions all follow
  from `thought.Origin` with no new mechanism. Nothing in the capability
  vocabulary moves.
- **The trust store's document grows a links section.** `trustStoreDoc` today is
  `principals` and `keys`; a link record joins it, reloaded with the rest of the
  document (ADR 0060 decision 8) and audited with the rest of the trust events
  (ADR 0021 decision 12). A malformed or ambiguous document still fails to load.
- **Connector-originated work gains the attribution it lacks.** Today it is
  attributed to the navi; with a declared resolver and a link it is attributed to
  the person, and a miss is a logged, ledgered refusal instead of a silent
  fallback — which is what makes the fallback's frequency measurable.
- **OIDC principals get stable references.** `user:<name>` does not move when an
  issuer or subject claim changes, and its links are one more entry in the same
  vocabulary as the provider links.
- **The peer path and the connector path converge.** Both resolve an inbound
  author through the navi's own trust store before attributing a thought; the
  connector path simply had no directory to resolve against until now.
- **What this does NOT reopen.** ADR 0021 decisions 4, 6, 7, 8, 10, 11 and 12;
  ADR 0022 decisions 2 and 9; ADR 0023 decisions 1 and 2 (decision 2's declared
  service principal is retained as the fallback, and its retrofit point is
  discharged rather than rewritten); ADR 0042 decision 3; ADR 0053 decision 2;
  ADR 0060 decisions 1 and 8. No ADR is superseded.

## Alternatives considered

- **A link table on each connector, rather than the trust directory.** Rejected:
  N tables with no single audit surface (ADR 0021 decision 12), and a principal
  resolved from a connector's private table could not be checked against the
  trust store's principals or groups — the drift ADR 0060 decision 1's "the
  trust store is the identity directory" exists to prevent (decision 1).
- **A connector asserting a `principal.Ref` directly, the navi trusting it.**
  Rejected: it is self-asserted linking — any connector (or anyone who can make
  it emit an event) could claim any principal, including a group's, and the
  navi's policy would authorize a stranger as an admin. ADR 0021 decision 7
  keeps identity with the identity source and policy with the navi; the
  connector hands up evidence and the navi resolves (decision 3).
- **Resolving identity inside the connector, with the trust store passed down.**
  Rejected: it puts the policy engine's identity half in every connector, hands
  a component the trust document, and gives each connector its own idea of what a
  link means. ADR 0022 decision 8 already settled the analogous portal case — the
  navi resolves, the portal receives a principal and never the policy vocabulary
  (decision 3).
- **Linking on by default, so every inbound event is attributed when a link
  exists.** Rejected: ADR 0023 decision 1 makes subscriptions build-time
  declarations and the default fail-closed (ADR 0021 decision 11). Opt-in keeps
  "this connector resolves authors" visible where the navi is composed, and keeps
  a connector whose links are absent behaving exactly as it does today
  (decision 4).
- **Option (a) for OIDC: name the principal after the token's subject.** Rejected
  in favour of (b) (decision 9): it mints a reference out of a claim, so the
  principal's identity moves with the IdP's configuration and its reference is
  spelled differently from every other link's target — two identity vocabularies
  where one will do.
- **A link that also carries a grant, e.g. linking an account "as moderator".**
  Rejected: runtime resolution never introduces a capability or a policy
  (ADR 0021 decision 4, ADR 0060 decision 1), and ADR 0006's ceiling forbids it.
  The grant belongs on the principal (or its group) in the policy document; the
  link only says who acted (decision 2).
- **Trust-on-first-use: the first event from an unknown account creates the
  link.** Rejected: it lets whoever speaks first become whoever they claim —
  ADR 0021 already rejects prompt-reachable trust mutation, and a chat command
  that could link an account is the same hole (decision 8).

## Open questions

1. **Self-service linking verification.** How a human *proves* they own a
   provider account before an operator-declared link is written — a challenge
   posted through the provider, a signed message, an out-of-band token. This is
   grant-flow territory (ADR 0042, ADR 0058) and is carried forward, not settled
   here.
2. **Provider namespace for self-hosted and federated instances.** How a
   self-hosted Forgejo, GitLab or Huly instance is named — by URL, by issuer, by
   an operator-declared alias — so its links do not collide with the hosted
   service's, and so two self-hosted instances cannot claim one namespace.
   Carried forward.
3. **Whether a link carries claims.** Whether a link may carry attributes
   alongside the mapping (an organisation or role the provider asserted), and
   where that boundary sits against ADR 0021 decision 7's "the identity provider
   supplies identity and claims" and decision 8's typed credentials. Carried
   forward.
4. **Group and shared identities.** Whether a link may resolve to a
   group-as-principal — a shared Discord role or a bot account standing for a
   team — and how that composes with ADR 0021 decision 2's accepted
   weaker-attribution trade and decision 5's separate trust and permission sides.
   Carried forward.

## Related

- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, trust, and policy; decision 4's runtime resolution is the anchor, decisions 6/7/8 the source, boundary and credential typing, decision 10 the fallback principal, decision 12 the ledger
- [ADR 0022](./0022-delegated-authorization.md) — delegated authorization; decision 2's `Origin`, decision 8's navi-resolves-trust seam, decision 9's fail-closed rule
- [ADR 0023](./0023-connector-inbound-subscriptions-and-transport.md) — connector inbound subscriptions; decision 1's build-time declaration and decision 2's declared service principal (whose retrofit point this record discharges)
- [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) — peer delivery; decision 7's inbound thought attributed to the peer principal is the model the connector path follows (see also the superseded [ADR 0046](./0046-the-peer-message-envelope-and-delivery.md), decisions 1-3)
- [ADR 0053](./0053-principal-scoped-memory.md) — principal-scoped memory; decision 2 threads `thought.Origin` into memory dispatch
- [ADR 0060](./0060-runtime-trust-and-policy-documents.md) — runtime trust and policy documents; decision 1's "the trust store is the identity directory" and decision 8's per-request evaluation
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — discovery, trust, and trust mutation as a portal capability
- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — capability by omission, the ceiling a link may not cross
