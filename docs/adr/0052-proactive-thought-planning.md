---
status: proposed
date: '2026-12-16'
supersedes: []
tags:
  - adr
  - thought
  - planning
  - queue
---

# 0052 — Proactive thought planning: a thought plans its children and pivots mid-run

## Context

Today a thought runs **blind to its own size**. It either gets through the work
or dies at the turn cap (`MaxTurns`, agent default 32, the navi-standard template
64) or the context budget (`DefaultThoughtBudget`, 16 000 tokens), and splitting
into children is **emergent**: the model decides mid-run, at the moment it
already suspects it is too large, to call `thoughts_create`. Nothing reads the
prompt before the run, estimates the shape of the work, checks whose authority
the work stands under, or plans the children up front. The runtime carries
**guidance and signals**, and that is all.

What exists today, and its limits:

- **`core_thoughts` v0.3.0 is guidance, not a plan.** It says a task larger than
  one thought becomes a plan of thoughts, that a child does not run until its
  creator completes (NAVI-657), that repeated tool-reaching is information that
  the thought is too large ("finish the unit in hand, write the handoff with
  `stm_write`, and queue a CHILD"), and that a plan closes with a verification
  thought (ADR 0016). The guidance is advisory and the model is free to ignore
  it — the failure ADR 0016 already recorded for verification ("the model
  noticed an inaccuracy and simply moved on"). It also cannot plan *before* the
  run: by the time the notice fires, the thought has already spent its budget
  discovering its size.
- **Two runtime signals exist and are ignored until the cap is close.** The
  per-turn **turn-budget notice** (NAVI-662: `PerTurnHook`/`TurnCounter` in
  `internal/agent/perturn.go`, reaching `AgentConfig.MaxTurns` through
  `navi.WithMaxTurns`) fires on every provider round trip inside the last
  quarter of the cap. The **context-budget deferral notice**
  (`internal/agent/budget.go`, once per run at `defaultBudgetWarning = 0.8` of
  `ContextBudget`) tells the thought it is approaching its context budget.
  Both are advisory text appended to the LLM-facing messages only; neither
  changes what the runtime will do.
- **Dependencies order a plan (ADR 0015).** `Thought.DependsOn` is the order:
  validated at the door (`Enqueue` → `validateDeps`: every id must exist, no
  self-dependency, no cycle), durable with the row, and honoured by `Dequeue`
  (only `complete` satisfies). `thoughts_create` takes `depends_on` and
  returns the created id. The model can build a chain today; nothing plans one
  for it.
- **A child implicitly depends on its creator (NAVI-657).** When a running
  thought calls `thoughts_create`, the child is appended to the creator's id
  and marked `Metadata["implicit_dep"] = creatorID`, so the child is blocked
  until the parent completes whatever its priority. This is why "queueing
  urgent follow-up work is not a way to stop sooner" (the `core_thoughts`
  line, and the fix in 0.8.1 that stopped a blocked child from preempting its
  own parent).
- **`thought.Plan()` excludes `implicit_dep` edges in both directions**, by
  design, so the plan-close mechanism only sees user-declared plan edges
  (`thought/plan.go`: the dependents map and the backward walk both skip the
  edge). The consequence — recorded in NAVI-679 — is that a **parentless**
  thought that splits into children is invisible to the plan machinery: with
  one child the plan is the child alone (`len(stages) < 2` in
  `navi/planclose.go`, so no verification is queued at all); with two or more
  children the children are not joined to each other by the implicit edge and
  the parent is not a stage, so each child reads as its own one-member plan
  unless the split also declared explicit `depends_on` edges between stages.
- **The principal is carried, and the gate is per call.** `Thought.Origin` is
  the verified principal that caused the thought (ADR 0022 decision 2; never
  author-supplied), `OriginInfo` the request facts, `Lineage` the
  thought-to-thought chain; a follow-up inherits the origin from the thought it
  continues (`InheritFrom`, wired from `navi/assemble.go`'s `parentThought`).
  The mode chosen at enqueue is a session policy that may only narrow the
  principal's own (ADR 0022 decision 4, ADR 0026), validated at the door. ADR
  0022 decision 1's four enforcement points authorize **each call**; nothing
  checks a *plan* — "what work this principal may cause to be scheduled" —
  before the work is scheduled.

The task the child epic describes needs three things the current design has no
mechanism for: **pre-run planning** (a thought plans itself into children from
the scope and intent of its prompt, under its principal's authority, with a
shape tied to its budget), a **mid-run pivot** (on new information or an
over-long step, rewrite the queue and memory, then move on rather than grind),
and **dynamic chain update** (insert steps between existing ones, rework
downstream — which needs the sibling epic NAVI-671's mutation seam). This
record decides the design; it does not implement it.

## Decision

1. **A thought plans before it runs.** Pre-run planning is a step on the
   thought's path, owned by the runtime: before the thought grinds, obtain for
   it a **plan** — the **scope and intent** parsed from its prompt, a
   **principal capability check**, and a **child count and shape** — and record
   it with the thought so "why did this split" is answerable. There are three
   shapes: **one child** (the remainder as a single follow-up), a **chain**
   (stages in order), and **fan-out-then-fan-in** (independent branches joined
   by a stage depending on all of them). A thought that plans to no children
   runs as itself. Where this runs (at assembly/enqueue or as the thought's
   first step) and whether the plan comes from a model call or a heuristic over
   the prompt are open questions 1 and 2; what is decided is that **the plan
   exists before the thought runs and is expressed in records that already
   exist** — child thoughts, `DependsOn` edges, and metadata — rather than in a
   new plan object (ADR 0016 rejected a plan object; the graph is the plan).

2. **The principal capability check is a gate, not a suggestion.** The
   requesting principal is `Thought.Origin` (verified, ADR 0022 decision 2),
   narrowed by the mode chosen at enqueue (ADR 0022 decision 4, ADR 0026), and
   the policy is the compiled one (ADR 0021). Before a child plan is emitted,
   every child is checked against that principal's compiled policy and session
   policy: **a plan may not schedule work the requesting principal could not
   cause itself**. A principal with no origin is the navi's service principal
   `navi:<name>` (ADR 0021 decision 10), which is how the runtime's own
   machinery keeps working under fail-closed authorization (ADR 0022 decision
   9). Child thoughts inherit the origin and lineage (ADR 0022 decision 3), so
   the authority is not lost by the work being deferred. A child refused at the
   gate is not enqueued.

3. **The mid-run pivot is a deliberate move-on, not a grind.** When a running
   thought discovers new information about the task or that an implementation
   step is taking longer than expected, it **pivots**: update the thought
   queue and memory to reflect what it learned, then move on to the next
   thought. The signals are the ones the runtime already supplies — the
   turn-budget notice (NAVI-662: `PerTurnHook`/`TurnCounter`, last quarter of
   `MaxTurns`) and the context-budget deferral notice (`internal/agent/budget.go`
   at 80% of `ContextBudget`) — plus the thought's own observation of new
   information. The runtime supplies the signals; the guidance tells the model
   what to do with them. A pivot **ends the thought with `complete`** after
   writing the handoff: it is not a **park**, which is either an interruption
   by a more urgent arrival (preemption, ADR 0035) or a deliberate shelving
   (ADR 0035 decision 8), and it is not a grind to the cap. The pivot's write
   path is the thought tools that exist: `thoughts_create` for new steps,
   `thoughts_update` (priority / status / metadata / context) for adjustments,
   `stm_write` for the handoff, `thoughts_delete` for what is no longer needed.

4. **A pivot leaves a legible successor.** The handoff is carried in two places
   and both are required: **short-term memory** (`stm_write`, ADR 0037 — the
   inter-thought carrier, ADR 0013) and the **successor's own record** — its
   prompt states the next concrete step, its `depends_on` names what it
   continues, and its skills are declared (ADR 0013 decision 5). A pivot that
   leaves neither is just a thought that stopped early. The runtime floor from
   ADR 0035 decision 3 (a mechanical handoff note when a thought is stopped
   without writing one) stands; the thought's own writes are the ceiling.

5. **The model decides the work; the runtime decides the envelope.** This is
   the line between what is a model decision and what is a runtime decision:
   - **Model decisions** — *what* the task decomposes into: the content of each
     child's prompt, which skills each child loads, how many children (within
     the runtime's envelope), the shape (among the three allowed), and, on a
     pivot, what to rewrite and what the successor's prompt and handoff say.
     Only the model knows what "verified" or "done" means for a particular task
     (ADR 0016's split, applied to planning).
   - **Runtime decisions** — the *envelope and the guarantees*: whether a plan
     is required and legal (the shape envelope, the child cap, the principal
     capability check of decision 2, the door's dependency validation —
     `Enqueue`/`validateDeps`, ADR 0015 decision 5), the budget signals that
     trigger a pivot and the ceilings a plan is calibrated to, the implicit
     creator dependency (NAVI-657), and that a drained plan is closed with a
     verification (ADR 0016).
   - **Policy is never a model decision.** The capability gate is evaluated by
     the policy engine against the compiled ceiling and the principal (ADR
     0021, ADR 0022 decision 1), and a mode can only narrow (ADR 0026). A
     model's answer to "is this allowed" is not an input the runtime reads.

6. **Planning reads the signals it already has and invents no new ones.** The
   turn-budget notice and the context-budget deferral notice (NAVI-662) are
   the mid-run signals; the pre-run plan is calibrated to the **same ceilings**
   the run uses (`MaxTurns`, `ContextBudget`): a task whose prompt plus its
   assembled context does not fit one thought's budget plans more than one
   stage, and one that does runs as itself. The runtime owns the signals and
   the plan's legality; the guidance (`core_thoughts` / a planning skill) owns
   what the model does with them. NAVI-681 carries the guidance and the
   architecture docs (`docs/architecture/runtime.md`, `overview.md`,
   `skill/core.go`); this record is the decision they follow. `core_thoughts`
   v0.3.0 is already at 1498 of the 1500-token test budget
   (`navi/skills_test.go` `TestInventoryTokenCost`), so the guidance half needs
   a budget decision, not just prose, in NAVI-681.

7. **The implicit creator dependency is a stage edge the plan must know
   about.** A child created by a running thought is blocked until its creator
   completes (NAVI-657), whichever path created it — emergent `thoughts_create`
   or a pre-run plan. So a plan's children release only after the parent
   finishes: the plan is sequential at its head **by construction**, and a
   planned fan-out cannot start while the parent runs. That is correct — the
   work the children stand for is not done until the parent is — and it bounds
   what a pre-run plan can buy: it does not start parallel branches while the
   parent runs, but it makes the branches explicit, ordered, and checked
   before the parent finishes. The edge is marked `implicit_dep` in metadata so
   the plan-close machinery ignores it.

8. **Plan close still reads user-declared edges, and the parentless split is a
   named gap.** `thought.Plan()` excludes `implicit_dep` edges in both
   directions by design, and this ADR does not change that. A consequence
   (NAVI-679) is recorded rather than silently patched: with one child the
   plan is the child alone and no verification is queued (`len(stages) < 2` in
   `navi/planclose.go`); with two or more children the children are not joined
   to each other by the implicit edge and the parent is not a stage, so they
   read as unrelated one-member plans. **A pre-run plan must therefore declare
   explicit stage edges** (the `depends_on` links between children) so the plan
   it emits is a plan the plan-close machinery can see. Whether the creator
   should count as the plan's **head** when it is the root of the split is open
   question 6; the first slice is explicit stage edges.

9. **No second scheduler, no second plan object, no second dependency
   vocabulary.** Pre-run planning and the mid-run pivot ride the existing graph
   (`DependsOn`, ADR 0015), the existing door validation, the existing budget
   signals, and the existing plan close. A plan is still a dependency-connected
   set of thoughts; there is no plan registry and no sequence numbers. Edge
   rewrites — insert a step between existing ones, rework downstream thoughts —
   need the mutation seam from the sibling epic **NAVI-671**
   (`UpdateDependencies`/`InsertBetween`/`Rework`), and `thoughts_update`
   (NAVI-673) for the tool surface; neither exists in the tree today
   (`thoughts_update` changes priority, status, metadata, and context, not
   `depends_on`). This ADR is specified against that seam and builds no second
   mutation mechanism; until it lands, the pivot's chain-update half is blocked
   and the pivot's first slice is its own handoff and newly created children.

## Consequences

- **A plan is explicit before the work starts.** A thought that is too large is
  split deliberately, with a shape and an order, rather than discovered at the
  cap — the split becomes inspectable and ordered in the queue's graph instead
  of emerging in the model's transcript.
- **A plan cannot launder capability.** The requesting principal's compiled
  policy bounds the plan before any child exists, and per-call authorization
  (ADR 0022 decision 1) still governs each child's tool calls.
- **The model stays the author of work; the runtime stays the author of the
  envelope.** Same split as ADR 0016, applied to planning: the model knows what
  to do, the runtime knows what is legal, and the two never trade places.
- **A pivot costs a turn boundary, not the thought.** The handoff is written in
  the thought that learned the new information, the successor reads it, and
  the thought completes — no grinding to the cap, no unrecorded abandonment.
- **Planning before the run can be wrong.** An estimate from the prompt can
  over-split a small task into more thoughts than needed, and an under-split
  leads back to the cap. The budget estimate is soft; the mid-run pivot is the
  correction, which is why both halves ship together.
- **A parentless split is invisible to plan close as the machinery reads the
  graph today** (NAVI-679): the implicit edge is skipped, so a parent splitting
  into children reads as orphan plan(s) and with a single child there is no
  verification at all. A pre-run plan must declare explicit stage edges to be
  closable; whether the creator should be the head is open question 6.
- **The runtime pays for planning.** Whichever form the pre-run plan takes
  (open question 1), it is work before the thought's own work: a model call at
  the door adds latency to every thought and cannot run inside `Queue.Enqueue`'s
  assembler contract, which runs outside `q.mu` and reads only compiled skills
  and in-RAM memory, never the queue (ADR 0013 decision 2, `navi/assemble.go`).
- **`thoughts_update` cannot rewrite edges today** (NAVI-673): inserting a step
  between existing ones or reworking downstream thoughts waits for NAVI-671's
  seam. The pivot's first slice is therefore the handoff plus new children, not
  an arbitrary graph rewrite.
- **Core guidance grows past its budget.** `core_thoughts` v0.3.0 is at 1498 of
  the 1500-token test budget; a planning section needs a budget decision in
  NAVI-681, not just prose.
- **Docs and diagrams follow in NAVI-681.** `docs/architecture/runtime.md`,
  `overview.md`, and `skill/core.go` do not yet describe this decision and must
  be brought in line without diverging from these rules.

## Alternatives considered

- **Heuristic-only pre-run planning.** Rejected as the whole mechanism: a
  heuristic can count, clamp, and check policy, but it cannot decide what a
  task decomposes into — that is the model's judgement. A heuristic can still
  supply the estimate and the envelope (open question 1).
- **Model-call-only planning (a planner prompt for every thought).** Rejected
  as the whole mechanism: every thought pays an extra provider round trip
  before it starts, a model call cannot run inside the `Enqueue` assembler
  contract, and a model cannot be the authority for deciding whether it may do
  the work (decision 5). A planner prompt can be one of the two halves (open
  question 1).
- **No pre-run plan — rely on emergent splitting with better guidance.**
  Rejected: `core_thoughts` v0.3.0 already carries the guidance ("reaching for
  tools is information" — NAVI-662), and a thought still discovers its size by
  hitting the cap. Guidance cannot plan before the run and cannot be the
  guarantee — the same reasoning ADR 0016 applied to verification.
- **A plan object or planning service separate from the dependency graph.**
  Rejected: the graph is already the plan (ADR 0016), and a second source of
  truth would have to stay in sync with `DependsOn` and survive restarts.
- **Make the creator the head of its split's plan, so plan close sees the
  parentless split.** Deferred to open question 6 rather than decided: it
  would reverse the deliberate `implicit_dep` exclusion that plan close
  depends on and change the semantics of `thought.Plan()`, `PlanSinks()`, and
  `PlanSucceeded()` for every parent-child edge. The first slice is explicit
  stage edges in any plan that wants to be closable.
- **Let the mid-run pivot rewrite edges through `thoughts_update` now.**
  Rejected: edges are validated at the door under ADR 0015 decision 5 (ids
  exist, no cycle); a mutate-after-the-fact path needs cycle repair and
  re-scheduling rules, which is why ADR 0015 deferred it and NAVI-671 owns the
  seam.
- **A per-child policy recheck vs. parent-only.** Deferred to open question 3:
  the parent gate (decision 2) refuses a plan before any child is emitted, and
  per-call authorization still governs each child's tool calls; whether a
  separate per-child enqueue-time check is required is open.
- **A second scheduler or a separate planning queue.** Rejected: one queue,
  one set of rules — ADR 0013 already established the queue as *the* context
  mechanism, and ADR 0035 rejected a separate scheduler for the same reason.

## Open questions

1. **Is pre-run planning a model call (a planner prompt) or a heuristic over
   the prompt, or both?** (NAVI-677) A planner prompt can judge intent and
   shape, but costs a round trip and cannot run in the assembler; a heuristic
   is cheap, deterministic, and can check policy, but cannot know what a task
   decomposes into.
2. **Does planning happen at assembly/enqueue (before the thought ever runs) or
   as the first step inside the thought?** (NAVI-677) At the door it is loud
   and early and fits `SetAssembler`'s contract (no queue access, no I/O); as a
   first step it can see the run's actual turn/context counters and make a
   model call, but the thought has already started.
3. **Must the plan be re-checked against the compiled policy per child?**
   (NAVI-677) The parent's origin and mode gate the plan; ADR 0022 decision 1's
   per-call check still governs each child's tool calls — whether a separate
   per-child enqueue-time check is required, and whether it belongs in the door
   or the planner, is open.
4. **What triggers a pivot?** (NAVI-678) An explicit model decision when it
   learns something new, a runtime threshold (turn/context budget), or both —
   and how does the thought signal a pivot versus an ordinary completion?
5. **How does the pivot leave the successor legible?** (NAVI-678) Handoff via
   `stm_write`, the child's prompt, `depends_on`, or all three — what is the
   floor the runtime guarantees and what is the model's job?
6. **Should the creator count as the plan's head for close/cleanup when it is
   the root of the split, or is an orphan plan the correct reading with only
   the single-child case needing a rule?** (NAVI-679)
7. **How much can a pre-run plan promise given the implicit creator
   dependency?** A child cannot run while its creator is running (NAVI-657),
   so a planned fan-out is serialized behind the parent until it completes —
   whether a pre-run plan may relax the implicit edge for planned children (and
   what that would mean for plan close) is not decided.
8. **Where the child cap and shape envelope live.** Whether the runtime
   declares a maximum child count and the allowed shapes as a compile-time
   declaration (ADR 0006) or as a per-thought or per-request choice, and how a
   plan that exceeds it is trimmed.

## Related

- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — the thought queue is the context mechanism; assembly at creation
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — thought dependencies order a plan; the door validation and the deferred edge rewrite
- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought; the model-content / runtime-guarantee split
- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, trust, and the compiled policy
- [ADR 0022](./0022-delegated-authorization.md) — delegated authorization; `Origin`, lineage, the mode session
- [ADR 0026](./0026-mode-session-policy.md) — the session policy a mode imposes
- [ADR 0035](./0035-priority-classes-and-strict-preemption.md) — preemption, parking, and the runtime handoff-note floor
- [ADR 0037](./0037-memory-tiers-load-timing-and-management.md) — short-term memory as the inter-thought carrier
- [runtime.md](../architecture/runtime.md) — thought system, dependencies, closing a plan
- [memory.md](../architecture/memory.md) — short-term memory
