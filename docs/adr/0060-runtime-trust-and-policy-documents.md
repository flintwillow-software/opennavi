---
status: accepted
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

   **Groups may nest** (Vault's identity groups): an optional `groups:` section
   names members that are principals or other groups, and membership is the
   transitive closure (the loader refuses cycles). A flat store — memberships
   listed on each principal — remains valid and behaves exactly as today; a
   `policies:` list on a principal or group entry attaches bundles (decision
   2a).

2. **Authorization is a runtime document, not a compiled declaration.**
   `navi.WithPolicyStore(source)` (file, db, key-value — same source shape as
   the trust store) loads the policy at assembly and re-reads it on a TTL, like
   the trust store. The document replaces the compiled `Role`/`Group` grant
   tables as the authority for "who may do what". A navi that declares no
   policy store has an empty policy — **default zero trust**: a principal
   holds nothing until a statement grants it.

2a. **Policy bundles are reusable and named, and that does NOT merge the trust
   store with the policy engine.** A *bundle* is a named statement list (IAM's
   managed policy); an *attachment* says which principals, groups, or claims
   hold it. The **bundles** live in the policy document. **Attachments may be
   declared in either place** (the AWS/Vault pattern):

   - in the **trust store entry** — a principal or group may carry
     `policies: [operator-full]` (the natural home for "user alice holds
     reader", next to the groups/claims that entry already has); and
   - in the policy document's `attachments:` section — needed when the trust
     source is an OIDC provider or another system that cannot carry our bundle
     names, and useful to attach by claim (`claim.team=flintwillow`).

   The engine acts on the **union** of both at decision time: resolve the
   principal through the trust store, collect bundles from its entries and the
   policy document's attachments (matching principal, group, or claim), and
   evaluate their statements (deny-wins). The two stores stay separate because
   their *authorities* differ — the identity source supplies identity, the
   operator supplies policy (ADR 0021 decision 7) — and an OIDC provider can
   remain a pure identity source with no notion of our bundles.

   ```yaml
   bundles:
     operator-full:
       - effect: allow
         actions: [read, call, act, connect, enqueue]
         resources: ["navi/bastilli/*"]
     reader:
       - effect: allow
         actions: [connect, read]
         resources: ["navi/bastilli/types/thought", "navi/bastilli/presence"]
   attachments:
     - bundle: operator-full
       principals: [group:operators]
     - bundle: reader
       principals: [group:readers, user:alice]
   ```

   A principal's effective policy is the **union of the bundles attached to it
   and to every group it belongs to** — recursively, if the trust store nests
   groups (a group may name member groups). That is the inheritance model:
   attaching `operator-full` to `group:operators` and putting a user in that
   group grants it; a parent group grants to every descendant member. Deny
   still wins across the union.

3. **Statements are IAM-shaped: effect, principal, action, resource,
   condition.** A policy document is a list of statements:

   ```yaml
   statements:
     - effect: allow
       principals: [group:operators]
       actions: ["call", "read"]
       resources:
         - navi/bastilli/tools/thoughts_*
         - navi/bastilli/types/thought
     - effect: deny
       principals: ["*"]
       actions: ["call"]
       resources: ["navi/bastilli/tools/shell_exec"]
       conditions:
         all:
           - claim.team: external
           - channel: api
   ```

   - **effect** — `allow` or `deny`; **explicit deny wins** over any allow.
   - **principals** — a principal reference, a group reference, a claim match,
     or `*` (everyone). Resolved against the trust store, never minted here.
   - **actions** — the closed verb vocabulary of the capability model (ADR 0021
     decision 11: `connect`, `enqueue`, `read`, `act`, `call`, `pub`, `sub`,
     `send`), with `*` for "any verb".
   - **resources** — path-named, hierarchical, with `+` (one segment) and
     trailing `*` (prefix) wildcards (below).
   - **conditions** — optional predicates over the request facts the binding
     supplies (the ADR 0022 `RequestContext`), exposing **all five** conditions
     the compiled engine already has: `claim` (a resolved claim), `channel`
     (input channel: console/microphone/sensor/api), `transport` (lan/tailnet/
     lora/in-process), `network` (source CIDR), and `time` (a window). A bare
     map is **AND** (every key must hold); a list value is **OR** within one
     key; `all:` / `any:` lists give explicit AND/OR grouping:

     ```yaml
     conditions:
       claim.team: flintwillow        # AND
       claim.env: [prod, staging]     # OR within one key
       any:
         - channel: console
         - transport: tailnet
     ```

4. **Resources are addressed by path; actions by verb.** The grammar is
   **navi-rooted, slash-separated, Vault-style** — the principal (the navi
   itself) leads, then explicit kind and sub-kind segments, and wildcards are
   Vault's two simple ones:

   ```
   navi/<navi-name>/tools/<tool-name>
   navi/<navi-name>/types/<type>
   navi/<navi-name>/types/<type>/fields/<field>        (read: sensitive gate)
   navi/<navi-name>/types/<type>/details/<detail>
   navi/<navi-name>/types/<type>/actions/<action>      (act)
   navi/<navi-name>/portals/<portal-name>              (connect)
   navi/<navi-name>/connectors/<connector-name>[/tools/<tool>]
   navi/<navi-name>/peers/<principal-ref>              (send)
   navi/<navi-name>/topics/<scope>[/<topic>]           (pub / sub)
   navi/<navi-name>/presence
   navi/<navi-name>/queue                              (enqueue)
   ```

   - **Wildcards are Vault's two.** `+` matches exactly one path segment
     (`navi/bastilli/types/+/fields/prompt`), and a trailing `*` is a prefix
     match over the rest of the path (`navi/bastilli/tools/*`,
     `navi/bastilli/*` for everything a navi offers). There is no regex, no
     `?`, no character classes.
   - **Path inheritance follows the prefix.** A rule on a prefix covers every
     descendant (`navi/bastilli/tools/*` covers every tool;
     `navi/bastilli/*` covers every kind). The one place a grant does **not**
     imply its children is a type's sensitive fields: `types/<type>` grants
     the type, `types/<type>/fields/<field>` is its own grant (ADR 0022
     decision 7 unchanged).
   - **The navi name leads** so one policy document can serve a fleet (a
     central policy DB): `navi/+/tools/*` grants the same tool across every
     navi, `navi/bastilli/*` scopes to one. It is also self-describing — the
     path names the principal it applies to.
   - `<principal-ref>` contains a colon (`navi:bastilli`); it is one segment,
     never split on `:`.
   - `connect` is the portal-attachment verb; portal *actions* (steer, pause,
     cancel, …) stay `act` on the thought type (ADR 0022 decision 1).
   - **`connectors/<name>` is a namespace alias** for the tools whose name
     prefix is the connector namespace (`connectors/huly/tools/*` expands to
     `tools/huly_*`); a tool is also directly addressable at `tools/<tool>`.
     The alias is **canonicalised at load**: every statement's resources expand
     to concrete compiled tool paths before evaluation, so a deny written one
     way (`connectors/huly/*`) blocks the other (`tools/huly_*`) — no bypass
     through the alias. A connector path naming a namespace with no compiled
     tools is a load error (a typo is loud). Because the namespace comes from
     the tool name (`connector.SendTool` enforces `namespace_action`), the
     composition should not let two connectors share a namespace and should
     keep a connector's tools under its own namespace — the compiled tool set
     is the authority, and the alias grants only tools that exist.
   - Row-level visibility (ADR 0025 scope: "this row is mine") stays the object
     surface's rule, not a path: a path grants *which kinds* of read; a scope
     narrows *which rows*.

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

6. **The policy document is a read-only input, guarded by the store's access control.** The navi
   only **reads** it — it never writes it. The write authority is the operator,
   and the two supported deployment shapes are both that:

   - **a filesystem document** (ADR 0021 decision 6's reference pattern): a
     k8s ConfigMap mounted read-only, or a file the navi's OS user has read
     only — while a maintenance user or the control plane has write;
   - **a database / key-value service** read with a credential reference
     (ADR 0008), the same way the trust store can be.

   **Integrity comes from the store's own access control, not a signature** —
   signing the document is operational overhead the operator does not want: a
   k8s ConfigMap is RBAC-guarded, a RO file is owned by a maintenance user,
   a database is credentialed. The navi simply reads; whoever can write the
   store is the authority. A navi that cannot read or parse the document
   refuses to load it and keeps the last valid document (or stays zero-trust if
   none ever loaded). **Fail closed**: an unreadable or invalid policy is never
   "allow all". Trust and policy mutation is **not a tool** — it is a portal
   capability or an out-of-band operator edit (ADR 0042 decision 11 preserved).

7. **Presence gets its own read gate.** Visibility is a capability like any
   other, so "a principal can see that a navi exists but not what it offers"
   is a grant, not a hard-coded rule: a `presence` type (reference, scopes,
   addresses, last seen) with a `read` grant on `/presence`, distinct from
   `/types/navi_config`, `/tools/*`, and `/types/*`. "All the features" is a
   group holding `read`/`call`/`act` on `/types/*`, `/tools/*` — a grant, not a
   special case.

8. **Authorization is evaluated per request, so a policy change is picked up
   on the next request it authorizes.** The engine answers each decision (a
   portal attach, a read, a tool call) from the current policy, not from a
   snapshot taken at assembly. The source is re-read when it changes (a file's
   mtime, or a TTL like the trust store's `DefaultTrustStoreReloadTTL` — the
   trust store already reloads this way for identity), and the next
   authorization decision after that read sees the new policy. A revocation is
   therefore narrowing: the first decision after the change refuses. A document
   that fails validation after a reload leaves the previous valid policy in
   force and logs the refusal loudly. A decision already in flight is not
   retroactively refused — the change applies from the next decision.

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

None at acceptance. Two things are deliberately deferred:

1. **Bundle nesting** — bundles are flat; compose with multiple attachments
   rather than a bundle referencing another bundle (addable later).
2. **Time and network conditions in the document** are exposed like the other
   three, but the deployment need for them (a time-bound or CIDR-bound grant)
   can wait for a real consumer.

## Related
## Related

- [ADR 0021](./0021-principals-trust-and-policy.md) — principles, trust, and the compiled/runtime split this record amends
- [ADR 0022](./0022-delegated-authorization.md) — the one engine, the RequestContext
- [ADR 0033](./0033-compile-and-inspect-the-policy-without-serving.md) — policy inspection without serving
- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — capability by omission (the ceiling)
- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — build-time declarations
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — discovery, trust, trust mutation is a portal capability
- [ADR 0058](./0058-portal-shipped-from-the-sdk.md) — the hub (the operator's UI, where a grant flow would live)
