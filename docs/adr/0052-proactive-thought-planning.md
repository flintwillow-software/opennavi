---
status: proposed
date: '2026-12-16'
supersedes: []
amends: ./0016-a-plan-closes-with-a-verification-thought.md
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
  noticed an inaccuracy and simply moved on"). It also cannot make the thought
  decide *before* it has spent its budget discovering its size.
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
  This record changes that reading for a root split (decision 8, amending ADR
  0016).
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

1. **A thought plans itself as its first step, with a heuristic over the
   prompt.** Planning runs as the **thought's first step inside the thought** —
   not at assembly/enqueue: before it grinds, a **heuristic over the thought's
   prompt** parses its **scope and intent** and estimates whether the task
   needs breaking up, with a **child count and shape**. There are three
   shapes: **one child** (the remainder as a single follow-up), a **chain**
   (stages in order), and **fan-out-then-fan-in** (independent branches joined
   by a stage depending on all of them). There is **no planner model call and
   no "planning mode"**: the heuristic is cheap and deterministic, and the
   thought itself — the model that is running — does the splitting when it
   decides the task needs it: it queues the children, writes their prompts, and
   declares their skills. The heuristic's assessment is recorded with the
   thought so "why did this split" is answerable, and a thought it reads as
   small runs as itself. The plan is expressed in records that already exist —
   child thoughts, `DependsOn` edges, and metadata — never a new plan object
   (ADR 0016 rejected a plan object; the graph is the plan). **There is no
   structural child cap**: the runtime declares no maximum child count, and
   the heuristic and the budget signals govern.

2. **The principal capability check is a gate, per child.** The requesting
   principal is `Thought.Origin` (verified, ADR 0022 decision 2), narrowed by
   the mode chosen at enqueue (ADR 0022 decision 4, ADR 0026), and the policy
   is the compiled one (ADR 0021). **Each child is checked against that
   principal's compiled policy and session policy at child creation/enqueue**
   — inherited from the parent *and re-checked*, not inherited alone:
   inheriting the parent's policy without re-checking each child would be a
   security risk down the line, because authority would decay one hop out and a
   descendant could come to schedule or call something the origin principal
   could not. The check therefore belongs at the child's door, alongside the
   mode selection and dependency validation already there (`navi/assemble.go`
   at the door, ADR 0026 decision 3; `Enqueue` → `validateDeps`, ADR 0015
   decision 5). A principal with no origin is the navi's service principal
   `navi:<name>` (ADR 0021 decision 10), which is how the runtime's own
   machinery keeps working under fail-closed authorization (ADR 0022 decision
   9). Child thoughts inherit the origin and lineage (ADR 0022 decision 3), so
   the per-child check has the right principal to evaluate; a child refused at
   the gate is not enqueued.

3. **The mid-run pivot is a deliberate move-on, and the model makes the call.**
   When a running thought discovers new information about the task or that an
   implementation step is taking longer than expected, it **pivots**: update
   the thought queue and memory to reflect what it learned, then move on to the
   next thought. **The trigger is an explicit model decision — no runtime
   threshold decides a pivot.** The runtime supplies the budget signals as
   advisory input — the turn-budget notice (NAVI-662: `PerTurnHook`/`TurnCounter`,
   last quarter of `MaxTurns`) and the context-budget deferral notice
   (`internal/agent/budget.go` at 80% of `ContextBudget`) — and the thought
   contributes what it observed; the model weighs them and decides. A pivot
   **ends the thought with `complete`** after writing the handoff: it is not a
   **park**, which is either an interruption by a more urgent arrival
   (preemption, ADR 0035) or a deliberate shelving (ADR 0035 decision 8), and
   it is not a grind to the cap. The pivot's write path is the thought tools
   that exist: `thoughts_create` for new steps, `thoughts_update` (priority /
   status / metadata / context) for adjustments, `stm_write` for the handoff,
   `thoughts_delete` for what is no longer needed.

4. **A pivot leaves the successor legible — handoff plus a dependent child.**
   The floor is two things and both are required: **short-term memory**
   (`stm_write`, ADR 0037 — the inter-thought carrier, ADR 0013) and the
   **child thought created as a dependent** — `thoughts_create` with
   `depends_on` naming what it continues, its prompt stating the next concrete
   step, and its skills declared (ADR 0013 decision 5). A pivot that leaves
   neither is just a thought that stopped early. The runtime floor from ADR
   0035 decision 3 (a mechanical handoff note when a thought is stopped without
   writing one) stands; the thought's own writes are the ceiling.

5. **The model decides the work; the runtime decides the envelope.** This is
   the line between what is a model decision and what is a runtime decision:
   - **Model decisions** — *what* the task decomposes into: the content of each
     child's prompt, which skills each child loads, how many children (the
     heuristic's count is an estimate, not a cap), the shape (among the three
     forms), and, on a pivot, whether to pivot, what to rewrite, and what the
     successor's prompt and handoff say. Only the model knows what "verified"
     or "done" means for a particular task (ADR 0016's split, applied to
     planning).
   - **Runtime decisions** — the *envelope and the guarantees*: the first-step
     heuristic (decision 1), whether a child is legal (the per-child principal
     capability check of decision 2, the door's dependency validation —
     `Enqueue`/`validateDeps`, ADR 0015 decision 5), the budget signals a plan
     and a pivot read and the ceilings they are calibrated to, the implicit
     creator dependency (NAVI-657), and that a drained plan is closed with a
     verification (ADR 0016, decision 8). **No structural child cap is
     declared**; the heuristic and the budget signals govern.
   - **Policy is never a model decision.** The capability gate is evaluated by
     the policy engine against the compiled ceiling and the principal (ADR
     0021, ADR 0022 decision 1), and a mode can only narrow (ADR 0026). A
     model's answer to "is this allowed" is not an input the runtime reads.

6. **Planning reads the signals it already has and invents no new ones.** The
   turn-budget notice and the context-budget deferral notice (NAVI-662) are
   the mid-run signals; the first-step heuristic reads the **same ceilings**
   the run uses (`MaxTurns`, `ContextBudget`): a task whose prompt plus its
   assembled context does not fit one thought's budget is estimated as more
   than one stage, and one that does runs as itself. The runtime owns the
   signals and the plan's legality; the guidance (`core_thoughts` / a planning
   skill) owns what the model does with them. NAVI-681 carries the guidance and
   the architecture docs (`docs/architecture/runtime.md`, `overview.md`,
   `skill/core.go`); this record is the decision they follow. `core_thoughts`
   v0.3.0 is already at 1498 of the 1500-token test budget
   (`navi/skills_test.go` `TestInventoryTokenCost`), so the guidance half needs
   a budget decision, not just prose, in NAVI-681.

7. **Children stay locked behind the parent — the implicit creator edge is
   kept.** A child created by a running thought is blocked until its creator
   completes (NAVI-657), whichever path created it — emergent `thoughts_create`
   or the first-step plan. **The edge is not relaxed for planned children:** a
   child that started before the parent wrote its `stm_write` handoff would
   run without full context, and the edge also avoids races between the parent
   and its children and gives the plan flow control. So a plan's children
   release only after the parent finishes: the plan is sequential at its head
   **by construction**, and a planned fan-out cannot start while the parent
   runs. That is correct — the work the children stand for is not done until
   the parent is — and it bounds what a plan can buy: it does not start
   parallel branches while the parent runs, but it makes the branches explicit,
   ordered, and checked before the parent finishes. The edge is marked
   `implicit_dep` in metadata, and decision 8 now reads it for the creator as
   the plan's head.

8. **The creator is the plan's head when it is the root of the split —
   amending ADR 0016's reading.** When a thought is the root of a split — a
   parentless thought that creates children — **the creator counts as the
   plan's head for close/cleanup**. `thought.Plan()` today skips `implicit_dep`
   edges in both directions by design, so plan close sees only user-declared
   stage edges and a parentless split (NAVI-679) reads as an orphan plan: with
   one child the plan is the child alone and no verification is queued
   (`len(stages) < 2` in `navi/planclose.go`); with two or more children the
   children are not joined to each other by the implicit edge and the parent is
   not a stage. This record changes that reading for a root split: the creator
   is the plan's head, so a single-child split is a plan that can close and be
   verified, and a multi-child split includes its creator as the head stage.
   **ADR 0016 is accepted and immutable, so this is a forward amendment
   recorded here** (and named in this record's `amends:` frontmatter) — the
   same mechanism ADR 0027 used to amend ADR 0021. A plan's stages still
   declare explicit `depends_on` edges where one stage follows another (a
   fan-in stage depends on its branches): the creator-as-head answers the root,
   not the ordering between children. The exact seam — whether `thought.Plan()`
   stops skipping the implicit edge for a root split or `navi/planclose.go`
   special-cases the creator — is open question 1.

9. **No second scheduler, no second plan object, no second dependency
   vocabulary — and no child cap.** Pre-run planning and the mid-run pivot ride
   the existing graph (`DependsOn`, ADR 0015), the existing door validation,
   the existing budget signals, and the existing plan close. A plan is still a
   dependency-connected set of thoughts; there is no plan registry, no sequence
   numbers, and no structural child cap. Edge rewrites — insert a step between
   existing ones, rework downstream thoughts — need the mutation seam from the
   sibling epic **NAVI-671** (`UpdateDependencies`/`InsertBetween`/`Rework`),
   and `thoughts_update` (NAVI-673) for the tool surface; neither exists in the
   tree today (`thoughts_update` changes priority, status, metadata, and
   context, not `depends_on`). This ADR is specified against that seam and
   builds no second mutation mechanism; until it lands, the pivot's
   chain-update half is blocked and the pivot's first slice is its own handoff
   and newly created children.

## Consequences

- **A plan exists from the thought's first step.** A thought that is too large
  is split deliberately, with a shape and an order, rather than discovered at
  the cap — the split becomes inspectable and ordered in the queue's graph
  instead of emerging in the model's transcript.
- **A plan cannot launder capability, and authority does not decay by a hop.**
  The requesting principal's compiled policy bounds **each child** at creation,
  and per-call authorization (ADR 0022 decision 1) still governs each child's
  tool calls; inheriting the parent's policy alone is rejected as a security
  risk.
- **The model stays the author of work; the runtime stays the author of the
  envelope.** Same split as ADR 0016, applied to planning: the model knows what
  to do, the runtime knows what is legal, and the two never trade places.
- **A pivot is the model's call, so a thought that should have pivoted still
  might not.** A runtime threshold would guarantee a stop but would also force a
  pivot the model knows is wrong; the ruling accepts the judgement risk in
  exchange for the model's context, with the budget notices as advice. The
  turn-budget notice remains the periodic cue and the context notice the
  one-shot cue (NAVI-662).
- **A pivot costs a turn boundary, not the thought.** The handoff is written in
  the thought that learned the new information, the successor reads it, and
  the thought completes — no grinding to the cap, no unrecorded abandonment.
- **Planning is cheap and cannot fail on a provider.** The heuristic is a pure
  estimate over the prompt and the ceilings: no extra provider round trip, no
  planner mode, no latency at the door — which is why it can run as the
  thought's first step rather than needing a model call at `Enqueue`, where the
  assembler contract reads only compiled skills and in-RAM memory, never the
  queue (ADR 0013 decision 2, `navi/assemble.go`).
- **Planning can still be wrong.** A heuristic over the prompt can over-split a
  small task into more thoughts than needed, and an under-split leads back to
  the cap; with no structural child cap, nothing clamps an over-eager split.
  The budget signals and the mid-run pivot are the correction, which is why
  both halves of this record belong together.
- **The creator is the plan's head, so `thought.Plan()` and plan close must
  change.** `implicit_dep` edges are no longer invisible to `thought.Plan()`
  for a root split (decision 8): `Plan()`, `PlanSinks()`, `PlanSucceeded()` and
  `navi/planclose.go`'s `closeOne` change behaviour for parent-child edges, and
  the plan-close tests must be re-read against the amendment to ADR 0016. A
  plan's stages still need explicit edges between them where one follows
  another.
- **A planned fan-out is serialized behind its parent.** Keeping the implicit
  creator edge means children cannot start until the parent completes, so a
  plan buys ordering and legibility, not parallelism during the parent's run —
  and it buys the handoff guarantee: a child never starts before the parent's
  `stm_write` is written.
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

- **Model-call-only planning (a planner prompt for every thought).** Rejected:
  every thought pays an extra provider round trip before it starts, the planner
  cannot run at the door (the assembler reads only compiled skills and in-RAM
  memory, never the queue — ADR 0013 decision 2), and a model cannot be the
  authority for deciding whether it may do the work (decision 5). Decision 1
  takes the heuristic over the prompt instead, and the running model does the
  splitting.
- **No planning step — rely on emergent splitting with better guidance.**
  Rejected: `core_thoughts` v0.3.0 already carries the guidance ("reaching for
  tools is information" — NAVI-662), and a thought still discovers its size by
  hitting the cap. Guidance cannot make a thought decide before it has spent
  its budget, and cannot be the guarantee — the same reasoning ADR 0016 applied
  to verification.
- **Planning at assembly/enqueue rather than as the thought's first step.**
  Rejected: the assembler runs at `Enqueue`, outside `q.mu`, and its contract
  reads only compiled skills and in-RAM memory, never the queue (ADR 0013
  decision 2, `navi/assemble.go`) — it cannot see the queued work a plan would
  depend on — while a first step inside the thought can see the run's actual
  `TurnCounter` and context position. Planning therefore happens in the
  thought's first step (decision 1).
- **Inherit the parent's policy alone (parent-only gate).** Rejected: it is a
  security risk down the line — authority would decay one hop out, and a
  descendant could come to schedule or call something the origin principal
  could not. Each child is re-checked at child creation/enqueue (decision 2).
- **A runtime threshold for the pivot (the turn or context notice decides).**
  Rejected: the notice is advisory input, and whether what the thought learned
  warrants a pivot is a judgement only the running model has the context to
  make. The trigger is the model's explicit decision (decision 3).
- **Relax the implicit creator edge for planned children.** Rejected: a child
  that started before the parent wrote its `stm_write` handoff would run
  without full context; keeping the edge also avoids parent/child races and
  gives the plan flow control (decision 7).
- **A structural child cap, declared at build time.** Rejected for now: no
  child cap is declared; the first-step heuristic and the budget signals
  govern, and a cap can be added later on evidence.
- **A plan object or planning service separate from the dependency graph.**
  Rejected: the graph is already the plan (ADR 0016), and a second source of
  truth would have to stay in sync with `DependsOn` and survive restarts.
- **Keep `thought.Plan()` skipping `implicit_dep` edges and treat a parentless
  split as an orphan plan.** Rejected: the creator is the plan's head when it
  is the root of the split (decision 8, amending ADR 0016's reading), so a
  split is a plan that can close and verify.
- **Let the mid-run pivot rewrite edges through `thoughts_update` now.**
  Rejected: edges are validated at the door under ADR 0015 decision 5 (ids
  exist, no cycle); a mutate-after-the-fact path needs cycle repair and
  re-scheduling rules, which is why ADR 0015 deferred it and NAVI-671 owns the
  seam.
- **A second scheduler or a separate planning queue.** Rejected: one queue, one
  set of rules — ADR 0013 already established the queue as *the* context
  mechanism, and ADR 0035 rejected a separate scheduler for the same reason.

## Open questions

1. **The creator-as-head implementation seam.** Whether `thought.Plan()` stops
   skipping `implicit_dep` edges for a root split, or `navi/planclose.go`'s
   `closeOne` special-cases the creator, and what that does to `PlanSinks()`,
   `PlanSucceeded()`, and the existing plan-close tests (decision 8).
2. **How the first-step heuristic estimates.** Its inputs are the prompt and
   the ceilings; what it does when the estimate is uncertain (split or run as
   itself), and whether any threshold is declared at build time or narrowable
   at runtime (ADR 0006), is not designed.
3. **Where a plan's shape is recorded for inspection.** The heuristic's
   assessment is "recorded with the thought" (decision 1) — whether that is
   metadata on the thought, a field on the record, or only an event on the
   queue is left to the implementation.

## Related

- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — the thought queue is the context mechanism; assembly at creation
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — thought dependencies order a plan; the door validation and the deferred edge rewrite
- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought; the reading this amends (the creator as the plan's head, decision 8)
- [ADR 0021](./0021-principals-trust-and-policy.md) — principals, trust, and the compiled policy
- [ADR 0022](./0022-delegated-authorization.md) — delegated authorization; `Origin`, lineage, the mode session
- [ADR 0026](./0026-mode-session-policy.md) — the session policy a mode imposes
- [ADR 0027](./0027-attribution-records.md) — the forward-amendment convention this record follows for ADR 0016
- [ADR 0035](./0035-priority-classes-and-strict-preemption.md) — preemption, parking, and the runtime handoff-note floor
- [ADR 0037](./0037-memory-tiers-load-timing-and-management.md) — short-term memory as the inter-thought carrier
- [runtime.md](../architecture/runtime.md) — thought system, dependencies, closing a plan
- [memory.md](../architecture/memory.md) — short-term memory
