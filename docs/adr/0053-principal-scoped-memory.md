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

Today's single partition already behaves as a **common bucket** on the load
path — it is injected into every thought whatever principal the thought runs
for — but not on the write path: any thought's `stm_write` writes straight into
it, so one principal's note lands where every other principal reads it, and
there is no bucket of a principal's own to keep private notes in.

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
   navi-wide STM **plus**, when the thought acts for a principal that has a
   partition of its own, that principal's STM — and never another principal's
   notes, a leak that would need no tool call at all. Both consumers read the
   one resolved subject.

   The services take the subject per call — `Service.Write(subject, rec)`,
   `Remove(subject, id)`, `Inject(subject)`; `LongTerm.Write/Search/Read/Prune`
   likewise. `Subject` in `memory.Config` and `NewLongTerm` stays, now meaning
   the **navi's own** subject (the common bucket of decision 3) rather than "the
   subject of everything". The short-term in-RAM cache becomes per-subject (each
   hydrated with `RecallQuery{Scope, Subject}` and keyed `(subject, id)`), since
   `Service.Remove(id)` looks up only its own map today and an id alone is no
   longer a key once a service holds several partitions.

3. **Reach is gated at the memory tool boundary: the navi's own partition is the
   common bucket, and every other partition belongs to its principal alone.**

   - **The navi's own partition (`navi:<name>`) is the common bucket.** It is
     **readable by every thought** whatever principal it runs for — always
     injected as short-term memory and reachable through every long-term search
     — and **writable only by navi-originated thoughts**: a thought whose acting
     subject is `navi:<name>` (system work: cron, the plan-closing check, a
     connector declaring no principal), never a thought running for another
     principal. The navi therefore writes to its own partition in the open and
     must be careful what it puts there, because everyone reads it.
   - **A principal's own partition is readable and writable only by that
     principal.** No other principal can read it, write it, or learn that a
     record in it exists.
   - **A write never crosses into another partition.** The write target is the
     acting subject's own partition and the tool surface offers no way to name
     a different one. A non-navi thought that supplies an id living in the
     navi-wide partition is answered *not found* in its own partition — so a
     non-navi principal cannot replace, remove, or prune anything in the common
     bucket either.
   - **The read path spans two partitions; the write path one.** Reads
     (`Inject`, `ltm_search`, `ltm_read`) cover the acting subject's partition
     **and** the navi-wide partition; writes (add, replace, remove, prune,
     backfill) are confined to the acting subject's partition. When the acting
     subject is the navi the two are the same partition.
   - **Fallback for a principal with no partition.** A principal with no memory
     of its own loads the navi-wide STM and can reach the navi-wide LTM — the
     common bucket is the fallback, so an unseen principal is not contextless. A
     principal that **does** have a partition loads both the navi-wide STM and
     its own STM, and can reach both the navi-wide LTM and its own LTM.
   - A foreign id for a partition out of reach (`ltm_read`, `stm_write` remove,
     `ltm_write` remove, `ltm_prune` ids) answers **not found, not refused** —
     the same stance ADR 0028 decision 5 takes for a scoped row, because whether
     an id exists in another principal's partition is itself not something a
     principal may learn. The query-driven tools (`ltm_search`, `ltm_prune` by
     query or tags) simply match nothing outside their reach.
   - Fail closed (ADR 0022 decision 9): a memory call with no resolved subject is
     refused, not defaulted.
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

   | Scope | Tier | Partition | What it holds | Load timing |
   |---|---|---|---|---|
   | `session` | short-term | the acting subject's | working state for that principal's current interaction | injected for thoughts acting as that subject |
   | `user` | short-term | the acting subject's, or the navi-wide bucket for navi-originated work | notes about a human: the principal it was written for, or the humans the navi serves in general | injected for every thought when navi-wide; for thoughts acting as that subject otherwise |
   | `memories` | long-term | the acting subject's, or the navi-wide bucket for navi-originated work | that partition's knowledge archive | searched on demand, bounded (ADR 0037 decision 3) |
   | `navi` | long-term | the acting subject's, or the navi-wide bucket for navi-originated work | notes about other navis | searched on demand (ADR 0037 decision 5) |

   - The scope names *what kind of note and when it loads* (ADR 0037's two axes);
     the subject names *which partition*. Neither is derived from the other:
     `user` scope in `user:alice`'s partition is notes about alice; `user` scope
     in the navi's own partition is the navi's notes about the human(s) it serves
     in general — today's single "user" notes — readable by every thought
     because it is the common bucket.
   - The tools still take `scope`, and the enums do not change (`user`|`session`,
     `memories`|`navi`). The tier boundary (ADR 0037 decision 1) is untouched: a
     scope cannot change tier by being asked for, and no short-term scope can
     become a searched one by being written under another subject.
   - **Injection is the common bucket plus the acting subject's:** every thought
     is injected with the navi-wide `user` and `session` notes, and a thought
     acting for a principal with a partition of its own is injected with that
     principal's `user` and `session` notes too — nothing else (decision 3's
     fallback: only the navi-wide block when the principal has none).
   - **The budget is measured on the partition, and is tunable.** ADR 0039
     decision 2 declares a budget per short-term scope, which was one set while
     there was one subject. Once a service holds several partitions the scope is
     no longer one set, and a gate measured on the scope as a whole would let one
     partition's notes consume every other's room. The gate therefore measures
     `(scope, subject)`, so the navi-wide block and each principal's block are
     budgeted separately. The size is tunable — declared in the runtime config
     or in the SDK at compile time, because some operators want a large
     short-term memory and some want a lean one; what the default size is
     remains an implementation detail (open question 7).

5. **The object surface is gated by the same ownership rule, and that gate is
   part of the plan.** The object surface is a second read path over the same
   records — `memoryProvider.recall()` queries with a zero `RecallQuery{}`
   today, and the `memory` type declares no row scope — so it must apply
   decision 3's rule: a principal sees its own partition *and* the navi-wide
   bucket, and no other principal's partition. The repo's row-scoping mechanism
   (ADR 0028, `object.Scope{Field: "subject"}`) expresses "the named field equals
   the acting principal's reference", which covers a principal's own partition
   but not the two-valued readable set (own + navi-wide), so the exact shape —
   an `$in` over the two subjects, a provider-side rule, or a small widening of
   the scope rule — is the implementation's to settle (open question 6). The
   requirement is not deferrable: the surface must not leak a partition the tool
   path refuses (ADR 0022 decision 5). The split between NAVI-683
   (implementation) and NAVI-685 (docs and diagrams) is the coordinator's call;
   the gate lands in one of them, not outside the plan.

6. **NAVI-607's grant and this reach gate are independent, and compose.**
   NAVI-607 makes the memory tools declarable so a composition can grant them;
   today `capabilityCeiling` appends the six names when `WithShortTermMemory()`
   is set (NAVI-656) so a role can grant them before assembly builds them. Reach
   gating is inside the tool handler and the service, so it holds whether the
   tools arrive through the assembler or through a declaration, and this record
   neither waits for NAVI-607 nor widens it. **Grants are granular** — per tool
   and per tier (a role can grant one `stm_*` or `ltm_*` tool, or a tier's set,
   rather than one lump `memory` capability), so a composition can hand a
   principal the short-term surface without the archive or the reverse; NAVI-607
   implements the declaration, and this record records the operator's direction
   and only requires that the grant shape never stands in for reach. One
   consequence for that work: a memory-tool grant becomes safe to hand a
   non-navi principal in a way it arguably is not today — before this record,
   `call:stm_write` on an operator session would open the navi's single record
   space.

## Consequences

- **A thought's memory follows the principal it runs for.** A thought enqueued
  by `user:alice` reads alice's notes and archive plus the navi-wide common
  bucket, and writes only alice's partition; a thought the navi scheduled for
  itself reads and writes the navi's bucket. "Whose memory is this" stops being
  "the navi's, always".
- **The always-injected block becomes per-thought in a second sense.** Every
  thought carries the navi-wide `user`/`session` block; a thought acting for a
  principal with a partition of its own carries that principal's block too, and
  a principal with no partition falls back to the common bucket alone. Assembly
  must resolve the subject before injecting — a thought whose origin is unset
  (system work) gets the navi's block, exactly as it does today.
- **The common bucket is a disclosure decision, made structural.** The navi's own
  partition is read by every principal, so anything the navi writes there is
  public to everyone it serves and the navi must be careful what it puts there.
  The gate is what keeps that safe: a principal cannot write notes into the
  bucket another principal reads.
- **Two read/write paths over memory must agree.** The tool path is gated in the
  service; the object surface is gated by the declared row scope (own partition
  plus the navi-wide bucket). Two mechanisms, one rule, and a test must pin that
  the object path does not leak a partition the tool path would refuse — the
  shape of bug ADR 0028 decision 4's backstop exists for.
- **Per-partition budgeting is tunable, and the cleanup scheduler must widen to
  match.** The budget gate measures `(scope, subject)` (decision 4) and its size
  is tunable in the runtime config or in the SDK at compile time. The cleanup
  scheduler (ADR 0039 decisions 4–8) is keyed by scope alone today —
  `Config.OnOverBudget` is `func(datastore.Scope)` and `cleanup.overBudget` is a
  `map[datastore.Scope]bool` — so it cannot yet be told *which* partition is
  over budget; widening it is implementation work that ships with the gate.
- **Reads span two partitions; mutations stay in one.** `LongTerm.Search`,
  `Read`, `Prune` and `Backfill` already filter by subject; passing the acting
  subject through turns that from "the navi's own archive" into "this
  principal's archive", reads cover the navi-wide and the acting subject's
  partition, and prune, remove and backfill are confined to the acting subject's
  — so a non-navi principal cannot mutate the common bucket.
- **A principal's own partition is private on the object surface too**, while
  the navi-wide bucket is readable by every connection there as it is on the
  tool path.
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
  the load path. The common bucket is the one always-injected block, and only
  because it is the navi's own.
- **Keep the navi's own partition private to navi-originated thoughts.** Rejected
  by operator ruling: the navi-wide partition is the common bucket — every
  thought loads it and every principal can reach it, with writing confined to
  navi-originated thoughts so the navi is the sole author and must be careful
  what it publishes. A private navi bucket would leave an unseen principal with
  nothing at all, the case the fallback exists to avoid.
- **Let every principal write the common bucket.** Rejected: a non-navi
  principal could plant a note in a partition every other principal reads — a
  cross-principal write path. Read-open, write-navi-only is the line.
- **A separate "shared" partition distinct from the navi's own.** Rejected: the
  navi's own partition already is the common bucket, so a second shared subject
  would duplicate it and leave the navi holding two buckets with identical
  readers.

## Open questions

1. ~~**Per-subject budgeting.**~~ **Settled:** per-partition, measured on
   `(scope, subject)`, and tunable in the runtime config or in the SDK at
   compile time (decision 4). The default size when none is declared and whether
   it seams off `WithThoughtBudget` or `WithShortTermMemoryBudget` is an
   implementation detail (question 7).
2. ~~**Migration of existing records under `navi:<name>`.**~~ **Settled: none
   needed.** No deployment has memory records worth keeping — the existing
   `navi:<name>` rows are test data, wiped each run — so nothing is re-keyed and
   nothing is rewritten. The open questions this record once raised about
   moving notes the navi wrote *about* a human are moot.
3. ~~**Interaction with NAVI-607.**~~ **Settled:** grants are granular — per
   tool and per tier — and NAVI-607 implements the declaration; this record only
   requires that the grant never stands in for reach.
4. ~~**How a principal with no prior memory is represented.**~~ **Settled:** the
   navi-wide partition is the fallback — a principal with no memory of its own
   loads the navi-wide STM and can reach the navi-wide LTM, and a principal that
   has a partition loads both the navi-wide STM and its own STM and can reach
   both LTMs (decision 3).
5. ~~**Whether the navi's own partition is readable by all principals or
   navi-only.**~~ **Settled: readable by every thought** (STM injected, LTM
   reachable) **and writable only by navi-originated thoughts** — the navi-wide
   common bucket, with the navi careful what it puts there because everyone
   reads it (decision 3).
6. **The object surface's row scope: the mechanism.** Decision 5 fixes the
   requirement (own partition plus the navi-wide bucket, and no other) and says
   it is part of the plan; how the surface expresses that two-valued readable set
   with ADR 0028's single-equality rule — an `$in` over the two subjects, a
   provider-side rule, or a widened scope rule — is unresolved, as is whether it
   lands in NAVI-683 or NAVI-685.
7. **The per-partition budget default.** Budgets are tunable in the runtime
   config or the SDK at compile time (decision 4); what a navi gets when it
   declares none is left as an implementation detail.

## Related

- [ADR 0037](./0037-memory-tiers-load-timing-and-management.md) — memory tiers,
  load timing and management; decision 1's tier boundary and decision 5's
  `navi`-is-long-term are the axes this record leaves untouched
- [ADR 0039](./0039-short-term-memory-is-budgeted-and-self-pruning.md) —
  budgeted short-term memory; decision 2's per-scope budget is the one this
  record has to move onto the partition (open question 7)
- [ADR 0022](./0022-delegated-authorization.md) — delegated authorization;
  decision 2's `Origin`, decision 3's inheritance and default, decision 5's
  shared principal between tool and object path, decision 9's fail-closed rule
- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, trust and
  policy; decision 10's service principal `navi:<name>` is the navi's own
  subject (the common bucket), decision 11's closed vocabulary is why ownership
  is not a capability
- [ADR 0025](./0025-principal-aware-reads.md) — principal-aware reads; the
  navi-wide bucket is a declared shared partition in the records, not a
  special-case console exemption (decision 5)
- [ADR 0028](./0028-row-level-read-scoping.md) — row-level read scoping; the
  one mechanism for "the named field equals the acting principal's reference",
  which covers a principal's own partition, and decision 5's absent-not-refused
  stance for a scoped row (open question 6)
- [ADR 0040](./0040-semantic-search-over-the-archive.md) — semantic search over
  the archive; unchanged, but its archive becomes per subject
- [ADR 0011](./0011-persistence-is-a-datastore-component.md) — persistence is a
  datastore component; `Subject` on the record is where the partition lives
- [memory.md](../architecture/memory.md) — the two-tier model; the
  segmentation narrative and diagrams follow in NAVI-685
