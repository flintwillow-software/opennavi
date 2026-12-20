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

1. **Operational fields are mutable at runtime, through the queue, and the
   queue is their only writer.** A mutation seam is added to `*thought.Queue`,
   the concrete type `registry.QueueHandle` already carries to the thoughts
   tools; callers (the tool handlers, the runtime, anything in-process) call
   the methods and never assign a field on a record. Every mutation runs
   under `q.mu`, with validation and the write inside the same critical
   section — no window between "validated" and "applied". `ThoughtSystem`, the
   narrowed interface components receive, is deliberately **not** widened:
   rewiring a plan is the model's tool surface, not a connector capability.

2. **`Queue.Update(updates ...ThoughtUpdate) error` is the one update surface,
   and it takes one entry for a single edit or several for a batch.**
   `ThoughtUpdate` names one thought and the operational fields to change,
   each optional so an omitted field is left alone: `DependsOn` (the *whole*
   replacement explicit set — nil leaves it, an empty slice clears the explicit
   edges), `Priority`, a lifecycle action (`pause`, `resume`, `cancel`, and
   `retry` to reopen a failed thought — dispatched to the existing
   park/resume/cancel/retry paths so the transition matrix still governs),
   `Prompt` (replace), `Context` (replace), `ContextAppend` (append — the same
   operation as `AppendContext`), and `Metadata` (merge, by the same rule as
   `MergeMetadata`, which refuses the `origin` safety rail and, per decision 7,
   the queue-owned `implicit_dep` tag). There is **no** separate content-rework
   call: prompt, context and metadata are entries on this same seam as
   `depends_on` and `priority`, and `depends_on` is validated through the same
   dependency path inside it (decision 4). `Queue.UpdateDependencies(id string,
   dependsOn []string) error` stays as the dependency-only convenience and
   routes through the same path; `BumpPriority`, `MergeMetadata`,
   `AppendContext`, and the lifecycle methods keep their existing signatures
   and behaviour as the single-field forms.

3. **A batch is validated against the candidate graph and is all-or-nothing.**
   Every entry is checked (decision 4) before any live record is touched, with
   the checks evaluated against the graph as it would be with *all* entries
   applied: a cycle only the combination closes is caught, and a combination
   that is valid is not rejected entry-by-entry against the stale graph. A
   rejected entry leaves the whole batch unchanged; when every entry passes,
   the changes commit under the same `q.mu` hold, so no observer sees a
   half-applied batch, and the dead-dependency settling (ADR 0015 decision 4)
   runs against the committed graph. `UpdateDependencies` is the one-entry
   case and carries the same guarantee.

4. **The validation is the door's, not a second validator.** `Update` (and
   every other mutation below) runs the same `validateDeps` and
   `dependsOnCycle` checks `Enqueue` runs, against a candidate carrying the
   *proposed* edges, before the record is touched: an unknown id is
   `ErrThoughtNotFound` naming the id (a successor is enqueued after its
   predecessor), a self-dependency is refused, and an edge that would close a
   cycle is refused with the id that closes it. `dependsOnCycle` walks the
   *stored* graph (the candidate overlay for a batch), so a row adopted from an
   external writer — the case the cycle guard exists for, because such a row
   bypasses the door — is validated on the same terms. A rejected mutation
   leaves the record exactly as it was. There is one validator; a second copy
   in the tool or the queue would drift.

5. **Every operational field on any thought is mutable except a finished
   record.** Eligible: `pending`, `running`, `paused`, `failed`. Immutable:
   `complete` and `cancelled` — the record of what happened, and the record
   plan close reads; rewriting one would change a finished plan's membership
   and sinks retroactively, so a mutation naming one is refused with an error
   naming its state (in the style of `Delete`'s state-naming rejection).
   What mutating a non-finished thought means, precisely:
   - **A failed thought can be reopened**, and its operational fields are
     editable — fixing a failed stage's prompt, edges or priority and then
     reopening it (`retry`, failed → pending) is the recovery path, not a
     cancel-and-recreate.
   - **A running thought's operational fields are editable too, and the edit
     does not un-run it.** The worker owns a claim clone (the existing
     copy-in/copy-out design), so a prompt or context edit does not change
     the run in flight; it is on the record for the next time the thought is
     claimed, after a reopen or retry. A dependency edit does not pause,
     cancel or re-gate the running thought — `Dequeue` is not consulting it,
     and the gate re-applies on a later `retry`. A priority edit changes the
     record for the same future claim; it does not preempt or requeue a
     running thought. Its **edges still change the graph immediately**: plan
     membership and sinks are read from the record, so dependents and plan
     close see the new shape at once.
   - **Lifecycle transitions still obey the transition matrix.** A `status`
     action goes through the existing transition paths and guards: a running
     thought pauses, completes or fails through their own paths, and cannot
     be cancelled without pausing first; a failed thought can only move to
     pending; `complete` and `cancelled` have no outgoing transitions and are
     refused outright. (This narrows today's `BumpPriority`, which looks a
     thought up in any state; the immutability rule is enforced by the seam
     rather than left to each caller.)

6. **`Queue.InsertBetween(downstreamID string, newThought *Thought) error`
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
     (decision 5). If the downstream does not depend on any of the split ids
     there is nothing to insert between and the call is refused.
   Both records change under one `q.mu` hold, so no observer sees the
   half-graph (new stage queued, downstream still pointing at the old upstream).
   Both are marked dirty, and after unlock the call emits `EventEnqueued` for
   the new thought plus a graph-change event for the downstream (decision 8).
   It is the one composite operation: `InsertBetween` is for in-process callers
   that want the insertion atomic in the queue; the model does not call it
   (decision 10). Whether it is also crash-atomic as a single store write is
   left open — persistence writes records independently (decision 8).

7. **Implicit creator dependencies are queue-owned and survive every rewire.**
   The effective dependency set is the explicit set plus the edge named by
   `Metadata["implicit_dep"]`. `DependsOn` edits replace only the explicit
   part: the queue re-adds the implicit creator edge, keeps the
   `implicit_dep` tag untouched, and validates the effective set through the
   same validator — so a rewire cannot drop a child's creator gate (NAVI-657)
   and a rewire cannot promote the implicit edge into a plan stage
   (`thought.Plan` keeps skipping it). `implicit_dep` is not writable through
   the metadata merge or `Update`, for the same reason `origin` is not: it is
   the queue's tag, not a thought's field. (Today the key is a string literal
   in `thought/plan.go` and in `thoughts_create`'s handler and is not protected
   by `MergeMetadata`; NAVI-672 names it as a constant and protects it.)

8. **A graph mutation is an evented, dirty-marked change — not a status
   transition of its own.** A `depends_on` or content edit takes no
   `Transition`: blockedness is derived from the edges (ADR 0015 decision 2)
   and stays derived; a lifecycle action on the same seam goes through the
   existing transition paths, which emit their own events (`EventPaused`,
   `EventResumed`, `EventCancelled`, ...). Under `q.mu` the mutation validates,
   writes the changed fields, stamps `UpdatedAt`, and calls `markDirty` on
   each touched record; events are collected under the lock and emitted after
   releasing it, because handlers re-enter the queue (`OnEvent` handlers call
   `GetThought`, and emitting under `q.mu` deadlocks, NAVI-67). The new event
   is an additive `EventKind`, **`EventGraphChanged`**, carrying the thought
   id and a detail naming what changed (e.g. the new dependency set) —
   additive in the same way `EventDeleted` was. It wakes the worker pool
   (`watchForWork` signals on any queue event), lets the portal refresh a
   shape it is drawing, and gives plan close its new signal (decision 9).
   Persistence is the dirty-set flusher (NAVI-338 memory-first): an edit is
   **not** on the synchronous `syncSave` list (park checkpoint, adoption
   claim, delete), so its loss window is the documented flush interval, and
   the `Recover`/reconcile adoption path skips queue-known ids, so an
   in-memory edit is not clobbered by a later store scan.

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
   repeated signal from queueing a duplicate check, and decision 5's
   immutability of finished records means a completed or cancelled member's own
   edges never move; a plan can still gain or lose non-finished members (a
   rewire, or a reopened failed stage), which is what the re-close rule
   handles.

10. **`thoughts_update` carries every operational field, in single and batch
    form, and the navi reworks in steps across turns.**
    `tool/thoughts/thoughts.go`'s `thoughts_update` schema (currently
    `additionalProperties: false`) gains: `depends_on` (array of ids, **the
    full replacement explicit set**, `[]` clears — the tool guides the model
    to read the thought first and pass every dependency it should keep),
    `prompt` (replace), `context` (replace; `context_append` remains for
    appending), and `retry` in the `status` enum (reopen a failed thought).
    It also gains a **batch form**: either the existing single form (`id` plus
    fields) or `updates`, an array of entries each carrying the same
    per-thought fields (`id` required), with duplicate ids in one batch
    refused — one call, one all-or-nothing queue mutation. `reason` keeps its
    pairing with a pause action, per entry. The handler maps the call onto one
    `Queue.Update` call (the single form is a one-entry batch, so the batch is
    all-or-nothing) and does **not** pre-validate dependencies itself: it
    surfaces the queue's error naming the id and the rule, so the door rules
    live in one place. `InsertBetween` is not exposed as a tool. The model
    performs a rework **stepwise**: `thoughts_create` the new stage (getting
    its id), then `thoughts_update` — one entry or a batch — the downstream
    thoughts with the new `depends_on`, `prompt`/context, and priority. Each
    call is independently valid, so the intermediate graph — new stage queued,
    edge not yet moved — is a valid graph, and a batch covers the
    several-thought edits that name ids the model already holds. The tool's
    `Description`, `PromptSnippet` and `PromptGuidelines` must be updated with
    the schema (today's description names only priority, status, metadata and
    context), and `thoughts_create`'s chaining guideline gains the edit path:
    when a stage turns out wrong, rewire it with `thoughts_update` rather than
    cancelling and re-creating it.

11. **A rewire leaves no history.** A mutation moves `UpdatedAt` and emits
    `EventGraphChanged`; the prior `DependsOn` (or any other previous field
    value) is not recorded, and that is by design rather than a gap. The
    record states the plan as it stands — nothing reads a previous edge set,
    since `thought.Plan` and plan close read the current edges — and the
    change is observable where it happens: `EventGraphChanged` at the time,
    and the transcript of the tool call that made it as the record of what
    changed and why. A per-thought version history would be a second store to
    keep in step with the queue and to carry across restarts, for no reader.

## Consequences

- **A thought can pivot instead of cancelling.** The navi that discovers an
  over-long step or a missing stage can insert the stage, repoint the
  downstream at it, and rewrite the downstream's prompt — keeping the thought's
  id, record, transcript, result and incoming edges, and without the
  transitive failure cascade a cancellation would cause. A failed stage can be
  fixed and reopened for the same reason.
- **Every operational field is editable except a finished record.** `complete`
  and `cancelled` thoughts are immutable; a failed thought can be edited and
  reopened; a running thought's record can be corrected while the run in
  flight is untouched (the worker owns its claim clone), with its edges
  visible to dependents and plan close at once. The rule is enforced by the
  seam, which narrows today's `BumpPriority` (it looks a thought up in any
  state).
- **The graph is no longer acyclic by construction at the door alone.** The
  cycle guard and id checks are now on the hot path for every rewire, not just
  for rows adopted from an external writer — one validator reused is a
  correctness requirement now, not tidiness.
- **Batch editing adds a candidate-graph validation step.** Every entry in a
  batch is checked against the graph as the batch would leave it, so a cycle
  only the combination closes is caught; a rejected entry leaves every thought
  unchanged, and observers never see a half-applied batch.
- **Plan close now has two triggers** (completion and graph change) and one
  deterministic id; the dedupe and the sink-set comparison already make a
  re-close safe, but a plan's shape can change while it is live — a member
  rewired, a failed stage reopened — so "the plan" is a moving target up to
  the point its records are finished.
- **One new `EventKind` in the vocabulary** (`EventGraphChanged`, additive), and
  an edit emits after unlock like every other event. Observers that only
  listen for completion will not see a pure rewire.
- **A rewire keeps no history, deliberately.** A rewire moves `UpdatedAt`
  and fires `EventGraphChanged`; the prior `DependsOn` is not recorded. The
  record is the plan as it stands, not a log of how it got there: whatever
  needs to know what a stage waited on before reads the transcript of the
  tool call that changed it.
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
- **One atomic model call that also creates the stage** (a `thoughts_rework`
  that inserts and rewrites prompts in one step). Rejected as the surface: the
  second step needs the id the first returned, so a single structured call
  cannot name it without the runtime synthesizing the insertion; the tool is
  stepwise with a **batch** update for edits among thoughts whose ids the
  model already holds. `InsertBetween` exists for in-process callers that want
  the composite under one lock.
- **A separate content-rework call (`Rework`, `ThoughtChange`).** Rejected: a
  second update surface for prompt, context and metadata would duplicate the
  partial-update semantics, the lock discipline and the validation surface;
  content fields belong on the one update seam, whose `depends_on` path stays
  the validated dependency path.
- **A separate graph-mutation tool** (e.g. `thoughts_depends`). Rejected: the
  model already reaches for `thoughts_update` to reshape a thought; a second
  tool would duplicate the partial-update semantics, the id lookup and the
  validation surface, and the core-skill prompt budget is tight. `depends_on`
  belongs in the tool that edits a thought.
- **Restrict mutation to `pending`/`paused` and refuse `running`/terminal
  thoughts.** Rejected: the record is not the run in flight, and refusing a
  running or failed thought's edit forces the lossy cancel+recreate exactly
  where a correction is most urgent — a stage that is running long or failing.
  Only `complete` and `cancelled` records are immutable.
- **One-by-one updates with no batch surface.** Rejected: a rework touching
  several thoughts would leave half-applied intermediate graphs visible and
  could not express a rewire whose validity depends on more than one thought
  moving; the batch is validated against the candidate graph and applied
  under one lock.
- **Leave the edges creation-only (ADR 0015 decision 6).** Rejected now that a
  real plan has needed the edit: the discovery is made by the thought doing the
  work, and its only remaining move is the lossy cancel+recreate above.
- **Expose raw record mutation** (a setter that assigns `DependsOn` without the
  graph checks). Rejected: the graph is the queue's invariant; an unchecked
  write makes self-dependencies and cycles reachable and makes the adoption-only
  cycle guard pointless. Validation must run in the same lock as the write.

## Open questions

1. **Batch and insert-between durability across a crash.** The queue seam is
   all-or-nothing within the lock and the tool surface is stepwise across
   turns, so no transaction spans turns; whether a batch or `InsertBetween`
   must also be crash-atomic as one store write rather than several
   dirty-marked records persisted independently by the flusher, is deferred.
2. **TUI DAG presentation of a shape change.** The requirement is settled — the
   chain grid (ADR 0049, NAVI-658/659) refreshes on `EventGraphChanged` — and
   an animation is optional polish: whether to animate the transition, and how
   a cursor or a tile behaves across an in-flight redraw, is left to the TUI
   work.

## Related

- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — a task too large for one thought becomes a plan of thoughts
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — thought dependencies order a plan; this ADR amends its decision 6 (edges creation-only) and takes up its deferred alternative (rewriting edges through `thoughts_update`)
- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought; this ADR adds a graph-change signal to the close
- [ADR 0035](./0035-priority-classes-and-strict-preemption.md) — priority classes and strict preemption; `clearVictimEdges` is the edge-mutation precedent
- [ADR 0049](./0049-the-portal-tui-is-a-tabbed-client.md) — the portal TUI's chain-grid home is a reader of the graph at render time
- [runtime.md](../architecture/runtime.md) — thought dependencies; closing a plan (updated in NAVI-675)
