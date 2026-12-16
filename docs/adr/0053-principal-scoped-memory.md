---
status: proposed
date: '2026-12-16'
supersedes: []
tags:
  - adr
  - memory
  - principal
  - security
---

# 0053 — Principal-scoped memory: segmented memory paths with reach gated at the tool boundary

## Context

Memory has one subject. `navi/runtime.go` (`assembleMemory`) builds the
short-term service and the long-term archive with the same key — the navi's own
service principal, `principal.New(principal.KindNavi, n.name)`, i.e.
`navi:<name>` (ADR 0021 decision 10):

- `memory.New(memory.Config{Subject: subject, …})` — `internal/memory/memory.go`
  stamps `rec.Subject = s.subject` on every short-term write (`Write`), hydrates
  with `RecallQuery{Scope: scope, Subject: s.subject}` (`hydrate`), and holds one
  in-RAM `records` map for that one subject.
- `memory.NewLongTerm(memory, subject, …)` — `internal/memory/longterm.go`
  forces `rec.Subject = l.subject` on write (`Write`) and filters every read
  (`Read`, `Search`, `Prune`) by it, which
  `TestLongTermWriteForcesTheNavisOwnSubject` pins.

So every memory record — whichever principal's thought caused it — lands under
`navi:<name>`, and every thought is injected with the same block from the same
partition. The segmentation the design asks for — **memory paths for the navi
itself and for each user it has interacted with** — is not expressible: there is
one record space, and nothing about a call decides whose space it is.

**The requesting principal is known, and never reaches memory.**
`thought.Thought.Origin` is the verified principal that caused a thought
(ADR 0022 decision 2), recorded at enqueue and inherited by follow-ups
(`InheritFrom`, `navi/assemble.go`), with the zero reference meaning
system-originated work acting as `navi:<name>` (ADR 0022 decision 3). The
runtime already spends it on authorization: `navi/access.go` `originActor(t)`
maps it to an actor and `toolAuthorize(t)` gates every tool call as that
principal (ADR 0022 decision 5). Memory never sees it. The one per-thought value
that reaches a tool handler is the thought **id**: `navi/registry.go`
`bindOptions` sets `BaseCtx: thought.WithThoughtID(context.Background(), t.ID)`,
which `internal/bridge`'s `dispatchHandler` passes to `reg.Dispatch`. The memory
handlers (`internal/memory/tools.go`: `handleSTMWrite`, `handleLTM*`) read `ctx`
only for cancellation; their arguments are `content`, `scope`, `id`, `remove`,
`tags`, `importance`, `source`, `query`, `limit`. **There is no subject argument
and no way to supply one** — which is the right shape for the schema (a model
must not name a principal) and the wrong shape for the identity, because the
acting subject has to come from the thought.

**The scope vocabulary is not segmentation.** `datastore.Scope` has four values —
`session` and `user` (short-term, always injected, budgeted per scope by
ADR 0039 decision 2) and `navi` and `memories` (long-term, searched,
ADR 0037 decisions 2 and 5) — and the two memory tools take `scope` as an
argument (`stm_write`: `user`|`session`; `ltm_write`: `memories`|`navi`). The
scope names *what kind of note it is and when it loads*; `Subject` is the
separate ownership column on `datastore.MemoryRecord`. `navi/objecttypes.go`
renders both (`scope`, `subject`) through the object surface, but the tool
vocabulary can only address the first. With a single subject in the service,
"notes about the human" and "working state" are both the navi's, so a second
human, a service principal, or a peer navi cannot have a partition of its own
even in principle.

**One further path over the same records exists today.** The `memory` type is
exposed through the object surface and `memoryProvider.recall()` queries with a
zero `RecallQuery{}` — every record, no subject filter — and the type declares
no ADR 0028 row scope. Whatever gates the tool boundary must not leave this one
open (ADR 0022 decision 5: the tool path and the object path must not have
different authority).

**NAVI-607 is in flight.** Making the memory tools declarable at composition
time so a policy can grant them intersects with reach gating, and the two must
be decided consistently rather than as two half-gates.

## Decision

1. **Memory is partitioned by subject, and the subject is the owning principal's
   reference.** The partition key is `(Scope, Subject)` on
   `datastore.MemoryRecord` — the two columns that already exist. A subject is a
   validated `principal.Ref` (`user:alice@example.com`, `service:cli`,
   `connector:github`, `navi:<peer>`), and the navi's own partition is its
   service principal `navi:<name>` (ADR 0021 decision 10). No new scope value
   and no new record field: the datastore contract (`Remember` / `Recall` /
   `Forget`, `RecallQuery.Subject`) and every backend's subject filter already
   carry this, and pre-principal bare-name rows already read back as
   `navi:<name>` (`principal.ParseLegacy`;
   `datastore/sqlite` `TestLegacyBareSubjectMatchesQualifiedQuery`).

   Both tiers are partitioned — short-term and long-term are different load
   timings (ADR 0037 decision 1), not different ownership spaces — and **the
   subject is never supplied by the model or the author of the record**: no tool
   schema gains a `subject` argument, and a write may not set `Subject` itself.

2. **`thought.Origin` is threaded into memory dispatch as the acting subject,
   resolved once per thought by the runtime.** A thought's acting subject is
   `t.Origin` when non-zero, otherwise `navi:<name>` — the same rule
   `originActor` already applies (ADR 0022 decision 3, ADR 0021 decision 10) —
   so the subject a memory call acts as is exactly the principal that call was
   authorized as.

   Threading rides the per-thought context that already exists: `bindOptions`
   puts the thought ID in `BaseCtx`; it carries the acting subject alongside it
   (a `thought.WithOrigin` / `SubjectFromContext` pair beside `WithThoughtID`),
   and the memory handlers read the subject from `ctx` and pass it to the
   service. `tool.Handler`'s signature does not change.

   **Two consumers, not one.** The memory tools' dispatch is the obvious one;
   the other is assembly's injection: `navi/assemble.go` calls
   `n.shortMemory.Inject()` with no argument today, so every thought receives
   the same block. With partitions, a thought's always-loaded block is the
   always-loaded scopes of **its** acting subject — a thought running for
   `user:alice` must not be injected with `user:bob`'s notes, and that leak
   would need no tool call at all. Both consumers read the one resolved subject.

   The services take the subject per call — `Service.Write(subject, rec)`,
   `Remove(subject, id)`, `Inject(subject)`; `LongTerm.Write/Search/Read/Prune`
   likewise. `Subject` in `memory.Config` and `NewLongTerm` stays, now meaning
   the **navi's own** subject (the partition the navi owns) rather than "the
   subject of everything". The short-term in-RAM cache becomes per-subject (each
   hydrated with `RecallQuery{Scope, Subject}` and keyed `(subject, id)`), since
   `Service.Remove(id)` looks up only its own map today and an id alone is no
   longer a key once a service holds several partitions.

3. **Reach is gated at the memory tool boundary, and "the owning principal"
   means the acting subject's own partition — with no exemption.**

   - Every memory tool call is answered from the acting subject's partition
     only. The subject is derived from the verified `thought.Origin` and never
     from arguments, so a thought running for principal A reads and writes A's
     records and only A's, and cannot reach B's partition by anything it can
     put in a call.
   - A foreign id (`ltm_read`, `stm_write` remove, `ltm_write` remove,
     `ltm_prune` ids) answers **not found, not refused** — the same stance
     ADR 0028 decision 5 takes for a scoped row, because whether an id exists in
     another partition is itself not something a principal may learn. The
     query-driven tools (`ltm_search`, `ltm_prune` by query or tags) simply
     match nothing outside the acting subject's partition.
   - Fail closed (ADR 0022 decision 9): a memory call with no resolved subject is
     refused, not defaulted.
   - **The navi is a subject, not a root.** `navi:<name>` owns the navi's own
     partition and nothing else. System-originated work — cron, the plan-closing
     check, a connector declaring no principal — acts as it and so reaches the
     navi's memory; a thought running for `user:alice` reaches alice's.
     Ownership admits no exemption for any principal, the service principal
     included, matching ADR 0025 decision 5 and ADR 0028 decision 6.
   - **Two gates, both required, neither substituting.** The policy grant
     (`call:stm_write`, `call:ltm_search`, enforced per call by
     `bridge.Options.Authorize` → `toolAuthorize`) decides *whether* a principal
     may call a memory tool; ownership (this decision) decides *which partition*
     the call lands in. A grant of `call:stm_write` is not a grant of reach, and
     reach cannot be exercised without the grant.
   - The gate lives in the memory handler and service rather than in the policy
     engine, because ownership is not a capability: the vocabulary is closed and
     referential (ADR 0021 decision 11), and "may reach its own partition" is a
     rule about the caller rather than a grant with a target — expressed as
     capabilities it would need one per principal per subject.

4. **The scope vocabulary is preserved; scope and subject are orthogonal, and
   their pair is the partition.**

   | Scope | Tier | Whose partition | What it holds | Load timing |
   |---|---|---|---|---|
   | `session` | short-term | the acting subject's | working state for that principal's current interaction | always injected, for thoughts acting as that subject |
   | `user` | short-term | the acting subject's | notes about the human the subject acts for (about the human itself when the subject is a human) | always injected, as above |
   | `memories` | long-term | the acting subject's | that subject's knowledge archive | searched on demand, bounded (ADR 0037 decision 3) |
   | `navi` | long-term | the acting subject's | notes about other navis | searched on demand (ADR 0037 decision 5) |

   - The scope names *what kind of note and when it loads* (ADR 0037's two axes);
     the subject names *whose partition*. Neither is derived from the other:
     `user` scope in `user:alice`'s partition is notes about alice; `user` scope
     in the navi's own partition is the navi's notes about the human(s) it serves
     in general — today's single "user" notes — reachable when a thought acts as
     the navi.
   - The tools still take `scope`, and the enums do not change (`user`|`session`,
     `memories`|`navi`). The tier boundary (ADR 0037 decision 1) is untouched: a
     scope cannot change tier by being asked for, and no short-term scope can
     become a searched one by being written under another subject.
   - **Injection is per subject:** a thought's always-loaded block is `user` and
     `session` of its acting subject, and nothing else.
   - **The budget is measured on the partition.** ADR 0039 decision 2 declares a
     budget per short-term scope, which was one set while there was one subject.
     Once a service holds several subjects' records the scope is no longer one
     set, and a gate measured on the scope as a whole would let one subject's
     notes consume every other subject's room. The gate therefore measures
     `(scope, subject)`. What the per-subject default is and how it is declared
     is deferred (open question 1); that it must be per partition is not.

5. **The object surface is gated by the same ownership rule, not left open.**
   The `memory` type declares the ADR 0028 row scope on its `subject` field
   (`Scope{Field: "subject"}`) — "the named field equals the acting principal's
   reference" is already the repo's one row-scoping mechanism, and `subject` is a
   declared field of the type. The surface ANDs that scope into every memory
   query and re-checks what a provider returns, so a portal reading the object
   surface reaches its own partition and no other. Without this the tool gate
   would be decorative: ADR 0022 decision 5 exists because a mutation or read
   reachable by two paths is authorized by the cheaper one.

6. **NAVI-607's grant and this reach gate are independent, and compose.**
   NAVI-607 makes the memory tools declarable so a composition can grant them;
   today `capabilityCeiling` appends the six names when `WithShortTermMemory()`
   is set (NAVI-656) so a role can grant them before assembly builds them. Reach
   gating is inside the tool handler and the service, so it holds whether the
   tools arrive through the assembler or through a declaration, and this record
   neither waits for NAVI-607 nor widens it. One consequence for that work: a
   memory-tool grant becomes safe to hand a non-navi principal in a way it
   arguably is not today — before this record, `call:stm_write` on an operator
   session would open the navi's single record space.

## Consequences

- **A thought's memory follows the principal it runs for.** A thought enqueued
  by `user:alice` reads and writes alice's notes and archive; a thought the navi
  scheduled for itself acts as `navi:<name>` and reaches the navi's. "Whose
  memory is this" stops being "the navi's, always".
- **The always-injected block becomes per-thought in a second sense.** ADR 0037
  decision 1's per-thought injection now also varies by subject, which means
  assembly must resolve the subject before injecting — and a thought whose
  origin is unset (system work) gets the navi's own notes, exactly as it does
  today.
- **Two read/write paths over memory must agree.** The tool path is gated in the
  service; the object surface is gated by the declared row scope. Two mechanisms,
  one rule, and a test must pin that the object path does not leak a partition
  the tool path would refuse — the shape of bug ADR 0028 decision 4's backstop
  exists for.
- **The migration is not a rewrite of rows.** Every existing record already
  carries `Subject: navi:<name>`, so it stays reachable as the navi's own
  partition; what changes is that notes the navi wrote *about* a human no longer
  appear when a thought acts for that human (open question 2).
- **Per-subject budgeting is owed.** Until the gate measures the partition
  (decision 4), a multi-subject service cannot state a meaningful "over budget"
  — and the cleanup scheduler (ADR 0039 decisions 4–8) is keyed by scope alone:
  `Config.OnOverBudget` is `func(datastore.Scope)` and `cleanup.overBudget` is a
  `map[datastore.Scope]bool`, so a cleanup thought cannot be told *whose*
  partition is over budget. That is the first piece of the budget deferral that
  the implementation will have to widen.
- **Search, prune and backfill stay confined.** `LongTerm.Search`, `Read`,
  `Prune` and `Backfill` already filter by subject; passing the acting subject
  through turns that from "the navi's own archive" into "this principal's
  archive" with no change to their selection logic.
- **A principal's memory is private to it on the object surface too**, which is
  a visible change for an operator console that is not the navi: it sees its own
  partition, and reading another principal's needs a partition-level grant that
  does not exist here (open question 2's migration and question 5's sharing are
  where such a grant would be decided).
- **Memory stays navi-internal.** No new public handle: the subject is resolved
  inside the runtime and the tools read it from `ctx` (ADR 0010's placement of
  memory is unchanged).

## Alternatives considered

- **A memory service per principal.** Each subject would have its own `Service`
  and `LongTerm`, and segmentation would fall out of construction. Rejected: the
  set of subjects is a *runtime* fact (any principal the trust source resolves),
  and the service is built at assembly; building one per subject per thought, or
  caching an unbounded map of them, turns a lookup into a lifecycle. The
  partition is a property of the records, not of the service object.
- **Subject in the record key only, with no gate.** Stamp `Subject` from
  `thought.Origin` on write and let reads filter by whatever the caller passes.
  Rejected: a filter the caller supplies is not a gate — the caller is the model.
  This is the confused-deputy shape ADR 0022 exists to close, and it would leak
  across partitions as soon as a tool argument or an id named one.
- **Gate in the policy layer instead of the memory tool boundary.** Grant reach
  as capabilities (`call:stm_write:user:alice`, or a condition on the subject).
  Rejected: the policy vocabulary is closed and referential (ADR 0021 decision
  11) and its capability set is derived from declarations, while partitions are
  per *runtime* principal — the policy would need a capability or a condition per
  principal, which is a rule about the caller, not a grant with a target. The
  policy still owns "may you call this tool at all"; ownership owns "whose
  records".
- **One shared space with per-record access lists.** Every record carries a list
  of principals allowed to see it. Rejected: it makes reach a per-record
  authoring decision (and one the model would be making), whereas the
  requirement is a partition — one principal's notes are not co-mingled with
  another's, and "can B read A's note" has one answer rather than one per entry.
  ADR 0021's alternatives reject resource-based grants for the same reason.
- **Scope becomes the subject (`user:alice` as a fifth scope).** Rejected: it
  conflates the two axes the design has kept separate since the original model —
  a scope is what kind of note and when it loads, a subject is whose — and it
  would multiply the enum by every principal the navi ever meets.
- **Inject every subject's short-term notes into every thought.** Rejected: it
  is the leak decision 2 exists to close, it pays every principal's context cost
  on every thought (ADR 0037 decision 6), and it makes the gate meaningless at
  the load path.
- **A separate "shared" subject for common knowledge.** Rejected *here* — a
  fleet of partitions is the model; whether the navi's own partition should be
  readable by the principals it serves is open question 5, not a second
  mechanism invented now.

## Open questions

1. **Per-subject budgeting.** ADR 0039's per-scope budget must become per
   `(scope, subject)`, but the default size per subject, whether it is declared
   per navi or seams off `WithShortTermMemoryBudget`, and whether a navi with
   many subjects should aggregate or cap them are undeclared. The cleanup
   scheduler's `OnOverBudget(scope)` hook will need a subject too.
2. **Migration of existing records under `navi:<name>`.** Every record today
   carries `Subject: navi:<name>` and stays reachable as the navi's own
   partition. Whether the notes the navi wrote about a specific human
   (`user` scope) should be re-keyed to that human's partition, left in the
   navi's, or duplicated is undecided — and as yet there is nothing on the
   record that says which human a note was about.
3. **Interaction with NAVI-607.** Whether the memory tools being declarable
   changes the ceiling's derivation or the grant granularity; whether a
   memory-tool grant should be a single capability or one per tool per tier is
   that record's to settle. This record only requires that the grant never
   stands in for reach.
4. **How a principal with no prior memory is represented.** Whether an unseen
   principal has an empty partition answered as "no notes" (and nothing persisted
   until it writes), whether a partition row must exist first, and whether the
   zero subject ever means anything other than `navi:<name>`.
5. **Whether the navi's own partition is readable by all principals or
   navi-only.** Decision 3's rule has no exemption, so the default is
   navi-only. Whether the navi's lived knowledge should instead be a read-only
   common partition its principals can read — and if so, whether that is a
   second scope, a grant, or a projection — is open.
6. **The object surface's row scope on the `memory` type.** Decision 5 declares
   it; whether it lands in the same change or is deferred to the docs/diagram
   pass (NAVI-685) depends on how the child slices are split. The gate cannot
   be called complete without it.

## Related

- [ADR 0037](./0037-memory-tiers-load-timing-and-management.md) — memory tiers,
  load timing and management; decision 1's tier boundary and decision 5's
  `navi`-is-long-term are the axes this record leaves untouched
- [ADR 0039](./0039-short-term-memory-is-budgeted-and-self-pruning.md) —
  budgeted short-term memory; decision 2's per-scope budget is the one this
  record has to move onto the partition (open question 1)
- [ADR 0022](./0022-delegated-authorization.md) — delegated authorization;
  decision 2's `Origin`, decision 3's inheritance and default, decision 5's
  shared principal between tool and object path, decision 9's fail-closed rule
- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, trust and
  policy; decision 10's service principal `navi:<name>` is the navi's own
  subject, decision 11's closed vocabulary is why ownership is not a capability
- [ADR 0025](./0025-principal-aware-reads.md) — principal-aware reads; the
  surface is not special-cased (decision 5)
- [ADR 0028](./0028-row-level-read-scoping.md) — row-level read scoping; the
  one mechanism for "the named field equals the acting principal's reference",
  and decision 5's absent-not-refused stance for a scoped row
- [ADR 0040](./0040-semantic-search-over-the-archive.md) — semantic search over
  the archive; unchanged, but its archive becomes per subject
- [ADR 0011](./0011-persistence-is-a-datastore-component.md) — persistence is a
  datastore component; `Subject` on the record is where the partition lives
- [memory.md](../architecture/memory.md) — the two-tier model; the
  segmentation narrative and diagrams follow in NAVI-685
