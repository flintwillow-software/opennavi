---
status: proposed
date: '2026-12-22'
supersedes: []
amends:
  - ./0016-a-plan-closes-with-a-verification-thought.md
tags:
  - adr
  - thought
  - planning
  - planclose
  - verification
---

# 0056 — A check's follow-up is terminal

## Context

When a plan drains, the runtime synthesizes one check behind it and closes the
plan when the check completes (ADR 0016 decision 3). Closing happens in
`navi/planclose.go`: `closeOne` reads the plan as a thought's
dependency-connected component (`thought.Plan`), and `isPlanEdge` treats **any**
explicit `depends_on` edge as a plan edge. The subject reading returns early
only for a thought that *is* a verification; the stage reading drops only
verification thoughts. Nothing else is excluded.

ADR 0016 decision 3 states the intended bound as "a plan that contains a
verification is left alone, so **a check never spawns another check**". In the
code that guard is narrower than the sentence: it matches a synthesized check
minted *for this plan id* (`t.ID == verifyIDPrefix+planID`,
`navi/planclose.go`, in `closeOne`). A check whose id was minted for a
different plan does not trip it.

That is the opening the loop gets through. A thought queued with
`depends_on` naming a synthesized check joins the plan's dependency component
rather than being excluded from it, so it is read as one of the plan's stages.
When it completes, the component anchored on *it* derives a new plan id, the
special-case guard does not match the old check, and a fresh `verify-<planID>`
is minted. The new check can find a real gap and queue another follow-up, which
joins the component again — without bound, and in direct contradiction of the
decision it appears to implement.

This change **adds** the bound to the closing prompt (`planClosePrompt`,
`navi/planclose.go`): "one check, at most one follow-up … and then stops". Before
it, the runtime held no bound at all — the sentence alone depends on the model
obeying an instruction. A guarantee that lives in a prompt is not a guarantee.

## Decision

A check's follow-up is terminal. The runtime derives the class from the durable
dependency edge **at runtime**, never from model-supplied metadata:

- `isSynthesizedCheck(t)` — a thought the runtime minted to close a plan: its id
  carries the `verify-` prefix (`verifyIDPrefix`). The prefix is the
  discriminator, *not* the `role` metadata: `role` is model-writable through
  `thoughts_update`'s metadata merge (only `origin` and `implicit_dep` are
  refused), so a model that clears `role` on a synthesized check would make the
  class empty again and reopen the recursion. The id is written once at enqueue
  and never rewritten. A model-queued verification with its own id still matches
  `IsVerification()` in the plan-close readings and is excluded there on its own
  footing; it is also treated as a check in the walk below while it is pending
  or running, because a follow-up may name it in `depends_on` before it runs.
- `isCheckFollowUp(t, byID)` — a thought one of whose dependencies is a
  synthesized check (or a verification that is still pending or running), or is
  itself a check follow-up. The class is **inherited**, not one edge deep: a
  memoised, cycle-safe walk over the dependency edges, so the `g → f1 → check`
  shape is caught.

Such a thought is excluded from both readings of a plan:

- as **subject**, `closeOne` (`navi/planclose.go`) returns early and no check is
  synthesized over it;
- as **stage**, the stage filter in the same function leaves it out, so it never
  becomes a stage of the plan it hangs from;
- it is never **planned** either: `planFirstStep` (`navi/planning.go`) returns
  early for the class, so it does not split itself into a new plan
  (load-bearing);
- and `schedulePlanClosed` (`navi/cleanup.go`) leaves it out of its own stage
  reading — that stage filter is the load-bearing exclusion there; its subject
  guard is defence-in-depth only and must NOT be described as load-bearing.

The consequence is that the one follow-up a check may queue after finding a real
gap is neither a plan stage nor ever closed over, and the chain it would
otherwise start cannot begin.

The same exclusion applies to a **memory cleanup**: it is left out of both the
subject reading and the stage reading, because a cleanup descends from the plan
it tidied, and closing it would form a check over its own lineage
(ADR 0039 decision 5).

## Consequences

- The bound ADR 0016 decision 3 states is now real. One synthesized check per
  drained plan, at most one follow-up behind it, and then the chain stops —
  whatever the model writes into the follow-up's metadata, because the class is
  read from the thought's actual dependency edge and not from a claim about it.
- Plan close is no longer recursive over its own tail: a plan that genuinely
  grows a new stage after its check ran still re-closes, but a check's aftermath
  cannot re-enter the plan it came from.
- A check that finds a discrepancy can no longer be escalated *within the plan*.
  Its one sanctioned next step is a single bounded follow-up, and that follow-up
  cannot itself be re-checked. This is deliberate: it is what makes the bound
  finite. A follow-up that needs its own verification has no path today — see
  Open questions.

**Closes ADR 0016 open question 1.** ADR 0016 asks:

> **What happens to a check that finds a discrepancy.** Today the check reports
> it and stops; whether a failed check should propose a fix, re-plan, or
> escalate to the operator is undecided.

The answer this ADR records: the check reports, and the one sanctioned next step
is a single bounded follow-up, which is terminal. Proposing a fix is the
follow-up's job; re-planning and escalation are not paths inside the plan.
Escalating to the operator survives only as reporting on the plan's own
thought, which is always visible.

ADR 0016 is accepted, so this ADR does **not** edit it. It is a forward
amendment: the front matter names it under `amends`, the precedent being
ADR 0052, which amends the same ADR the same way.

## Alternatives considered

1. **A non-plan-edge creator edge.** The runtime could have recorded the
   follow-up's relation to the check as a separate, non-plan kind of edge, so
   `thought.Plan` would not pick it up. Rejected: the follow-up's edge comes
   from the model as an ordinary explicit `depends_on`, so the runtime would have
   to rewrite it into an implicit edge at queue time, and that pushes on the
   root-split rule `isPlanEdge` implements (ADR 0052 decision 8) — for no
   benefit over reading the edge that already exists.
2. **A blanket "do not re-mint if a check already exists" guard.** Rejected: it
   breaks the legitimate case where a plan genuinely grows a new stage after its
   check ran and must be re-closed (`navi/planclose.go`, `closeOne`'s stage loop).
   The guard would suppress a correct close in order to prevent an incorrect one.
3. **A model-set metadata marker** — have the closing prompt stamp the follow-up,
   e.g. `metadata: {role: check-follow-up}`, and trust it. Rejected: this is the
   same prompt-trust the review rejected in the first place. A follow-up whose
   marker was omitted, misspelled, or invented would re-enter the plan, and the
   guarantee would evaporate exactly when it was needed.

**Chosen:** derive the class from the durable dependency edge at runtime.

## Open questions

1. **A follow-up that needs its own check.** With the chain terminal, a
   discrepancy too large for one bounded follow-up has nowhere to go inside the
   plan. Whether the follow-up should be allowed one bounded re-check, or whether
   such a finding should instead be escalated to the operator, is a decision for
   the operator.
2. **The structural key.** The `verify-` id prefix alone is how a synthesized
   check is recognised today. Whether an id prefix is the right long-term key —
   as opposed to a field on the record — is not settled; the prefix works
   because the runtime, not the model, mints those ids, and unlike `role` it is
   not model-writable.
3. **Cleanup symmetry.** A memory cleanup is excluded for a lineage reason
   (ADR 0039 decision 5) rather than because it is a check's follow-up. The two
   exclusions now sit side by side in `navi/planclose.go`; if a third class
   appears, they should probably become one predicate with a stated reason each.

## Related

- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought; this ADR closes its open question 1
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — thought dependencies order a plan; this ADR reads that edge
- [ADR 0039](./0039-short-term-memory-is-budgeted-and-self-pruning.md) — short-term memory is budgeted by tokens and prunes itself; the cleanup thought and its lineage
- [ADR 0051](./0051-dynamic-thought-graph-mutation.md) — the thought graph is mutable at runtime
- [ADR 0052](./0052-proactive-thought-planning.md) — proactive thought planning; the root-split rule and the `amends` precedent
- [runtime.md](../architecture/runtime.md) — closing a plan
