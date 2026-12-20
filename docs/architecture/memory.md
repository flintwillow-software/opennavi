---
status: draft
created: '2026-09-26'
updated: '2026-12-20'
tags:
  - architecture
  - memory
---

# Memory

> The two-tier memory model: what a navi always has in context, and what it
> searches for on demand, segmented by principal. Recovered from the retired
> spec tree so the design stops drifting — see [Provenance](#provenance).
> Memory is partitioned by principal
> ([ADR 0053](../adr/0053-principal-scoped-memory.md)): the navi's own
> partition is the common bucket every thought reads, and each principal a
> thought acts for has a partition of its own.

## What this is for

A navi needs two different relationships with its own knowledge.

- Some of it should be **in front of it at every thought** — who it is working
  for, how that person prefers to be spoken to, what the current task is.
  Making the agent ask for that is friction.
- The rest is a **knowledge base**: too large to carry, and useful only when the
  answer is not already to hand. That should be searched, not loaded.

Those are the two tiers. They are distinguished by **load timing**, not by
importance and not by storage.

## Two axes: ownership and load timing

The original design defined four **scopes** by *ownership*, then classified them
by *load timing*. Both axes hold, and conflating them is what lost the design.

| Scope | Owns | Load timing | Purpose |
|---|---|---|---|
| `session` | working state for one interaction | on resume / explicit recall | current task, step count, open questions |
| `user` | notes about a human | **always injected** | preferences, style, lessons learned |
| `navi` | notes about another navi | when interacting with that navi | how to communicate, delegate, collaborate |
| `memories` | the knowledge archive | **only when needed, searched** | facts and learned information |

The load-timing column is the tier boundary:

- **Short-term** — `user` (with `session`): always in context.
- **Long-term** — `memories` (with `navi`): searched on demand.

One rule from the original design is worth keeping in spirit:

> The agent searches this archive only when it cannot find the answer in current
> context, user memory, or session state. This keeps the always-in-context data
> minimal and focused.

Scope is only one axis of a record's address. The other is its **subject** — the
principal whose partition it belongs to — and the **partition** is the pair
`(scope, subject)`. See [Partitioning](#partitioning-scope--subject) below.

## Partitioning: scope × subject

Memory is partitioned by **principal**
([ADR 0053](../adr/0053-principal-scoped-memory.md)). `scope` names *what kind of
note it is and when it loads*; `subject` names *whose partition it is*; the two
are orthogonal and neither is derived from the other. `user` scope in
`user:alice@example.com`'s partition is notes about alice; `user` scope in the
navi's own partition is the navi's notes about the humans it serves in general.
There is no new scope value and no new record field — `Subject` is the column
`datastore.MemoryRecord` already carried, and pre-principal bare-name rows read
back as `navi:<name>` (`principal.ParseLegacy`).

A subject is a validated `principal.Ref`: the navi's own service principal
`navi:<name>` (ADR 0021 decision 10), or any principal a thought can act for —
`user:alice@example.com`, `service:cli`, `connector:github`, `navi:<peer>`. The
subject is **never** supplied by the model: no memory tool schema has a
`subject` argument, a write forces the acting subject onto the record, and a
call with no resolved subject fails closed (`memory.ErrNoSubject`).

Both tiers are segmented the same way — short-term and long-term are different
load timings (ADR 0037 decision 1), not different ownership spaces:

```
                        ┌───────────────────────────┐ ┌───────────────────────────┐
                        │ navi:<name>               │ │ user:alice@example.com    │
                        │ the common bucket         │ │ alice's own partition     │
   ┌────────────────────┼───────────────────────────┼─┼───────────────────────────┤
   │ short-term         │ scopes: user, session     │ │ scopes: user, session     │
   │ always injected    │ read:   every thought     │ │ read:   alice's thoughts  │
   │                    │ write:  navi-originated   │ │ write:  alice's thoughts  │
   ├────────────────────┼───────────────────────────┼─┼───────────────────────────┤
   │ long-term          │ scopes: memories, navi    │ │ scopes: memories, navi    │
   │ searched, bounded  │ read:   every thought     │ │ read:   alice's thoughts  │
   │                    │ write:  navi-originated   │ │ write:  alice's thoughts  │
   └────────────────────┴───────────────────────────┴─┴───────────────────────────┘
```

### Reach: the common bucket and private partitions

Reach is gated at the **memory tool boundary** (the handler and the service),
not in the policy engine: ownership is a rule about the caller rather than a
grant with a target, and the closed policy vocabulary cannot carry one grant per
principal per subject (ADR 0021 decision 11). The policy still owns *whether* a
principal may call a memory tool at all (`call:stm_write`, `call:ltm_search`,
enforced per call by `bridge.Options.Authorize`); ownership owns *which
partition* the call lands in. Two gates, both required, neither substituting.

- **The navi's own partition (`navi:<name>`) is the common bucket.** Every
  thought reads it — its short-term notes are always injected and its archive
  is reachable by `ltm_search`/`ltm_read` — and only **navi-originated**
  thoughts write it (a thought whose acting subject is `navi:<name>`: cron, the
  plan-closing check, a connector declaring no principal). Because everyone
  reads it, the navi must be careful what it publishes there.
- **A principal's own partition is readable and writable only by that
  principal.** No other principal can read it, write it, remove from it, or
  learn that a record in it exists.
- **The read path spans two partitions; the write path one.** Reads (`Inject`,
  `ltm_search`, `ltm_read`) cover the acting subject's partition *and* the
  navi-wide bucket; writes (add, replace, remove, prune, backfill) are confined
  to the acting subject's partition. When the acting subject is the navi, the
  two are the same partition.
- **Fallback for a principal with no partition.** A principal with no memory of
  its own still loads the navi-wide STM and reaches the navi-wide LTM, so an
  unseen principal is not contextless. One that has a partition loads the
  navi-wide STM *and* its own STM, and reaches both archives.
- **A foreign id answers not found, not refused.** An id living in a partition
  out of reach (`stm_write` remove, `ltm_read`, `ltm_write` remove,
  `ltm_prune` ids) is `datastore.ErrMemoryNotFound`, because whether the id
  exists elsewhere is itself not something a principal may learn. Query-driven
  tools simply match nothing outside their reach. A write may not shadow an id
  owned by another partition (an id is unique across the datastore).

The two panels below show what a thought sees for a principal with a partition
and for one without:

```
   ┌─────────────────────────────────────┐   ┌─────────────────────────────────────┐
   │ thought acting as user:alice        │   │ thought acting as service:cli       │
   │                                     │   │ (no partition of its own yet)       │
   │ injected:                           │   │ injected:                           │
   │   navi:<name>   user + session      │   │   navi:<name>   user + session      │
   │   user:alice    user + session      │   │   — nothing of its own              │
   │                                     │   │                                     │
   │ ltm_search/read reach:              │   │ ltm_search/read reach:              │
   │   navi:<name>   memories + navi     │   │   navi:<name>   memories + navi     │
   │   user:alice    memories + navi     │   │                                     │
   │                                     │   │                                     │
   │ writes land in:  user:alice only    │   │ writes land in:  service:cli only   │
   │ never visible:   bob's partition    │   │ never visible:   alice's partition  │
   └─────────────────────────────────────┘   └─────────────────────────────────────┘
```

### How the subject reaches memory

`thought.Thought.Origin` (ADR 0022 decision 2) is the verified principal that
caused a thought, inherited by follow-ups (`InheritFrom`); the zero reference
means system-originated work acting as `navi:<name>`. The runtime resolves it
to one **acting subject** per thought — `t.Origin` when non-zero, otherwise the
navi's service principal, the same rule `originActor` applies
(`navi/access.go` `actingSubject`) — and that one value feeds both consumers:
assembly's `Inject` and the memory tool handlers, so they cannot drift.

Threading rides the per-thought context that already carried the thought id:
`bindOptions` (`navi/registry.go`) sets `BaseCtx` to a context carrying
`thought.WithThoughtID` **and** `thought.WithOrigin(baseCtx, n.actingSubject(t))`;
the handlers read it back with `thought.SubjectFromContext(ctx)` and pass it per
call to `memory.Service.Write/Remove/Inject` and
`memory.LongTerm.Write/Search/Read/Remove/Prune/Backfill`. `tool.Handler`'s
signature is unchanged, and the short-term in-RAM cache is keyed `(subject, id)`
so one service can hold several partitions.

```
   thought t   (Origin = user:alice@example.com; zero for system work)
        │
        ▼
   actingSubject(t) = t.Origin if non-zero, else navi:<name>      [navi/access.go]
        │
        ├──▶ bindOptions: BaseCtx = WithThoughtID(t.ID) + WithOrigin(subject)
        │        │                                         [navi/registry.go]
        │        ▼
        │    memory tool dispatch (stm_write, ltm_*): handler reads
        │    thought.SubjectFromContext(ctx) — no `subject` argument exists
        │        │
        │        ▼
        │    memory.Service / memory.LongTerm      (subject passed per call)
        │
        └──▶ assembly: shortMemory.Inject(actingSubject(t))  [navi/assemble.go]
                 │
                 ▼
             the thought's assembled system prompt

   reads  (Inject, ltm_search, ltm_read)  ──▶  acting subject's partition + navi:<name>
   writes (stm_write, ltm_write, remove, prune, backfill)
                                          ──▶  acting subject's partition only
```

### The budget is per partition, and tunable

The short-term bound (ADR 0039) is measured on the **partition** `(scope,
subject)` — `memory.Partition{Scope, Subject}` — not on the scope as a whole,
so one principal's notes cannot consume another's room: the navi-wide block and
each principal's block are budgeted separately. `memory.OverBudgetError` names
the scope, the subject, the budget, the current use, and what the write would
add. A replacement is still measured as its delta, removals and long-term
transitions are never gated, and the rule is still *over*, not *at*.

- **Tunable in the SDK, at build time.**
  `navi.WithShortTermMemoryBudget(scope, tokens)` sets the budget for a scope,
  applied to each partition of that scope; a scope with no declared budget gets
  `memory.DefaultShortTermMemoryBudget` (2000 tokens).
- **There is no runtime-config YAML knob for it in this repo.** A deployment
  that wants it configurable reads its own environment in `main.go` and passes
  the value to the SDK option — the reference navi template does exactly that
  with `NAVI_STM_SESSION_BUDGET` and `NAVI_STM_USER_BUDGET`.
- **Only the always-loaded scopes are gated** — `user` and `session`.
  Long-term (`memories`, `navi`) is unbounded; the budgets map holds a scope
  budget, so a budget declared for a long-term scope is never consulted.
- **Over budget schedules a cleanup per partition.** `Config.OnOverBudget` is
  `func(memory.Partition)`; the cleanup thought's id names the scope and the
  subject (`cleanup-over-<scope>-<subject>`), it carries `cleanup_subject`
  metadata, and it is enqueued with that subject as its `Origin` so it acts in
  the partition it was scheduled for (a navi-originated thought could not touch
  a user's notes). `memory.Service.Usage(scope, subject)` reports one
  partition's fill.

### The object surface uses the same rule

The `memory` object type declares a row scope of the acting principal's own
subject **plus** the navi-wide bucket:
`object.Scope{Field: "subject", Shared: ["navi:<name>"]}`, which the surface
applies as `subject $in [actor, navi:<name>]` (ADR 0028's single-equality rule
widened by `object.Scope.Shared` — a closed list of literal values, not an
expression language), and the provider applies it before paging. A row out of
reach reads as **absent**, not refused, matching the tool path's not-found
stance, and `Get` reports it as `object.ErrNotFound`. The `memory` type declares
no actions, so the object surface is read-only over memory. This is what
resolves ADR 0053 open question 6: the tool path and the object path enforce one
ownership rule through two mechanisms, and a test pins that the object path
does not leak a partition the tool path would refuse.

The row scope covers the read path (`List`, `Get`). The live delta window is
shared and not row-scoped, so a short-term-memory mutation still publishes its
projected fields to every connection watching deltas.

### Not yet built

**Granular memory-tool grants (NAVI-607) are not implemented yet.** The
direction (ADR 0053 decision 6) is per tool and per tier — a role may grant one
`stm_*` or `ltm_*` tool, or a tier's set, rather than one lump capability — and
the requirement on that work is that the grant never stands in for reach. Today
the memory tools are added to the capability ceiling when
`WithShortTermMemory()` is set.

## Short-term memory

Always in context. Injected into the prompt for every thought, with no tool call
required. The navi may write to it during a thought, and those writes are
visible to subsequent thoughts.

**Short-term memory is the inter-thought carrier, and that makes it
load-bearing.** Context pressure is resolved by deferring work into follow-up
thoughts rather than by compacting a long conversation
([ADR 0013](../adr/0013-the-thought-queue-is-the-context-mechanism.md)): a thought
approaching its budget finishes a coherent unit, writes what the next one needs
into short-term memory, and queues follow-ups that declare which skills to load.
So short-term memory is not a convenience on top of the queue — it is the
handoff that makes the queue usable as the context mechanism, which is why
NAVI-351 sits on the critical path and requires a configured datastore.

**It is navi-internal, not a public component package.** It is the navi's own
working state rather than a capability an extension supplies, and ADR 0010's
three capability layers — [tools, connectors, portals](../adr/0010-three-capability-layers.md)
— do not include it. So it is absent from `connector.Deps` and `portal.Deps`
as a handle a component may write. When the tiers land, a portal *views* them
through the navi stream ([ADR 0012](../adr/0012-portals-attach-to-one-navi-stream.md),
proposed) rather than through a datastore handle. M1 (NAVI-345) publishes no memory
interface.

One consequence is accepted deliberately: an `internal/` package is importable
by the runtime and by in-repo `tool/`, but **not** by out-of-repo extension
modules. Third-party tools therefore cannot read or write short-term memory.
Reversing that later means publishing a public handle.

**Per-thought, not per-session.** Each thought is a fresh agent run
([runtime.md](./runtime.md)), so injection happens per thought. This is a
deliberate change from the original design, which injected at session start: per
thought is what makes a write during thought *N* visible in thought *N+1*.

**A conversation is one thought whose turns share an assembled context.** A
foreground conversation ([ADR 0050](../adr/0050-foreground-thoughts.md)) is
assembled once at creation and cycles through `pending → running →
awaiting_input → pending`; each later turn (`Respond`, or auto-continue after
mid-run input) is a fresh agent run over the same `Assembled` context, with the
messages appended to `Context` across turns. So the short-term memory block
injected at creation is fixed for the conversation's lifetime — a write made
during one turn is visible to subsequent thoughts, not re-injected into the
same conversation's next turn — and the conversation's `Context` carries its
message history across turns. The durable transcript is written per turn from
that turn's agent run.

**Per-subject too.** What is injected is the navi-wide common bucket plus,
when the thought acts for a principal with a partition of its own, that
principal's notes — never another principal's (see
[Partitioning](#partitioning-scope--subject)).

**And bounded per partition.** The always-loaded scopes carry a token budget,
measured on `(scope, subject)` and tuned with
`navi.WithShortTermMemoryBudget`; a write that would push a partition over its
budget is refused rather than evicting anything
([ADR 0039](../adr/0039-short-term-memory-is-budgeted-and-self-pruning.md),
ADR 0053 decision 4).

### Intentional, not incidental

Short-term memory holds what the navi **deliberately tucks away**. That is what
separates it from the session record.

Sessions and thought transcripts are *history*, not a datastore: they are the
incidental artifact of a thought having run, kept for continuity, replay, and
operator inspection. A thought owns its transcript, and the runtime persists it
asynchronously through the selected datastore — RAM is the source of truth
and history is best-effort, so a hard kill may lose its tail
([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)). Nothing chooses
what lands there; it is whatever happened.

Memory is the opposite. An entry exists because the navi decided it was worth
keeping. So memory grows deliberately and slowly rather than in proportion to run
volume, and most thoughts will write nothing at all.

Both tiers **require a configured datastore** ([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)):
memory is persisted through it rather than held only in RAM, and a navi that
declares memory without a datastore fails at assembly instead of silently losing
what it learned. Memory is one of the aggregates every backend must serve, so the
shared backend conformance suite (`datastore/conformance`) covers it: scope,
subject, tag and substring filtering, recall ordering, and the fact that expiry is
**carried** rather than interpreted (pruning is NAVI-363, not the store).

The natural write point is therefore **the end of a thought** — a post-thought
analysis pass, at the same lifecycle point where the runner already flushes the
session. Whether that pass is a runtime step or a tool the agent calls, and
whether the navi may also write mid-thought, is left open below.

Tracked as NAVI-351.

## Long-term memory

Searched, and never loaded wholesale. It is an agent-callable **tool** in ADR
0010's sense: the agent reaches for it when the answer is not already in
context. A human prompting recall ("what did we do about X last time?") is a
thought whose prompt asks for recall, resolved through the same tool — one
mechanism covers both entry points.

The archive is both keyword- and vector-indexed, so the tool takes an embedder
supplied by the navi author at construction. It is not a thin CRUD tool.

Settled by [ADR 0040](../adr/0040-semantic-search-over-the-archive.md): the
interface is `model.Embedder` (a public contract, implemented by
`model/ollama` for a local Ollama) and is declared with `navi.WithEmbedder`.
**A navi without one still has an archive** — search is by keyword, which is a
supported configuration rather than a degraded one, so the tier's availability
does not depend on a model being installed (decision 2). Keyword search itself
runs through the `memories_fts` FTS5 index the store has maintained since
migration 4, and matches by **word** rather than by fragment: `config` finds
`configuration`, `onfig` does not (decision 3).

Tracked as NAVI-350.

Like the short-term tier, the archive is partitioned by subject: a search or a
read covers the acting subject's archive and the navi-wide common bucket, while
writes, removals, pruning and backfill are confined to the acting subject's own
archive (ADR 0053 decision 3). The scope vocabulary is unchanged — `memories`
and `navi` — because scope names what kind of note and when it loads, not whose
it is.

### The tiers are a system, not two stores

Short-term memory may record a lightweight **pointer** that relevant information
exists in long-term, so the navi knows to go looking. That is what makes the two
tiers a system: the cheap tier knows what the expensive tier holds. Preserve it
when implementing either side.

## What memory is not

- **Not the thought system.** That is the runtime's main loop — it decides what
  runs next, not what a navi knows. It is the *queue*.
- **Not `datastore.MemoryStore`.** That is the volatile backend — the in-memory
  default that persists nothing — unrelated to the memory tiers.
- **Not the thought transcript.** Sessions record history — what happened.
  Memory records what the navi chose to keep. A portal reads the transcript
  through the thought system, not through a datastore handle, and never learns
  which backend produced it ([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)).
- **Not `note`.** [`tool/note`](../../tool/note/) is a per-navi verbatim
  scratchpad, and its own documentation calls it "deliberately distinct from
  semantic memory". Notes are written and read back exactly; memory is curated
  and searched.
- **Not the retired `internal/memory` package.** It implemented three of the
  four scopes and dropped the load-timing dimension entirely, and it was never
  wired into anything — deleted in the M7 cleanup. Its surface is not the
  interface — see [Provenance](#provenance).

## Open questions

> **Partly settled by [ADR 0037](../adr/0037-memory-tiers-load-timing-and-management.md)**
> (proposed). The write path is a **tool** the agent calls, not a runtime pass;
> the `navi` scope is **long-term**; retention is deliberate rather than
> heuristic; and the load/manage split is that the runtime loads while tools
> manage. The remaining questions below are still open, plus the ones ADR 0037
> raises (the short-term bound, the search result shape, the embedder, pointer
> lifecycle, and prune tooling).
>
> **Settled by [ADR 0053](../adr/0053-principal-scoped-memory.md) and
> [ADR 0039](../adr/0039-short-term-memory-is-budgeted-and-self-pruning.md):**
> records are partitioned by `(scope, subject)`; the navi's own partition is the
> common bucket (read by every thought, written only by navi-originated ones); a
> principal's own partition is private; the short-term budget is measured per
> partition and tuned with `navi.WithShortTermMemoryBudget`; the object surface
> applies the same ownership rule through `object.Scope.Shared`. Granular
> memory-tool grants remain outstanding (NAVI-607).

Recorded rather than silently decided:

1. ~~**Where the `navi` scope belongs.**~~ **Settled (ADR 0037 decision 5):**
   long-term. Loading is a *condition* ("when interacting with a specific navi"),
   not a load time, and a navi cannot know in advance which peers it will meet —
   so always-injecting it would pay context for every peer it might ever
   interact with.
2. ~~**The write path.**~~ **Settled (ADR 0037 decisions 1 and 9):** a tool the
   agent calls, mid-thought or at thought end. There is deliberately no runtime
   post-thought pass, because a pass must decide what to keep without the
   reasoning the thought just did — and that produces the incidental artifact
   this document distinguishes memory from. The cost is that the handoff depends
   on the model choosing to write.
3. ~~**Retention and pruning.**~~ **Settled (ADR 0037 decision 7):** deliberate,
   following ADR 0011 decision 11's stance — unbounded by default, pruned by an
   explicit act. The tool surface must expose it.

## Provenance

This document exists because the design had been lost. It originally lived in
`docs/specs/06-memory/`, retired in #308 by
[ADR 0001](../adr/0001-documentation-model.md) (docs-as-code). It is recoverable
from history:

```sh
git show f5ddc61~1:docs/specs/06-memory/00-memory-system.md
git show f5ddc61~1:docs/specs/06-memory/01-vector-knowledge-base-design.md
```

Two things went wrong, neither worth repeating:

1. **The name was taken by something else.** [runtime.md](./runtime.md) called
   the thought system the navi's "short-term memory" — the queue, which is a
   different thing. With the term occupied, the original meaning had nowhere to
   live.
2. **The tier axis never reached code.** The (now-retired) `internal/memory`
   package kept the scopes as a `Scope` type but not the load timing that makes
   them two tiers, and it was never wired into anything: zero importers, not
   reachable from any binary.

The [rewrite plan](./rewrite-plan.md) scoped the memory subsystem *rewrite* out
of the composition work. That meant "do not rewrite it", and was read as "do not
document it" — so it drifted. Capturing the model here is the fix.

## Related

- [overview.md](./overview.md) — package layout and boundaries
- [runtime.md](./runtime.md) — thought system, agent runs, lifecycle
- [extension-model.md](./extension-model.md) — what belongs on the extension surface
- [rewrite-plan.md](./rewrite-plan.md) — milestones
- [ADR 0010](../adr/0010-three-capability-layers.md) — why short-term memory is
  not one of the three capability layers, and long-term memory is a tool
- [ADR 0011](../adr/0011-persistence-is-a-datastore-component.md) — where history
  and memory are persisted, and why the backend is not a read path
- [ADR 0053](../adr/0053-principal-scoped-memory.md) — principal-scoped
  memory: partitions, the common bucket, and reach gating
- [ADR 0039](../adr/0039-short-term-memory-is-budgeted-and-self-pruning.md) —
  budgeted short-term memory, now measured per partition
- [ADR 0022](../adr/0022-delegated-authorization.md) — `thought.Origin`, whose
  acting principal a memory call runs as
- [ADR 0028](../adr/0028-row-level-read-scoping.md) — row-level read scoping,
  widened by `object.Scope.Shared` for the common bucket
- [ADR 0013](../adr/0013-the-thought-queue-is-the-context-mechanism.md) — why the
  queue, not compaction, is how context stays bounded