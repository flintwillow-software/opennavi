---
status: proposed
date: '2026-12-22'
supersedes: []
tags:
  - adr
  - connector
  - huly
  - inbound
  - cold-start
  - statuses
---

# 0056 — Inbound cold start and the terminal-status prefilter

## Context

The Huly connector decides what is an inbound event by diffing the polled issue
against a seen-set that holds statuses, not events. A status the connector has
not recorded is a first sighting; a status that differs from the recorded one is
a transition. That works while the seen-set is warm, and it fails exactly when it
is not: on a cold start — a fresh state store, or a replaced one — every assigned
issue is a status the connector has never recorded, so every assigned issue is
enqueued as an assignment thought. That includes issues that are already finished
work. Starting a navi against an empty database replayed one assignment thought
per assigned issue, all of them, on the first poll.

Two further defects lived in the same code path. First, the cold-start gate was
inferred from emptiness — `len(statuses) == 0` in memory, or a
`SELECT 1 FROM huly_issue_status LIMIT 1` that returned `sql.ErrNoRows` against
the persisted store — and that inference does not hold: `huly_issue_status` is
keyed by issue, and it is written by the navi's own egress tools as well as by
the inbound path, so an empty table says nothing about whether this subscription
has ever been seen. Second, an issue that is not work at all — one already Done
or Canceled — was enqueued like any other, because the prefilter did not exist.

This ADR records the shape of the fix. It changes no decision of
[ADR 0023](./0023-connector-inbound-subscriptions-and-transport.md): the
connector still polls subscriptions and still dedupes events; what changes is
where the baseline comes from and which statuses count as work.

## Decision

1. **The cold start is decided by an explicit, per-subscription marker, not by an
   empty table.** Each subscription has a persisted marker — read through
   `baselineSeeded` and written through `recordBaselineSeeded` in
   `connector/huly/inbound.go` — that records whether this subscription has
   already had a baseline. The emptiness inference (`statusBaselineEmpty`, the
   `len(statuses) == 0` test, the `SELECT 1 FROM huly_issue_status LIMIT 1`
   probe) is deleted. The table it consulted is keyed by issue, not by
   subscription, and the navi's own egress tools write rows into it, so a
   non-empty table did not mean a warm connector and an empty one did not mean a
   cold connector.

2. **A marker read that fails for any reason other than `sql.ErrNoRows` warns and
   treats the subscription as unseeded.** A missing row is the ordinary
   unseeded case. Any other error is a store fault, and the connector cannot
   tell a cold start from a broken read; it takes the unseeded branch, records
   the baseline, and emits nothing for that poll. This is the **duplicate over
   lost** direction, but the reader should be clear about which error costs
   what: treating a broken read as unseeded can *absorb* transitions that
   happened before the read (a cold start emits nothing), so on that poll the
   cost is a suppressed change, not merely an extra duplicate. The alternative —
   treat the fault as *seeded* — replays the whole assigned set as first
   sightings (duplicates, recoverable). The choice follows [ADR 0023](./0023-connector-inbound-subscriptions-and-transport.md)'s
   idempotency stance — a duplicate inbound thought is recoverable, a lost one
   is not — but it is a judgment that an occasional suppressed transition after
   a store fault is preferable to a replay storm. It is a residual, stated
   rather than hidden: a broken marker read can swallow transitions, and the
   warning in the log is the only trace.

3. **A terminal status is never enqueued as work, and the rule matches
   case-insensitively on the last `:`-separated segment.** `noOpStatus` returns
   true when the last segment of the status id is `Done`, `Canceled`, or
   `Cancelled` under a case-insensitive comparison. The last segment is the
   right place to match because the polled issue document exposes only the
   status id while the category lives on separate issue-status documents: the
   measured vocabulary is `task:statusCategory:UnStarted`, `:Active`,
   `:Completed`, `:Canceled` — one `l` in the category id, two in the status name
   `Cancelled` — so matching the category would require a second document read
   per issue, and matching the bare suffix across both spellings is both cheaper
   and closer to what the poll actually exposes. When the status is terminal
   neither the assignment nor the status change is enqueued; the status itself
   is still recorded, so a later reopen reads as a transition rather than as a
   first sighting that would be replayed.

4. **The seed decision is taken once, before the issue loop.** Evaluated per
   issue the first issue would record the baseline and issues 2..N would still
   emit against a table they had just been seeded into; the decision has to be
   made once for the poll, ahead of the loop that consumes it.

5. **A pending self-write that does not explain the polled transition still
   emits.** The no-op branch suppresses a status change only when the navi's own
   write accounts for it, and that means BOTH endpoints match: the record's
   `from` must be the polled baseline *and* its `to` must be the status observed
   now. `pendingSelfWrite` is read *before* `consumeSelfTransition`, and that
   order is load-bearing: consuming invalidates the row, so a read afterwards
   could not compare the endpoints. When the record's `from` differs from the
   polled baseline, or its `to` differs from the observed status, the record
   cannot be the cause of the transition — the navi wrote somewhere else, or a
   human moved the issue — so the branch emits the change instead of swallowing
   it. The branch still consumes best-effort and suppresses the change when the
   record *does* explain the poll, which is the
   [ADR 0055](./0055-self-writes-are-not-inbound-events.md) suppression,
   unchanged.

## Consequences

- A cold start records a baseline and enqueues nothing, so a navi started
  against an empty or replaced store no longer emits one assignment thought per
  assigned issue, and a later move on any of those issues reads as a transition.
- The baseline's state is visible: it is a row per subscription, not an
  inference from the size of an unrelated table, so "why did this poll seed"
  and "why did this poll emit" are both answerable from the store.
- An issue that arrives already Done or Canceled produces no work, but its
  status is recorded, so the reopen path is unaffected.
- A subscription rename resets the marker, because the marker is keyed by the
  subscription name; the first poll under the new name seeds afresh.
- Two polls are still needed to see a human's move on an already-terminal issue,
  exactly as before: the first records the status it finds, the second reports
  the difference.

## Alternatives considered

1. **Keep the emptiness inference.** Rejected: `huly_issue_status` is keyed by
   issue and written by the navi's own egress tools, so an empty table does not
   establish a cold start and a non-empty one does not establish a warm one. The
   inference was wrong in both directions.
2. **Gate on "no rows in `huly_issue_status`".** Rejected: the same defect as
   (1) with a different query — the question is per subscription, and the table
   has no subscription key to ask it with.
3. **Suppress the whole first poll by subscription timestamp.** Rejected: a
   timestamp cannot distinguish a cold start from a quiet subscription, so a
   real move made before the connector ever polled would be silently skipped;
   the marker records the fact instead of inferring it from timing.

## Open questions

1. None blocking. The residual is a subscription rename, which reseeds; that is
   the correct behaviour under the new name but it is worth knowing when a
   rename is planned.
2. Whether the terminal set belongs in configuration rather than in code is not
   settled; nothing in this change needs an answer to it.

## Related

- [ADR 0023 — Connector inbound subscriptions and transport](./0023-connector-inbound-subscriptions-and-transport.md)
- NAVI-711 — the defect this records.
