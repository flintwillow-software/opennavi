---
status: proposed
date: '2026-12-22'
supersedes: []
amends:
  - ./0023-connector-inbound-subscriptions-and-transport.md
tags:
  - adr
  - connector
  - huly
  - inbound
  - idempotency
---

# 0055 — Self-writes are not inbound events

## Context

[ADR 0023](./0023-connector-inbound-subscriptions-and-transport.md) fixed the shape of
inbound subscriptions: a connector polls or receives provider events, and each event
becomes a thought. Its decision 5, *Idempotency is explicit and persisted*, requires
that a redelivered event must not spawn a second thought, and the connector dedupes on
the provider's event identity with a persisted seen-set.

The Huly connector's inbound subscription watches issue status. The navi also *writes*
Huly status through its own egress tools: `issueUpdate` in `connector/huly/issue_tools.go`
moves an issue to `In Progress`, `Ready for Review`, and so on. The next poll then observes
that change and reports it as a fresh `issue_status_changed` event, so the navi is handed a
notification about its own action and enqueues a thought for it.

Decision 5 cannot catch this. The event is not a provider redelivery of an event we have
already seen: the change is real, and the provider's event identity for it is new. What the
navi is seeing is its own write coming back around, not the provider re-sending someone
else's.

## Decision

The navi's own status write is not a provider event at all, and it is recorded as such
rather than deduped after the fact.

1. When an egress tool moves an issue's status, the connector records a self-write job
   (`recordSelfStatus`) for that exact issue and status.
2. The next poll matches an observed change against the recorded job by transition
   (`status_before` -> the status written) instead of appending an `issue_status_changed`
   event for it, and only while the record is fresh (`0 <= age < window`, the window
   `max(2*pollInterval, 5m)`).
3. A record explains one transition and is spent on it: the first observed change that does
   not match the recorded transition invalidates the record, so a stale record does not
   swallow a change someone else made — when the invalidation succeeds; a failed DELETE is
   the residual (a surviving record can still suppress a later change inside its window).
   A poll that observes no change at all also invalidates a record whose recorded
   destination is not the status just observed; that invalidation matches `issue_id` and
   `status <>` the observed status rather than the whole recorded row, so a record
   concurrently rewritten by a later self-write to a different destination is dropped and
   its echo is emitted once more (a duplicate thought) rather than suppressed. The
   mismatch delete in the consume path is column-scoped — it matches the columns the record
   was read by — so a row concurrently rewritten by a later self-write is left alone rather
   than clobbered; a delete error at either site is surfaced and the caller warns and emits
   the change anyway (a change wrongly emitted is a duplicate thought, a change wrongly
   dropped is a lost event); a stored timestamp that cannot be parsed is deleted by
   `issue_id` alone, and the change is emitted; and no row at all is not an error. A no-op
   status write records nothing.
4. The record is persisted in the `huly_self_status_written` table, created in
   `newSeenStore` beside `huly_seen_events`, `huly_poll_watermark` and `huly_issue_status` —
   but only when a state store is wired (`WithStateStore`, the same condition ADR 0023
   decision 5's seen-set has). With none, records live in memory only, a restart may replay
   the echo, and the connector warns that inbound dedupe and the poll watermark are in-memory
   only. The inbound half is itself wired only when a subscription declares one
   (`len(c.cfg.Subscriptions) > 0`, `connector/huly/huly.go:161`), so an egress-only connector
   records nothing at all and creates no state tables (pinned by the egress-only test near
   `connector/huly/inbound_test.go:1854`).
5. The connector builds the store and wires the client (`selfStatus`, `selfWindow`, `now`,
   `warn`) in `wireInbound`, and publishes that client with `c.live.Set(client)` in
   `startWired` (`connector/huly/huly.go:158-169`, the call at `:168`), which `Start` (`:131`)
   invokes at `:138`, so the egress tools and the poll goroutine share one instance and the
   published client is never mutated; a wiring error returns before publish and leaves no live
   client with a nil self status.
6. A status-only update that names the issue's current status is refused rather than posted:
   the transaction would change nothing, so the tool returns `huly: nothing to update ...` and
   no self-write record is written, because there is no transition to record — decision 3's
   "a no-op status write records nothing" therefore covers the refused call too.

This **amends ADR 0023 decision 5**. Decision 5's rule stands for provider redelivery; it
is extended here with the case decision 5 does not cover, the navi's own action observed by
itself, which no event-identity dedupe can see.

## Consequences

- The navi's own status write no longer produces a thought. The `Ready for Review` write
  that a delivery stage makes stops arriving back on the queue as work.
- The connector gains one small table and a bounded time window. The suppression is bounded
  in time and specific to the transition it recorded, but it is not a full guarantee:
  ADR 0023 decision 5's permanent `status:<issue>:<status>` event identity still gates a
  return to a status the connector has already emitted.
- A status flip and flip-back inside the window is delivered at most once for the matching
  transition, and any non-matching observation in between invalidates the record. A no-change observation is indistinguishable from a read that lagged the navi's own write; under this rule a lagged read costs one extra echo thought (the safe direction) while a reverted round trip no longer suppresses a later human change. The
  invalidation by observed status is scoped to `issue_id` and `status <>` the observed
  status rather than to the whole recorded row, so a row concurrently rewritten by a later
  self-write to a different destination is dropped and its echo emitted once more; the
  mismatch delete in the consume path is column-scoped and leaves such a row alone. A
  delete error is surfaced with the change emitted anyway. That surfacing is a residual, not
  a repair: a delete that keeps failing leaves the record in place, and a surviving record can
  still match a later HUMAN move to its recorded destination inside the window and suppress
  that thought — the lost-event direction, not the safe one. That failure case is separate
  from the design: for the same transition the record was written for, suppression is
  intended — the navi acted, and it does not need to hear about its own action twice.
- The window is derived from the poll interval (`max(2*pollInterval, 5m)`), so a slow poll
  does not leave the echo outside the window it is meant to cover.

## Alternatives considered

1. **Suppress any status change for N minutes after our own write.** Rejected: it also
   suppresses a genuine change made by someone else in that window, which is exactly the
   event the subscription exists to deliver.
2. **Hold the poll baseline without advancing it past our write.** Rejected: the echo then
   reappears on every subsequent poll, so the suppression never terminates.
3. **A prompt-level instruction not to act on the navi's own status writes.** Rejected: the
   same class of problem as asking the model to choose its own audience — the suppression
   belongs in the connector, where the write is known, not in the model's judgement.
4. **Keep the self-write set in RAM only.** Rejected: a restart replays the echo, which is
   precisely the reason ADR 0023 decision 5 persists its seen-set. (RAM-only is nevertheless
   what an unwired connector still gets: the store persists only when `WithStateStore` wires
   one.)

## Open questions

1. The window assumes one writer. If two navis or two connector instances write the same
   issue, the window is shared state between them; whether that should be a per-instance
   or per-issue window is not settled.
2. The window is currently derived from the poll interval. Should it be configurable, and
   if so, per connector or per subscription?

## Related

- [ADR 0023 — Connector inbound subscriptions and transport](./0023-connector-inbound-subscriptions-and-transport.md)
  (decision 5, amended here).
- NAVI-692 — the defect this records.
- NAVI-382 — duplicate-check suppression, the same class of problem named by ADR 0023
  decision 5.
