---
status: proposed
date: '2026-12-25'
supersedes: []
amends:
  - ./0021-principals-trust-and-policy.md
  - ./0022-delegated-authorization.md
  - ./0033-compile-and-inspect-the-policy-without-serving.md
  - ./0042-peer-discovery-relay-trust-and-ingress.md
tags:
  - adr
  - navi
  - policy
  - authorization
  - trust
  - identity
  - security
---

# 0060 — Runtime trust and policy documents: IAM-shaped, loaded not compiled

## Context

ADR 0021 divided the security model in two: **identity data is runtime** (which
principals exist, their keys, their group membership, their claims — resolved
from a declared trust source), while **authorization policy is compiled**
(roles, groups, the role→capability mapping, and the derived ceiling — build-time
declarations, like tools and types). ADR 0022 put every enforcement point behind
that one compiled engine; ADR 0033 made the compiled policy inspectable without
serving.

That split was right for the capability surface — the binary's tools, types,
and actions must be a build-time declaration (ADR 0006/0013) — but it makes
**who may do what** a rebuild. Changing a principal's access, granting a new
service connector, or revoking a role means editing `main.go` and redeploying.
The 2026-12-25 sessions made the cost concrete: an operator answering "who may
call this service, and how do I grant it?" has no path short of a rebuild, and
a navi that wants a new peer or a newly discovered service cannot be told
"yes" without recompiling.

Two shapes pull against that:

- **The trust store already reloads at runtime** (`FileTrustStore`, 30 s
  `ReloadTTL`) — a navi re-reads its principals, keys, groups, and claims
  without a restart. Identity is live; authorization is not.
- **AWS IAM is the working reference for authorization at scale.** Its pain is
  real (policy debugging, condition syntax, the assume-role maze), but its
  *shape* is what people can read and reason about: **named actions on
  path-named resources, statements with explicit allow/deny, conditions,
  and an implicit default-deny.**

This record extends the ADR 0021 split along that grain: the **trust store**
becomes the whole directory (principals, groups, their membership, claims,
keys — plus where the policy comes from), and **authorization moves out of the
binary into a runtime-loaded policy document** written in an IAM-shaped
statement language and bounded by the compiled capability surface.

## Decision

1. **The trust store is the identity directory, and it is pluggable.** It
   provides the definitions (principals, their keys and authenticators, their
   group membership, their claims) *and* the way to verify a principal's
   identity. A trust source may be a filesystem document (`FileTrustStore`),
   a database, or a key-value service (Redis and the like) — the source is a
   reference compiled into the navi (ADR 0021 decision 6 unchanged), the
   contents are resolved at runtime. Policy never owns identity: it **refers
   to** the trust store's principals, groups, and claims and compares against
   them. A reference the trust store does not define matches nobody (fail
   closed).

2. **Authorization is a runtime document, not a compiled declaration.**
   `navi.WithPolicyStore(source)` (file, db, key-value — same source shape as
   the trust store) loads the policy at assembly and re-reads it on a TTL, like
   the trust store. The document replaces the compiled `Role`/`Group` grant
   tables as the authority for "who may do what". A navi that declares no
   policy store has an empty policy — **default zero trust**: a principal
   holds nothing until a statement grants it.

3. **Statements are IAM-shaped: effect, principal, action, resource,
   condition.** A policy document is a list of statements:

   ```yaml
   statements:
     - effect: allow
       principals: [group:operators]
       actions: ["call", "read"]
       resources:
         - /tools/thoughts_*
         - /types/thought
     - effect: deny
       principals: ["*"]
       actions: ["call"]
       resources: ["/tools/shell_exec"]
       conditions:
         claim.team: external
   ```

   - **effect** — `allow` or `deny`; **explicit deny wins** over any allow.
   - **principals** — a principal reference, a group reference, a claim match,
     or `*` (everyone). Resolved against the trust store, never minted here.
   - **actions** — the closed verb vocabulary of the capability model (ADR 0021
     decision 11: `connect`, `enqueue`, `read`, `act`, `call`, `pub`, `sub`,
     `send`), with `*` for "any verb".
   - **resources** — path-named, hierarchical, with `*` and prefix wildcards
     (below).
   - **conditions** — optional predicates over the request facts the binding
     supplies (the ADR 0022 `RequestContext`: principal claims, input channel,
     transport) — the IAM condition block, reduced to what the context carries.

4. **Resources are addressed by path; actions by verb.** Borrowing IAM's
   resource paths (its one genuinely good ergonomic idea):

   ```
   /tools/<tool-name>            a declared tool (call)
   /types/<type>                 a type (read) — its fields/actions nest under it
   /types/<type>/<field>         one field (read: the sensitive-field gate)
   /types/<type>/<action>        one declared action (act)
   /peers/<principal-ref>        a declared peer (send)
   /topics/<scope>[/<topic>]     a topic namespace (pub / sub)
   /presence                     the fleet presence (read) — see decision 7
   ```

   A path is a **namespace**: `/tools/*` covers every tool, `/types/thought/*`
   every field and action of that type. Wildcards expand **only over the
   compiled set** (decision 5), so a wildcard can never name something the
   binary does not have.

5. **The compiled capability surface is the ceiling, and the policy can only
   narrow it.** What exists — the declared tools, exposed types, fields, and
   actions, and the derived peer capabilities — stays compiled, exactly as
   ADR 0021 decision 3 and ADR 0006/0013 require ("if you do not want your navi
   to talk to Discord, do not build it in"). A policy statement is **checked
   against that surface at load**: a named resource that does not exist is a
   load error (loud, not a silent no-op), and a wildcard resolves only against
   what is compiled. There is no statement that can make a tool appear. This is
   a referential-validity clamp, not a policy decision: the binary states what
   exists; the policy states who may reach it.

6. **The policy document is a read-only, integrity-checked input.** The navi
   only **reads** it — it never writes it. The write authority is the operator,
   and the two supported deployment shapes are both that:

   - **a filesystem document** (ADR 0021 decision 6's reference pattern): a
     k8s ConfigMap mounted read-only, or a file the navi's OS user has read
     only — while a maintenance user or the control plane has write;
   - **a database / key-value service** read with a credential reference
     (ADR 0008), the same way the trust store can be.

   The document should carry an operator **signature** (or an equivalent
   integrity check from the store); a navi that cannot verify it refuses to
   load it and keeps the last valid document (or stays zero-trust if none ever
   loaded). **Fail closed**: an unreadable or invalid policy is never "allow
   all". Trust and policy mutation is **not a tool** — it is a portal capability
   or an out-of-band operator edit (ADR 0042 decision 11 preserved).

7. **Presence gets its own read gate.** Visibility is a capability like any
   other, so "a principal can see that a navi exists but not what it offers"
   is a grant, not a hard-coded rule: a `presence` type (reference, scopes,
   addresses, last seen) with a `read` grant on `/presence`, distinct from
   `/types/navi_config`, `/tools/*`, and `/types/*`. "All the features" is a
   group holding `read`/`call`/`act` on `/types/*`, `/tools/*` — a grant, not a
   special case.

8. **A change takes effect at the next load, and a revocation is narrowing.**
   Reload on a TTL (the trust store's `DefaultTrustStoreReloadTTL` shape) so a
   revoke lands without a restart; the trust store's own `ReloadTTL` already
   does this for identity. A policy file that fails validation after a reload
   leaves the previous valid policy in force and logs the refusal loudly.

## Consequences

- **Access changes without a rebuild.** Granting a group a tool, revoking a
  principal, or adding a new peer scope is an operator edit to a document —
  the compiled binary is untouched.
- **The capability surface is still the binary.** A navi cannot be given a tool
  it does not carry: the ceiling is compiled and the policy is clamped to it.
- **Policy becomes an IAM-shaped, readable artifact** — paths, actions,
  allow/deny, conditions — which is what operators already know how to read.
- **The cost:** the SDK grows a policy language (grammar, validation, a reload
  loop, an error surface) and a bad document is now a runtime failure mode. The
  guardrails are the load-time clamp, explicit deny, zero trust, and keeping
  the last valid document.
- **Two sources, one seam.** Trust (who exists, how to verify) and policy (who
  may do what) are separate documents with the same pluggable shape; a source
  may be a file or a database for either.
- **Compiled `Role`/`Group` grants are superseded** as an authority; the
  vocabulary survives as policy statements attached to groups the trust store
  defines.

## Alternatives considered

- **Keep policy compiled (the status quo).** Rejected: every access change is
  a rebuild and redeploy, and a navi cannot be granted a newly discovered
  service without recompiling.
- **An external policy engine (OPA/Rego, Cedar, etc.) as a dependency.**
  Rejected: a new dependency and a second policy language in a repo that keeps
  the component surface stdlib-only (ADR 0041's contract-purity rule); the
  IAM statement shape is small enough to own.
- **Full IAM, roles-and-assume-role included.** Rejected: assume-role adds a
  second identity hop and STS-shaped machinery with no consumer here. We take
  actions, resource paths, statements, conditions, and default-deny; not
  role assumption.
- **Policy inside the trust store (one document).** Rejected: identity and
  authorization are different authority questions — the trust store is written
  by whoever provisions keys and group membership, the policy by whoever
  decides access — and keeping them separate keeps "the IdP supplies identity,
  the navi supplies policy" (ADR 0021 decision 7) true when the IdP is a
  runtime source.
- **A per-request policy webhook.** Rejected: the engine must answer with no
  network dependency (every portal attach, read, and tool call), and a
  network round-trip per decision is a fail-open risk as well as a latency one.

## Open questions

1. **Exact resource-path grammar** — the path set above is proposed; the
   separator for a type's fields/actions (`/types/thought/fields/prompt` vs
   `/types/thought/prompt`), and how `send` names a peer ref (`/peers/navi:bastilli`
   contains a colon) need pinning.
2. **Roles as named grant bundles** — whether a policy document may name
   reusable policy bundles (IAM managed policies) or only inline statements,
   and whether named roles live in the policy document or the trust store.
3. **Condition vocabulary** — which `RequestContext` facts are usable
   (claims, channel, transport), and whether time is a condition.
4. **Signature / integrity** — whether the policy document is signed by an
   operator key like peer assertions, or relies on the store's own access
   control (a k8s ConfigMap is RBAC-guarded already).
5. **Explicit deny** — confirm deny-wins (IAM's model) is wanted, over a
   pure-allow union.
6. **Hot reload semantics** — whether an edit takes effect on TTL or on a
   portal "reload" action, and what a running thought sees mid-decision.

## Related

- [ADR 0021](./0021-principals-trust-and-policy.md) — principles, trust, and the compiled/runtime split this record amends
- [ADR 0022](./0022-delegated-authorization.md) — the one engine, the RequestContext
- [ADR 0033](./0033-compile-and-inspect-the-policy-without-serving.md) — policy inspection without serving
- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — capability by omission (the ceiling)
- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — build-time declarations
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — discovery, trust, trust mutation is a portal capability
- [ADR 0058](./0058-portal-shipped-from-the-sdk.md) — the hub (the operator's UI, where a grant flow would live)
