---
status: proposed
date: '2026-12-16'
supersedes: []
tags:
  - adr
  - thought
  - queue
  - dependencies
---

# 0051 — The thought graph is mutable at runtime: dependency rework and insert-between with Enqueue-equivalent validation

## Context

[ADR 0015](./0015-thought-dependencies-order-a-plan.md) gave a plan of thoughts
an order: `thought.Thought.DependsOn []string` names the thoughts a thought
waits for, persisted with the row (migration 15), skipped by `Queue.Dequeue`
until every id has reached `complete`, and validated at the door by
`Enqueue`. [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md)
reads the same graph — the dependency-connected component **is** the plan
(`thought.Plan`, `PlanSinks`, `PlanSucceeded`) — and closes a drained plan with
a synthesized verification whose id derives from the current sinks.

ADR 0015 fixed the edges once, at creation, and ADR 0016 reads them as they
stand. ADR 0015 decision 6 made the first part explicit:

> Dependencies are set at creation only: fixing them there keeps the graph
> acyclic by construction and leaves no repair path to design.

and its alternatives-considered section deferred the consequence rather than
closing it:

> **Letting `thoughts_update` rewrite the edges.** Deferred rather than
> rejected: it would need cycle repair and re-scheduling rules. Not needed for
> the plan-in-one-direction case this solves.

That deferral is now the gap. What exists today, concretely:

- **`Queue` has no dependency mutation.** Its public surface is `Enqueue`,
  `Dequeue`, `BumpPriority`, `Pause` (and the checkpointed / reason / handoff
  park forms), `Resume`, `Cancel`, `Complete`, `Fail`, `Retry`, `Delete`,
  `AppendContext`, `MergeMetadata`, and the `GetThought`/`GetThoughts` reads.
  None of them touches `DependsOn`.
- **`thoughts_update` (`tool/thoughts/thoughts.go`) cannot rewrite a plan.**
  Its schema takes `id` (required), `priority`, `status`
  (`pause`|`resume`|`cancel`), `reason`, `metadata` (a merge), and
  `context_append` — `additionalProperties: false`, so nothing else is
  expressible. It has no `depends_on` and no prompt rewrite. `thoughts_create`
  is the only way to set `depends_on`, and it sets it once, at creation.
- **A thought that discovers the plan is wrong has only one move: cancel the
  downstream thought and re-create it.** That is lossy in three ways. The
  thought's *record* goes with it — its id, its `Prompt`, its `Context`, its
  `Result`, its history and its transcript are all addressed by id. Its *edges*
  go with it — anything that already named that id in `DependsOn` now names a
  cancelled record, and cancelling a pending thought **fails its own dependents
  transitively** (ADR 0015 decision 4), so one replacement cascades through a
  branch. And the replacement is a different thought: nothing links the
  decision "I rewrote this stage" to what the stage used to be.
- **Nothing removes the cause.** The discovery that a plan is wrong is made by
  the thought that is *doing the work* — the running thought that finds the
  step is bigger than one unit, or that a new stage belongs between two
  existing ones, or that a downstream thought's prompt addresses the wrong
  problem now. That thought is the only one with the information needed to
  revise the plan; the plan was written before the work was understood.

Two edges of the graph are already special and any mutation has to respect
them. **Implicit creator dependencies** (NAVI-657): `thoughts_create` appends
the creator to a child's `DependsOn` when the creator is running or pending,
and tags the edge with `Metadata["implicit_dep"] = creatorID` so
`thought.Plan` skips it in both directions — it is a scheduling edge, not a
plan stage. **Preemption release edges** are the existing precedent for
mutating edges on a live graph: `clearVictimEdges` clears a dangling
`PreemptedBy` when a preemptor is deleted, resumes the victim, and dirty-marks
each touched thought.

There is also one reader outside the scheduler that will see the shape change:
the portal TUI's chain grid (ADR 0049, NAVI-658/659), which derives a tile from
the closure of `DependsOn` at render time.

## Decision

1. **The dependency graph is mutable at runtime, through the queue, and the
   queue is its only writer.** A mutation seam is added to `*thought.Queue`,
   the concrete type `registry.QueueHandle` already carries to the thoughts
   tools; callers (the tool handlers, the runtime, anything in-process) call
   the methods and never assign `DependsOn` on a record. Every mutation runs
   under `q.mu`, with validation and the write inside the same critical
   section — no window between "validated" and "applied". `ThoughtSystem`, the
   narrowed interface components receive, is deliberately **not** widened:
   rewiring a plan is the model's tool surface, not a connector capability.

2. **`Queue.UpdateDependencies(id string, dependsOn []string) error` replaces a
   thought's explicit dependency set.** The slice is the *whole* set, not a
   merge: a caller adding a prerequisite must name every dependency it keeps
   (and an empty slice clears the explicit edges, so a thought that discovers
   its prerequisite is unnecessary can be released). The method replaces
   `DependsOn` (preserving the implicit edge — decision 7), sets `UpdatedAt`,
   and marks the thought dirty. It does **not** cascade to dependents:
   blockedness is derived from the edges (ADR 0015 decision 2), so every
   dependent's view changes the moment the edge set does, and there is no
   stored `blocked` status to invalidate. Two scheduling consequences follow
   from the existing rules rather than from new ones:
   - a rewire that **unblocks** a pending thought emits an event so the pool
     re-drains, exactly as a dependency completing does (ADR 0015 decision 2).
     The event is what wakes the pool — `watchForWork` signals on any queue
     event — so there is no new wakeup mechanism, and no preemption call: a
     thought that becomes claimable this way behaves like one whose last
     dependency just completed;
   - a rewire that adds an **already-dead** dependency (failed or cancelled)
     must not leave the dependent blocked forever: the ADR 0015 decision 4
     rule settles it — the pending dependent is failed with a detail naming
     the dependency, through the same `propagateFailure` path that already
     handles a dead dependency.

3. **The validation is the door's, not a second validator.** `UpdateDependencies`
   (and every other mutation below) runs the same `validateDeps` and
   `dependsOnCycle` checks `Enqueue` runs, against a candidate carrying the
   *proposed* edges, before the record is touched: an unknown id is
   `ErrThoughtNotFound` naming the id (a successor is enqueued after its
   predecessor), a self-dependency is refused, and an edge that would close a
   cycle is refused with the id that closes it. `dependsOnCycle` walks the
   *stored* graph, so a row adopted from an external writer — the case the
   cycle guard exists for, because such a row bypasses the door — is validated
   on the same terms. A rejected mutation leaves the record exactly as it was.
   There is one validator; a second copy in the tool or the queue would drift.

4. **State eligibility: `pending` and `paused` are rewirable; `running` and
   terminal thoughts are refused.** A running thought's dependencies have
   already gated its claim — every id was complete when it was dequeued — so a
   rewrite can neither un-run it nor make it wait, and would only misdescribe
   what gated it; to rework a running thought, pause it first (then it is
   paused, and eligible). A terminal thought (`complete`, `cancelled`) is the
   record of what happened, and it is the record plan close reads: rewriting
   its edges would change a finished plan's membership and sinks
   retroactively. Refusals are lifecycle errors naming the state, in the
   style of `Delete`'s state-naming rejection.

5. **`Queue.InsertBetween(downstreamID string, newThought *Thought) error`
   composes an enqueue and a rewire in one critical section.** `newThought`
   is a stage to place between the upstream and `downstreamID`:
   - the upstream it is inserted after is `newThought.DependsOn` if the
     caller set it, and `downstreamID`'s current **explicit** dependency set
     when it is empty (the implicit creator edge, if any, stays with the
     downstream — decision 7 — and is not inherited as an explicit edge);
   - the new thought passes the ordinary door checks (unique id, pending
     status, `validateDeps`);
   - `downstreamID`'s dependency set is then rewritten so every occurrence of
     the split upstream ids is replaced by `newThought.ID` (deduplicated),
     validated as a candidate edge set, and its state must be eligible
     (decision 4). If the downstream does not depend on any of the split ids
     there is nothing to insert between and the call is refused.
   Both records change under one `q.mu` hold, so no observer sees the
   half-graph (new stage queued, downstream still pointing at the old upstream).
   Both are marked dirty, and after unlock the call emits `EventEnqueued` for
   the new thought plus a graph-change event for the downstream (decision 8).
   It is the one composite operation: `InsertBetween` is for in-process callers
   that want the insertion atomic in the queue; the model does not call it
   (decision 10). Whether it is also crash-atomic as a single store write is
   left open — persistence writes records independently (decision 8).

6. **`Queue.Rework(id string, change ThoughtChange) error` is the content
   seam, and it does not carry edges.** `ThoughtChange` holds the optional
   content fields a pivot needs: `Prompt` (replace), `Context` (replace),
   `ContextAppend` (append — the same operation as `AppendContext`), and
   `Metadata` (merge, by the same rule as `MergeMetadata`, which refuses the
   `origin` safety rail and, per decision 7, the queue-owned `implicit_dep`
   tag). `DependsOn` is deliberately absent: edges have one writer
   (`UpdateDependencies`) and one validator (decision 3), so a rework cannot
   bypass the graph invariants by going through the content path. Eligibility
   is decision 4's — a running thought's prompt is already in flight, so pause
   first if it must be reworked. `MergeMetadata` and `AppendContext` keep
   their existing signatures and behaviour; `Rework` is the one-call form of
   the content fields.

7. **Implicit creator dependencies are queue-owned and survive every rewire.**
   The effective dependency set is the explicit set plus the edge named by
   `Metadata["implicit_dep"]`. `UpdateDependencies` replaces only the explicit
   part: the queue re-adds the implicit creator edge, keeps the
   `implicit_dep` tag untouched, and validates the effective set through the
   same validator — so a rewire cannot drop a child's creator gate (NAVI-657)
   and a rewire cannot promote the implicit edge into a plan stage
   (`thought.Plan` keeps skipping it). `implicit_dep` is not writable through
   the metadata merge or `Rework`, for the same reason `origin` is not: it is
   the queue's tag, not a thought's field. (Today the key is a string literal
   in `thought/plan.go` and in `thoughts_create`'s handler and is not protected
   by `MergeMetadata`; NAVI-672 names it as a constant and protects it.)

8. **A graph mutation is an evented, dirty-marked change — not a status
   transition.** No `Transition` is taken: blockedness is derived (ADR 0015
   decision 2) and stays derived. Under `q.mu` the mutation validates, writes
   `DependsOn`, stamps `UpdatedAt`, and calls `markDirty` on each mutated
   record; events are collected under the lock and emitted after releasing it,
   because handlers re-enter the queue (`OnEvent` handlers call `GetThought`,
   and emitting under `q.mu` deadlocks, NAVI-67). The new event is an additive
   `EventKind`, **`EventGraphChanged`**, carrying the thought id and a detail
   naming what changed (e.g. the new dependency set) — additive in the same
   way `EventDeleted` was. It wakes the worker pool (`watchForWork` signals on
   any queue event), lets the portal refresh a shape it is drawing, and gives
   plan close its new signal (decision 9). Persistence is the dirty-set
   flusher (NAVI-338 memory-first): a rewire is **not** on the synchronous
   `syncSave` list (park checkpoint, adoption claim, delete), so its loss
   window is the documented flush interval, and the `Recover`/reconcile
   adoption path skips queue-known ids, so an in-memory rewrite is not
   clobbered by a later store scan.

9. **Plan close re-evaluates when the graph changes (ADR 0016).** The plan is
   the dependency-connected component, so a rewire changes membership and
   sinks, and the existing close rule already copes with a shape change: a
   synthesized check for an earlier, smaller sink set is cancelled if still
   pending and superseded by the check derived from the current sinks, while a
   check that already ran is kept and the successor added (NAVI-382). The one
   new obligation: plan close's trigger cannot be completion-only. A plan can
   become succeeded because of a rewire — removing a pending member from the
   component, or attaching an already-complete thought — with no
   `EventCompleted` firing at all, so the close listener signals its sweep on
   `EventGraphChanged` as well as on completion. The deterministic
   `verify-<planID>` id and `closeOne`'s existing-verification dedupe keep a
   repeated signal from queueing a duplicate check, and decision 4's refusal of
   terminal rewires keeps a plan that has already closed from changing shape.

10. **`thoughts_update` carries `depends_on` and the rework fields, and the
    navi reworks in steps across turns.** `tool/thoughts/thoughts.go`'s
    `thoughts_update` schema (currently `additionalProperties: false`) gains:
    `depends_on` (array of ids, **the full replacement explicit set**, `[]`
    clears — the tool guides the model to read the thought first and pass
    every dependency it should keep), `prompt` (replace), and `context`
    (replace; `context_append` remains for appending). Each field maps to one
    queue call — `UpdateDependencies`, `Rework` — and the handler does **not**
    pre-validate dependencies itself: it surfaces the queue's error naming the
    id and the rule, so the door rules live in one place. `InsertBetween` is
    not exposed as a tool. The model performs a rework **stepwise**: pause or
    leave the downstream, `thoughts_create` the new stage (getting its id),
    then `thoughts_update` the downstream with the new `depends_on`, and
    `thoughts_update` its prompt/context if the task changed. Each call is
    independently valid, so the intermediate graph — new stage queued, edge
    not yet moved — is a valid graph, and no multi-call transaction spans
    turns. The tool's `Description`, `PromptSnippet` and `PromptGuidelines`
    must be updated with the schema (today's description names only priority,
    status, metadata and context), and `thoughts_create`'s chaining guideline
    gains the edit path: when a stage turns out wrong, rewire it with
    `thoughts_update` rather than cancelling and re-creating it.

## Consequences

- **A thought can pivot instead of cancelling.** The navi that discovers an
  over-long step or a missing stage can insert the stage, repoint the
  downstream at it, and rework the downstream's prompt — keeping the thought's
  id, record, transcript, result and incoming edges, and without the
  transitive failure cascade a cancellation would cause.
- **The graph is no longer acyclic by construction at the door alone.** The
  cycle guard and id checks are now on the hot path for every rewire, not just
  for rows adopted from an external writer — one validator reused is a
  correctness requirement now, not tidiness.
- **Plan close now has two triggers** (completion and graph change) and one
  deterministic id; the dedupe and the sink-set comparison already make a
  re-close safe, but a plan's shape can change after a check has run, so "the
  plan" is a moving target up to the point a plan is left alone.
- **One new `EventKind` in the vocabulary** (`EventGraphChanged`, additive), and
  a rewire emits after unlock like every other event. Observers that only
  listen for completion will not see a pure rewire.
- **There is no history of what the edges were.** A rewire moves `UpdatedAt`
  and fires an event; the old `DependsOn` is not recorded, so "what did this
  stage wait on before?" is answerable only from the transcript of the tool
  call that changed it.
- **No `ThoughtSystem` change**, so components are unaffected and a connector
  cannot rewire a plan; the tool path reaches the seam through `*Queue`.
- **Docs and diagrams follow in NAVI-675** — `docs/architecture/runtime.md`,
  `overview.md`, and `skill/core.go` still describe dependencies as
  creation-only and are not touched by this record's PR.

## Alternatives considered

- **Cancel the downstream thought and re-create it.** Rejected: it loses the
  record (id, prompt, context, result, transcript, history), loses the edges —
  anything naming the id now names a cancelled record — and cascades: a
  cancellation fails pending dependents transitively (ADR 0015 decision 4), so
  replacing one stage can fail a branch.
- **One atomic rework call from the model** (a `thoughts_rework` that creates
  the stage, rewires, and rewrites prompts in one call). Rejected as the
  surface: the second step depends on the id the first step returned, so a
  single structured call cannot name it without the runtime synthesizing the
  insertion; a stepwise sequence is also a valid graph at every intermediate
  point, which is what a plan under concurrent workers needs. `InsertBetween`
  exists for in-process callers that want the composite under one lock.
- **A separate graph-mutation tool** (e.g. `thoughts_depends`). Rejected: the
  model already reaches for `thoughts_update` to reshape a thought; a second
  tool would duplicate the partial-update semantics, the id lookup and the
  validation surface, and the core-skill prompt budget is tight. `depends_on`
  belongs in the tool that edits a thought.
- **Leave the edges creation-only (ADR 0015 decision 6).** Rejected now that a
  real plan has needed the edit: the discovery is made by the thought doing the
  work, and its only remaining move is the lossy cancel+recreate above.
- **Expose raw record mutation** (a setter that assigns `DependsOn` without the
  graph checks). Rejected: the graph is the queue's invariant; an unchecked
  write makes self-dependencies and cycles reachable and makes the adoption-only
  cycle guard pointless. Validation must run in the same lock as the write.
- **Carry `depends_on` through `Rework`.** Rejected for this decision: one
  writer of the edge set and one validator; a content rework that could also
  rewrite edges would have to reimplement or re-order the graph checks.

## Open questions

1. **Which states may be rewired, and whether a terminal thought is ever
   editable.** The decision fixes `pending` and `paused` as eligible and
   refuses `running` and terminal (`complete`/`cancelled`) thoughts; whether a
   terminal thought's edges should ever be correctable (a record fix), and
   whether a running thought's `DependsOn` may be rewritten purely for
   accuracy, is deferred.
2. **Atomic vs stepwise, and transaction semantics.** The tool surface is
   deliberately stepwise across turns and `InsertBetween` is atomic only within
   the queue's lock; whether the tool should also offer a single atomic rework
   call, and whether `InsertBetween` must be crash-atomic as one store write
   rather than two dirty-marked records persisted by the flusher, is deferred.
3. **How the TUI DAG reacts to a runtime shape change.** The chain grid
   (ADR 0049, NAVI-658/659) reads `DependsOn` at render time; whether a
   mid-run rewire should animate, invalidate a cursor sitting on a node whose
   edges just moved, or keep a tile stable while its shape changes, is
   deferred to the TUI work once the event exists.
4. **`Rework`'s field set: prompt/context or dependencies.** The decision gives
   `Rework` the content fields (prompt, context, metadata) and keeps
   `depends_on` on `UpdateDependencies`; whether `Rework` should also carry
   `depends_on` (one call for content and edges), or be a dependencies-only
   alias, is deferred to implementation when the tool surface settles.

## Related

- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — a task too large for one thought becomes a plan of thoughts
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — thought dependencies order a plan; this ADR amends its decision 6 (edges creation-only) and takes up its deferred alternative (rewriting edges through `thoughts_update`)
- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought; this ADR adds a graph-change signal to the close
- [ADR 0035](./0035-priority-classes-and-strict-preemption.md) — priority classes and strict preemption; `clearVictimEdges` is the edge-mutation precedent
- [ADR 0049](./0049-the-portal-tui-is-a-tabbed-client.md) — the portal TUI's chain-grid home is a reader of the graph at render time
- [runtime.md](../architecture/runtime.md) — thought dependencies; closing a plan (updated in NAVI-675)
