---
status: proposed
date: '2026-12-28'
supersedes: []
amends:
  - ./0024-navi-relay.md
  - ./0029-webhook-inbound-binding.md
tags:
  - adr
  - relay
  - webhook
  - security
  - transport
---

# 0062 — Relay-to-navi auth on the webhook path: the provider signature is the only credential

## Context

ADR 0024 and ADR 0029 disagree, in one place, about who authenticates a
relay-forwarded webhook.

**ADR 0024 decision 5** reads: "A navi authenticates to the relay with its
keypair … The relay authenticates the connection and routes; it does not decide
authorization — the receiving navi does." It describes the relation between a
navi and the relay, in both directions, and the peer half of the relay has
since settled how it is realized: a navi's Ed25519 keypair is its PeerID and
the libp2p transport authenticates the connection (ADR 0031 decision 2,
ADR 0042 decisions 2 and 8 — the dedicated relay service "has no principal, no
policy, no authorization").

**ADR 0029 decisions 8 and 11** read the webhook half the other way: a webhook
is "authenticated by signature, not by a principal"; "the same router and the
same handler serve a direct post and a relay-forwarded one … the relay is not
trusted for authenticity, so the two paths cannot drift"; and the endpoint is
"public and unauthenticated before its signature is checked" (decision 12).

The shipped relay (PR #601, `7057869`) implements the 0029 reading and says so
in a comment rather than guessing: `internal/relay/webhook.go` forwards the raw
body and the request headers verbatim (minus hop-by-hop and the outer ingress's
`X-Forwarded-*`/`X-Real-Ip`), rewrites only the path to the navi's declared
internal route, and **adds no relay credential** — "the relay presents no
principal". On the navi side `navi/webhook.go` is a plain `http.Server` over
`connector.Router`: `connector.Router.ServeHTTP` looks up the path and calls
the connector's handler, which reads the body bounded, verifies the provider
signature over the raw bytes before parsing, and answers the ADR 0029
decision 9 table. There is no gate in front of the router and nothing in
`connector.Deps` or `navi.WithWebhooks` to carry one.

So the current code is consistent with ADR 0029 and silent on ADR 0024
decision 5. NAVI-759 was filed to make the call; NAVI-758 (the k8s deployment
of the relay) is blocked on it, because a relay→navi credential would be
provisioned in the deployment, whereas a signature-only path needs nothing
beyond the routing table.

## Decision

1. **On the webhook path the provider signature is the only credential.** The
   relay→navi hop carries no relay credential: no shared token, no navi
   keypair, no principal. ADR 0024 decision 5 is scoped to the **peer** path
   (the leg where a navi connects to the relay's libp2p host and presents its
   peer identity) and to the **navi's** side of the connection; it does not add
   an authentication requirement to the relay's onward HTTP post to a navi's
   webhook listener. ADR 0029 decisions 8, 11, and 12 govern the webhook path
   whole.

2. **A webhook's authenticity is the provider's signature over the exact
   received bytes, and nothing else** — ADR 0029 decision 4 unchanged: HMAC
   over the raw body for GitHub/Forgejo, Ed25519 over `timestamp + body` for
   Discord, verified **at the navi**, before parsing, on both a direct and a
   relay-forwarded post. A compromised or misconfigured relay can therefore
   drop, delay, or misroute a delivery but cannot inject an event: it does not
   hold the provider secret and cannot forge a signature. That is the property
   ADR 0024 decision 5's "the receiving navi does [decide authorization]"
   actually needs, and it is already delivered.

3. **No relay credential is added in front of the navi's webhook router.** No
   header, no token, no principal, no new `connector.Deps` field, no change to
   `navi/webhook.go` or `connector.Router`. ADR 0029 decision 11's "the two
   paths cannot drift" is the reason: a relay gate would make the relay-forwarded
   post structurally different from the direct one — a different code path, a
   different failure mode, a second credential to rotate — in exchange for a
   property the signature check already gives. A deployment that wants the
   relay to be the only thing that can reach a navi's webhook listener has the
   network layer for it (ADR 0042 decision 5: the relay's IP/CIDR allow-list;
   an upstream address that is not routable from outside), not a credential at
   the application layer.

4. **The path stays one endpoint, and the relay stays a dumb pipe.** The
   routing table's `upstream` + `route` (ADR 0024 decision 6, ADR 0029
   decision 11) are the only things the deployment populates; no per-navi secret
   material crosses to the relay. The relay still forwards the raw body and the
   provider's signature headers verbatim and holds no provider secret (ADR 0024
   decision 4).

5. **If a relay→navi credential is ever wanted, its shape is a principal, not
   a token.** A shared token would be a second, weaker authenticator of the
   same thing the provider signature already proves — bearer semantics, a
   rotation problem, and no identity to attribute — while ADR 0021 gives a navi
   exactly one identity model (a principal with a keypair; `navi:<name>` is a
   principal, ADR 0021 decision 10) and `portal/gateway` already resolves it
   (`Navi-Ed25519` signed requests, `Bearer` for service tokens). A future
   credential would be the relay as a service principal presenting a signed
   request, expressed as an authenticator on the webhook listener, not as a
   bespoke header. This is recorded as the shape to reach for, not built: it is
   a later record's change if a deployment requirement appears (a navi exposed
   directly that wants to accept only relay-forwarded traffic at the
   application layer; a provider scheme that signs nothing; an audit trail that
   must name the relay per delivery).

6. **What the relay's own logs and the navi's webhook-events log record
   changes by nothing.** The navi's events log (ADR 0029 decision 3) records
   the route, the delivery id, the verification outcome, and the outcome; it
   does not gain a "relay authenticated" field, because there is no such fact.

## Consequences

- **NAVI-758 is unblocked** with no credential to provision: the k8s module
  needs the routing table, the ingress/TLS, and the navi upstream addresses,
  and nothing else from this decision.
- **The relay carries no fleet secret.** A compromised relay costs routing
  integrity (it can drop, delay, reorder, or send a delivery to the wrong
  declared route), not event authenticity: it cannot forge a provider
  signature. That is the same trust boundary ADR 0024 decision 4 already drew.
- **One endpoint, one code path, one failure table.** A direct post and a
  relay-forwarded post are the same request to the same router; the ADR 0029
  decision 9 statuses are the only answers, and there is no relay-auth 401 to
  distinguish from a bad-signature 401.
- **A navi that must be reachable only through the relay does that at the
  network layer** — an upstream bound to the cluster/mesh, or the relay's
  CIDR allow-list (ADR 0042 decision 5) — rather than by a second credential.
- **The cost is that the webhook listener is a public, unauthenticated ingress
  before its signature check** (ADR 0029 decision 12 already says so), so the
  navi's own rate limit and body bound remain load-bearing on that listener.
  A navi exposed directly must enforce them; one behind the relay gets the
  fleet edge as well.

## Alternatives considered

- **A shared relay→navi token on a header the relay adds.** Rejected: it is a
  bearer credential with no identity, it must be rotated and provisioned on
  both sides for every navi, it makes the relay-forwarded post a different
  request from the direct one (ADR 0029 decision 11), and it proves only that
  the request came through the relay — not that the event is real, which the
  provider signature already proves.
- **The relay as a mesh principal signing the forwarded post (keypair,
  challenge–response).** Rejected *for now*, not as a shape: it is the right
  shape if a credential is ever needed (decision 5 above), but the dedicated
  relay is infrastructure with no principal and no policy (ADR 0042 decision 8),
  and giving it a principal to prove something the provider signature already
  proves adds a trust anchor and a key distribution problem for no gain.
- **A relay-auth gate in front of `navi/webhook.go`, failing closed.** Rejected:
  it changes the navi's webhook router and `connector.Deps` for a property the
  signature check gives, and it would make a direct post (the same endpoint,
  ADR 0029 decision 11) need a credential it has no way to carry.
- **Move the signature check to the relay and trust the relay's verdict.**
  Rejected long ago (ADR 0024 decision 4, ADR 0029 decision 4): it puts every
  provider secret in the cluster.
- **Leave the conflict unresolved and let the deployment pick.** Rejected: the
  deployment (NAVI-758) is blocked on the decision, and an unwritten choice
  becomes an accident — the shipped relay already implements the 0029 reading
  and a later reader would have to reverse-engineer whether that was intended.

## Open questions

1. **A relay-forwarded delivery's source address.** The relay strips
   `X-Forwarded-*` and `X-Real-Ip` (it does not pass an outer proxy's view
   through), so a navi's per-source webhook rate limit (ADR 0029 decision 12)
   sees the relay's address, not the provider's. That is the intended posture
   for a navi behind the relay, but a navi that also receives direct posts
   cannot distinguish the two by source: per-route limits cover both, per-source
   limits see one bucket for relay-forwarded traffic. Whether the navi should
   learn "this came via the relay" as routing metadata (a header the relay sets
   from its own hop, not one it forwards) is deliberately left open; it is not
   an auth decision.
2. **A relay-asserted hop for a future provider that signs nothing** (a
   provider whose only authenticity is "it came from the relay"): if one is
   ever bound, the principal-shaped credential of decision 5 is the path, and
   that provider's binding would be where it is declared.
