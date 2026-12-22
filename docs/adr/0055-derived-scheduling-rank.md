---
status: proposed
date: '2026-12-21'
supersedes: []
amends:
  - ./0035-priority-classes-and-strict-preemption.md
tags:
  - adr
  - scheduler
  - priority
  - queue
  - ranking
---

# 0055 — A derived scheduling rank, not a priority rewrite

## Context

ADR 0035 orders the pending queue by `(priority, created_at)` — urgency first,
arrival second (decision 4). Priority is *declared*: whoever knows the event
states how urgent it is, a navi's `thoughts_update` can set it, and
`BumpPriority` writes it as user-visible state (decision 6). The queue
deliberately does not second-guess that.

The gap is that nothing reconsiders the backlog when new work arrives. A plan
is a chain of thoughts: the head runs, and the stages behind it sit pending. A
navi that queues a fresh p1 while a chain is half-done gets a queue that
treats the two as peers — the chain's next stage and the unrelated new thought
are ordered by arrival alone. A chain that has already paid for its first
stage (a warmed context, a branch, a half-written plan) has no claim on the
queue over a thought that has paid nothing, and it can be starved by a stream
of fresh arrivals at the same urgency (ADR 0035 open question 2).

The obvious fix — have the rebalance rewrite `Priority` — is the one thing
that must not happen. It would make priority a scheduler-derived value, fight
every explicitly-set priority, and make `BumpPriority` a write that the next
enqueue silently undoes.

## Decision

**1. The rebalance is a derived rank, held outside `Thought`.** The queue
gains `ranks map[string]rank`, computed from the locked snapshot by
`rebalanceLocked()` and consumed only by `sortPending`. `rank` is
`{urgency, chainBonus, arrival, id}` and orders by urgency asc, then chain
bonus asc, then arrival asc, then id asc — `id` last and unique, so the order
is total and does not depend on the input permutation.

**2. The chain bonus is the whole rebalance.** `chainBonus` is `0` when the
thought's lineage has a live member in `running` or `paused` — the lineage root
itself or a sibling — that is, the thought is the next stage of a chain that is
half-done — and `1` otherwise. A
half-done chain's next stage therefore precedes a fresh peer at the same
urgency, and nothing else about the order moves: urgency is still the first
key, so a p0 fresh thought still beats a p5 chain stage.

**3. Nothing stored is written.** `rebalanceLocked()` reads
`pending`/`running`/`paused` and writes only `ranks`. It performs no I/O, no
clock read (arrival is the already-stamped `CreatedAt`), and no `Priority`
write. `BumpPriority` is unchanged and keeps writing stored `Priority`: it is
just another state change that triggers a fresh recompute.

**4. The rank is recomputed at the top of `sortPending`, not at the 16 call
sites (11 in `thought/queue.go`, 3 in `thought/reconcile.go`, and one each in
`thought/routing.go` and `thought/update.go`).** Every ordering path — enqueue,
bump, resume, respond, retry, cancel of a live (paused) thought, end-of-turn auto-continue, crash recovery,
adoption — REACHES `sortPending`, so computing there means no call site has to
know the rank exists and none can forget to refresh it. `Dequeue` was the
exception: it ordered the pending slice without re-ranking, so a claim that
changed the live set could leave the survivors stale. That is now covered by an
explicit `sortPending()` inside `Dequeue` (NAVI-708), pinned by
`TestClaimReranksTheRemainingSiblings`. The terminal paths (`Complete`, `Fail`,
`Cancel`) do not call it directly either. `Complete` and `Fail` end in
`resumeVictimsOf`, whose last statement is an unconditional `sortPending()`, and
so does the *paused* branch of `Cancel` (`cancelLocked`) — cancelling a live
thought ends its chain exactly as a completion does. A *pending* `Cancel` skips
it, correctly: a thought that was never live contributed nothing to its
lineage's liveness, so removing it cannot leave a sibling's rank stale. Option
(a) of the PR #554 review, no code change; all three terminal paths are pinned by
`TestTerminalPathReranksTheSurvivingSiblings`, whose `Cancel` case pauses the root
first because `Cancel` refuses a running thought.
The comparator reads the rank map directly and `rebalanceLocked()` runs first in
the same function, so an entry absent from the map is unreachable.

**The adoption pass re-ranks once, at the end.** Adopting an externally
created thought changes the live set the chain bonus is derived from, and the
two adoption branches differ: `ThoughtPaused` only appended to `q.paused`,
while `ThoughtFailed` appended to `q.pending` unsorted. Stage 1 therefore
added ONE `q.sortPending()` at the end of `reconcileOnce`'s adoption loop —
after `q.settlePendingDependents(&evts)` and immediately before
`q.mu.Unlock()` (`thought/reconcile.go:212`) — rather than an edit in each
branch: one pass over the whole loop, mirroring `recover()` at
`thought/queue.go:260`, not a paused-only rule. Pinned by
`TestPausedAdoptionReranksThePendingSiblings`.

**5. Capacity and preemption are untouched.** `reservedSlotBand`,
`findSlotFor` and `preemptCandidate` keep reading `EffectivePriority`, never
the rank. The rebalance changes the ORDER of the pending list only: it cannot
make a thought eligible for a reserved slot it did not qualify for, and it
cannot make an equal-priority thought preempt a runner (decision 10). Because
the bonus lives in a rank that is structurally not a priority, it cannot
reintroduce the fixed preemption threshold decision 2 removed.

**6. ADR 0035 decisions 2, 5, 9 and 10 are untouched, and so is the slot-type
reservation.** Preemption is still strictly-higher-wins (2); the self-scheduled
clamp (5) and the resume path (9) are unchanged; the equal-priority rule (10) is
unchanged. The reservation itself is not an ADR 0035 decision: it is stated in
ADR 0035's Context (a thought at priority ≤ `HighPriorityThreshold` may use
reserved slots) and narrowed in ADR 0050 decision 7, where a preemptor is exempt
from it — neither is widened here. ADR 0035 decision 7 makes a different claim,
that preemption is *cooperative, and stated rather than implied*, and it is
untouched too: re-ranking the pending list cannot change when a parked thought
yields. What this ADR extends is decision 4's tiebreak, and only by inserting one
key — the chain bonus — between urgency and arrival. The order is urgency, then
chain bonus, then arrival, then id, and it is total because id is unique.

**7. Idempotent under concurrent enqueues.** All mutation is under `q.mu`, and
`rebalanceLocked()` is a deterministic pure function of the snapshot, so a
recompute yields an identical map. Concurrent enqueues serialize on the lock
and each recomputes from scratch: there is no incremental delta that can be
lost, and no interleaving that leaves a pending thought unranked.

## Consequences

- A half-done chain keeps its place against a stream of equally-urgent fresh
  work, which is what the chain's invested first stage has earned. It does not
  outrank anything more urgent: the bonus sits *below* urgency.
- The bonus is bounded. It applies only where a live member of the lineage —
  the root itself or a sibling — is already running or paused, and it reorders
  within one urgency only: a fresh peer at the same
  urgency is ordered behind every pending member of that half-done chain (they
  all carry the same, lowest, bonus), not merely behind the one stage already
  running — and a p0 still cuts in front of everything.
- Priority stays what ADR 0035 says it is: a declared, editable, persisted
  value. Nothing a human or a navi wrote is ever rewritten by the scheduler,
  so a rebalance can never be observed as "my priority changed by itself".
- Ordering now depends on chain state, so it can change without any thought's
  own fields changing. A pending thought's position is therefore not a
  function of that thought alone — it moves when a sibling starts, parks or
  finishes. The rank is derived fresh on every sort, so this is consistent
  rather than stale, but it does mean two snapshots of the queue can differ in
  order for a reason a reader must trace to the lineage, not the thought.
- `ranks` is per-queue, in-memory and rebuilt on every sort: no migration, no
  persisted schema change, and a restart recomputes it during recovery.

## Alternatives considered

- **An unexported `Thought.rank` field.** Rejected. `Thought` has `Clone()`
  and a store serializer, so a field on it must be reasoned about on both
  paths and can drift (a clone that drops it, a serializer that starts
  persisting it). Keeping the rank off the struct makes "never persisted,
  never editable" structural rather than a discipline the next reader has to
  uphold.
- **Rewriting stored `Priority` on enqueue.** Rejected, and this is the
  constraint the issue states: it makes priority a scheduler-derived value and
  fights explicitly-set priorities. It would also need a lossless inverse to
  be safe against a later `BumpPriority`, which does not exist.
- **A second comparator beside `sortPending` (a rank-aware `Dequeue`).**
  Rejected: two orderings to keep in agreement, and `Dequeue` already relies on
  the pending slice's order.
- **Calling `rebalanceLocked()` at each of the 16 `sortPending` sites.**
  Rejected: 16 places to keep in step, each a silent omission away from a
  stale rank. One call inside `sortPending` is the single choke point.
- **A larger bonus (promote a chain above its own urgency band).** Rejected:
  that is a priority rewrite wearing a rank's clothes, and it would let a
  half-done p5 jump a fresh p1 — the behaviour ADR 0035 decision 4's
  urgency-first ordering exists to prevent.

## Open questions

1. Should a chain that is half-done *and* parked deliberately (not preempted)
   carry the bonus? Today `paused` counts, so a thought the operator parked
   still promotes its siblings. The alternative — count only `running` — would
   let an operator's park deprioritise the whole chain, which is probably
   wrong but is not settled.
2. Is one step of bonus enough for a long chain, or does a chain with many
   stages behind a running head want to accumulate? A cumulative bonus would
   need a floor to stop starvation of fresh work, which is exactly ADR 0035
   open question 2's neighbourhood.
3. The bonus is invisible in the portal today: a reader sees the order but not
   why. Exposing the rank (or just the chain bonus) on a queue view would make
   the ordering answerable, at the cost of a new observable field.
