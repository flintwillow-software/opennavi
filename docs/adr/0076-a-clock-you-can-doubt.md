---
status: proposed
date: '2026-12-31'
supersedes: []
tags:
  - adr
  - thought
  - clock
  - durability
---

# 0076 — A clock you can doubt: make the backward half loud, name the forward half honestly

## Context

The navi trusts the host's wall clock for **durable time state**. `Thought.DeferUntil`
is persisted with the thought (it is real state, not an in-memory timer — crash
recovery preserves it, `thought/thought.go`) and the queue gates claimability on
it against the local clock: `Dequeue` skips a thought with `if !t.Due(now) { continue }`,
where `Due` is `!DeferUntil.After(now)` (`thought/thought.go:538`). The defer wake
timer is armed from the same local `time.Now()` (`rearmDeferWakeLocked`,
`thought/queue.go:2149`), and every persisted timestamp compared against `now`
(`UpdatedAt`, `CreatedAt`, a credential's signed-at window, a memory
`expires_at` when it becomes a reader) shares the exposure.

The failure is **asymmetric in both direction and detectability**:

- **Clock behind** — every persisted `DeferUntil` looks far-future, so the queue
  skips the thought on every sweep. No error and no log: `Due` is a boolean gate.
  The work **stalls silently and indefinitely**; it recovers when the clock is
  corrected.
- **Clock ahead** — `Due` returns true early, so a deferred thought **fires
  prematurely**. For a scheduled action that is worse than a stall: the work has
  already run, and fixing the clock afterwards cannot un-run it.
- **Detectability is asymmetric too.** The backward half is locally detectable:
  `now` earlier than the process build time, or earlier than the newest persisted
  timestamp seen during recovery, is implausible (a timestamp written in the
  future of the process that wrote it cannot precede it). The forward half is
  **not**: a long power-off legitimately produces a large forward gap, so "now
  is far ahead of the newest persisted timestamp" is indistinguishable from "the
  device was off for a month". No local comparison generalises to it.

An RTC does not make the clock accurate — it makes the error **bounded**. Without
one the error is unbounded in both directions; with one it is bounded by drift,
which is tolerable at deferral timescales (human hours/days) though not at the
±5 minute signed-request window (NAVI-402), which is why the portal path still
wants periodic sync while the peer path is better served by challenge-response.

The loud cases are already fine — a credential outside its validity window is
refused (401). Memory `expires_at` is carried rather than interpreted today
(NAVI-363), so it is not yet a reader. NAVI-414 asks for a decision on the
deferral case: what to check at startup, what to do when the clock is implausible,
what is honest to do about the forward half, and whether a stalled deferral can be
surfaced.

## Decision

**D1 — A startup sanity check for the BACKWARD half only, and it is loud.**
At assembly (after recovery has loaded the persisted thoughts), the navi compares
`now := clock()` against two floors: the process build time, and the newest
persisted timestamp it saw in recovery (`UpdatedAt`, `CreatedAt`, `DeferUntil`).
If `now` is before either, it logs — at WARN, naming the clock as implausible, the
floor it is before, and that deferred work will not run until the clock is
corrected — and records the fact on the navi's health view. This check does
**not** cover the forward half and must not be described as covering it
(D3). The comparison is a plain `now.Before(floor)`; the floors are read-only
values from recovery, and the check has no side effect on the queue state.

**D2 — An implausible backwards clock is a DEGRADED SERVE, not a refusal.** The
navi still starts, still serves, and still runs due (non-deferred) work: refusing
to serve would turn a wrong clock into a total outage, and a person can fix the
clock and the navi keeps its state. What the navi does NOT do is pretend
deferred work is live: the loud WARN (D1) says the deferral config is stalled,
and each past-due-but-unclaimable deferral is visible where the operator looks
(D4). A navi is not the supervisor of the host clock: it reports, it does not
refuse to boot.

**D3 — The forward half is NOT locally detectable, and the decision is a
deployment one, not a queue rule.** `now` far ahead of the newest persisted
timestamp is a normal long power-off, so the queue must not invent a heuristic
that pauses deferred work on a forward jump — that would stall every deferral
after every off period and trade a rare premature fire for a common stall. The
honest answer is a trustworthy clock: an RTC plus a sync service on the host
(an operator/deployment concern, not the SDK's), and — for the actions that CAN
be deferred — making premature execution less harmful at the action's own layer
(a scheduled action that is cheap to re-run or idempotent). The queue does not
pretend to bound a forward error it cannot see.

**D4 — A past-due-but-unclaimable deferral is surfaced, not hidden.** The thought
object surface already exposes `defer_until`; when the clock is implausible
backwards (D1) the health view says so, and a pending thought whose `DeferUntil`
is in the past but which is not claimable because the queue's `now` is behind the
clock floor is reported as such (a derived diagnostic, never a new lifecycle
status). An operator reading the object surface sees a deferred thought that
"should have run" rather than one that silently is not claimable.

**D5 — One clock seam, and the check is testable.** The startup check reads the
same clock seam the policy TTL uses (`navi/policyClock`, `navi/navi.go:266`) so a
test can make `now` earlier than either floor and assert the WARN and the health
record without sleeping or touching the host clock. The check lives in the navi's
startup/assembly path (where policy and the queue are assembled), not in the
queue's `Due` gate: `Due` stays a pure boolean over `(DeferUntil, now)` and does
not gain a clock-plausibility opinion.

## Consequences

- One silent stall (clock behind → every deferred thought skipped forever) becomes
  one loud WARN naming the cause and the consequence. That is the whole of the
  gain for the backward half; it is real, and it is deliberately not claimed to
  cover the forward half.
- A wrong backward clock no longer hides: the health view and the object surface
  point at it (D1, D4). An operator corrects the clock and deferred work resumes
  from persisted state — no migration, no data loss.
- A forward clock error is explicitly out of the SDK's reach (D3): the doc says so
  rather than shipping a heuristic that would stall work after every power-off.
  The mitigation is deployment (RTC + sync) and action-level idempotence, which
  are other repos' concerns.
- `Due` stays a pure function; the plausibility check is a startup diagnostic with
  no effect on claimability. Nothing about the queue's scheduling rules changes.
- The check is testable through the existing clock seam; no test sleeps or touches
  the host clock.

## Alternatives considered

- **Refuse to serve when the clock is implausible backwards** — rejected (D2): a
  wrong clock would become a total outage, and a person can fix the clock without
  restarting into a dead navi.
- **A forward-gap heuristic** (pause deferred work when `now` is far ahead of the
  newest persisted timestamp) — rejected (D3): a long power-off is the common
  case, and the heuristic would stall every deferral after every off period. A
  rare premature fire is traded for a common stall.
- **Comparing against a monotonic or boot-time clock instead of wall time** — not
  a fix: `DeferUntil` is a wall-clock timestamp persisted across restarts, and a
  monotonic clock does not survive a reboot; the two are not comparable across
  the state the deferral is designed to survive.
- **A per-thought "ran early" marker stamped by the runner** — observable after
  the fact but does not prevent the premature run (it cannot un-run it), and it
  adds a field to the thought for a signal a one-line WARN plus an RTC gives
  earlier.
- **A new queue lifecycle status for "unclaimable due to clock"** — rejected (D4):
  the condition is derived from the clock diagnostic, not a property of the
  thought; a derived diagnostic on the surface is the honest shape.

## Open questions

- When a memory `expires_at` becomes a reader (NAVI-363), does it join the same
  backward-half startup check, or get its own?
- Is there an operator-facing knife for "the clock was implausible; re-arm the
  deferred set now"? Out of scope here; the state already resumes on clock
  correction.
