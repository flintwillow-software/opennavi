---
status: accepted
date: '2026-12-29'
supersedes: []
amends:
  - ./0059-peer-delivery-envelope-relay-and-presence.md
tags:
  - adr
  - peer
  - p2p
  - datastore
  - outbox
  - delivery
  - persistence
---

# 0065 — The durable peer outbox aggregate

## Context

[ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) settled the
peer envelope, the relay protocol, and presence, and its decision 3 made an
explicit deferral: the outbox ships **in memory** — "a stop discards unsent
mail" — and *the durable outbox is the first follow-up this record owes*. Its
open question 4 named the shape that follow-up must decide: *"the durable
outbox's aggregate shape — a new `peer` aggregate versus extending the
tool-state view."* [ADR 0046](./0046-the-peer-message-envelope-and-delivery.md)
— the record 0059 supersedes — had already proposed the shape durably, and its
decision 7 is the reasoning this record carries forward rather than re-derives:

- Store-and-forward lives in the navi's own outbox, persisted through the
  ordered writer (ADR 0011) so a message survives a restart between enqueue and
  ack.
- It is a **new aggregate** (`peer_outbox`), because the existing ones are
  thoughts, tool state, and memory, and none of them is a queue of outbound
  records.
- The writer's key-coalescing is the wrong shape for it (a keyed write
  *replaces*, `datastore/writer.go`) — an outbox appends and removes — so the
  outbox uses a **per-message key** (`peer_outbox/<id>`) where each write is
  that message's own state, and a removal is its own write, rather than one
  coalescing key for the whole mailbox.
- Retry is bounded and backed off, and gives up at the envelope's `expires_at`
  (hours, not days), which is what makes a stale message safe to drop and the
  outbox bounded.

This record is that follow-up. It settles open question 4 and records the
decision the code in NAVI-760 implements.

**The constraint that shapes the key.** The ordered writer (ADR 0011) coalesces
writes **by key**, and a later write for a key **replaces** the earlier one. A
whole-mailbox key (`peer_outbox/<navi>`) would therefore collapse every distinct
pending message into the last one written — the exact defect ADR 0046 decision 7
names. Per-message keys are not an optimisation here; they are what makes the
aggregate a *queue* rather than a single slot.

## Decision

1. **The durable outbox is a new datastore aggregate, `peer_outbox`.** It joins
   thoughts/transcripts, tool state, and memory as a first-class aggregate
   (`datastore.AggregatePeerOutbox`), and the navi's pending outbound messages
   are persisted through the ordered writer (ADR 0011) so a message survives a
   restart between enqueue and ack. It is reached as a **view** —
   `PeerOutbox` — through the handle (`d.Outbox()`), exactly as `Thoughts`,
   `ToolState`, and `Memory` are, and the handle offers the write helpers the
   peer link uses (`SaveOutboxRecord`/`StageOutboxRecord`/`DeleteOutboxRecord`/
   `StageOutboxSeq`, and the `LoadOutbox`/`LoadOutboxSeqs` reads).

2. **The record is the sealed envelope, verbatim, plus its routing metadata.**
   `PeerOutboxRecord{ID, To, Sealed, Seq, SentAt, ExpiresAt}` — `Sealed` is the
   signed-then-sealed envelope exactly as it went on the wire, because a resend
   must reuse the same bytes, id, and sequence so the receiver's dedupe by id
   (ADR 0059 decision 2) still holds. There is no `From` field: the owning
   sender is the scope parameter, mirroring tool state's per-navi first
   parameter.

3. **The key is per-message; the sequence high-water is per-peer.** A pending
   message is written under `peer_outbox/<id>` — a later write for the same id
   replaces it (a resend reuses the id, so replace is correct), and two distinct
   messages never share a key, so they never coalesce. A sender's effective
   sequence number for a peer is a **high-water mark** under
   `peer_outbox/seq/<peer>`, where replace-semantics is *correct* (the latest
   value wins) and a per-peer file needs no manifest.

4. **The aggregate is REQUIRED on the backend, not optional-by-assertion.** The
   `Backend` interface gains `Outbox() PeerOutbox` as a required method, and the
   contract's aggregate count becomes four. This follows the VectorStore
   precedent's *contrast* (ADR 0040 decisions 6 and 7): a capability discovered
   by a type assertion (`if vs, ok := memory.(datastore.VectorStore); ok`) is a
   fine shape for an *optional* index, but a capability that could **silently**
   be absent is exactly the failure ADR 0046 decision 7 exists to prevent — a
   backend could claim the contract while offering no durable mail, and the
   crash the aggregate was added to survive would silently recur. The cost is
   that every implementor is updated in one change: the in-memory, filesystem,
   and SQLite backends, and the out-of-repo fixture the conformance suite is
   also run against. A backend that cannot persist an outbox does not satisfy
   the contract.

5. **Restart redelivery happens at `Start`, and removal happens on ACK.** On
   start the peer link loads its pending records and its sequence high-water,
   **drops any entry already past its `ExpiresAt`** (removing it from the store
   too, and logging it), and resends the rest on the existing cadence. The
   effective sequence for a peer is `max(persisted mark, highest pending Seq for
   that peer)`, so a mark lost in the writer's unflushed tail is recovered from
   the message itself. An ACK removes the record (ADR 0059 decision 3: "cleared
   on ack, and not before"). The pending write is **synchronous** — the loss of
   that one write loses a message `Send` already returned an id for, and `Send`
   is a tool call, not the run loop — while ack-removal and the sequence mark
   are **async** (a lost removal costs a redelivery the receiver dedupes by id;
   the mark is written at send time and drains long before any ack can arrive).

6. **Expiry is policy in the peer link, not in the store.** The view is
   mechanism only: it stores and returns records with their `ExpiresAt` carried
   through, and it does not interpret it. The peer link decides what is expired
   and drops it (decision 5), because expiry is the sender-set bound of ADR 0059
   decision 2 and ADR 0046 decision 6, and a storage contract three backends
   share should not carry the retry policy.

7. **A navi with no datastore keeps the in-memory outbox.** If no datastore is
   bound, the peer link's handle is unbound, and the link keeps ADR 0059's
   memory-only behaviour — a stop discards unsent mail — logging once at start.
   A peer link with no datastore remains a supported configuration (ADR 0011: a
   navi may run without a datastore); durability is what a bound datastore buys,
   not a precondition for the peer path.

## Consequences

- **A message survives a restart between enqueue and ack.** This is the property
  ADR 0059 decision 3 deferred: an unsent message is no longer lost to a stop,
  and the sender's `Send` no longer returns an id for mail that only memory
  holds.
- **The aggregate count moves from three to four, and the backend contract
  breaks deliberately.** Every in-repo backend and the out-of-repo conformance
  fixture grow an `Outbox()`; a new backend must implement it to satisfy the
  contract. This is the intended cost of decision 4.
- **The outbox is bounded by expiry, not by size.** A message past its
  `ExpiresAt` is dropped and removed rather than retried forever, so an outbox
  against a peer that never returns does not grow without bound.
- **The sequence high-water survives a sender restart.** A sender that restarts
  resumes numbering from its mark (or from its highest pending message), so the
  receiver's per-sender ordering is not reset by a sender restart.
- **A lost pending write is the only loss window**, and it is the writer
  cadence (ADR 0011 decision 6's unflushed tail), the same window transcripts
  carry. The synchronous pending write narrows it to that.
- **The receiver's own state is not durable yet** (see Open questions): the
  sender-side high-water fixes the sender-restart case only.

## Alternatives considered

- **Extending the tool-state aggregate.** Rejected. Tool state is a
  **replacement** aggregate — `ReplaceTodos` replaces the whole per-navi list,
  notes are a keyed map, and the RAM-first layer stages on **one** key
  (`toolstate/<navi>`, `datastore/toolstate_runtime.go`), so an outbox message
  would collapse into the last one written, the ADR 0046 decision 7 defect
  exactly. Tool state also has no place for opaque sealed bytes with a
  per-message expiry, its conformance sub-suite asserts todo/note semantics, and
  hanging mail on it would let a backend claim tool-state support while offering
  no durable mail.
- **A single coalescing key for the whole mailbox.** Rejected: the ordered
  writer replaces by key, so one key keeps one message. Per-message keys are
  what make the aggregate a queue (Decision 3).
- **An optional-by-assertion `Outbox()`, following VectorStore's *shape*.**
  Rejected: an optional capability can be silently absent, and silent absence is
  the failure this aggregate exists to prevent. The VectorStore precedent is
  cited for the contrast, not the shape (Decision 4).
- **Storing expiry interpretation in the store.** Rejected: expiry is the
  sender's retry policy (ADR 0059 decision 2, ADR 0046 decision 6), and policy
  does not belong in a storage contract three backends share. The store carries
  `ExpiresAt`; the link interprets it.
- **Writing the pending record asynchronously, like a transcript.** Rejected:
  `Send` is a tool call that returns an id to a caller, and an unflushed write
  would let that id name a message a crash discards. The one write that must
  survive is synchronous; the removals and the mark need not be.

## Open questions

1. **The receiver's dedupe and order state is still in memory — SETTLED by
   [ADR 0071](./0071-receiver-peer-inbox-durability.md).** `seenIDs`, `order`,
   and `buffer` lived in the receiver's peer link, so a receiver restart reset
   `order[from]` to zero and the next envelope (say seq 8) was buffered as a gap
   and never delivered. The sender-side high-water of Decision 3 fixes the
   *sender*-restart case only; the receiver-side counterpart is the `peer_inbox`
   aggregate ADR 0071 defines — a mark per sender (`peer_inbox/order/<peer>`) and
   a seen-id set (`peer_inbox/seen/<id>`), scoped on the receiving navi. (A
   receiver restart does **not** duplicate a thought: the inbound id is
   deterministic — `peer-<from>-<envelope id>` — so a redelivery collides on the
   queue, which is what lets the seen set be written asynchronously.)
2. **Whether the outbox should be compacted or pruned beyond expiry** — a
   long-lived sender's store holds only unacked messages, which expiry already
   bounds, so whether an explicit compaction is ever wanted is not settled.
3. **Multi-backend routing for the aggregate** (ADR 0011 decision 12's routing seam): the
   outbox is routed like any aggregate, and whether durable mail has a reason to
   live on a different backend than thoughts is not settled.

## Related

- [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) — the peer
  envelope, delivery, and presence; this record implements its decision 3
  deferral and settles its open question 4
- [ADR 0046](./0046-the-peer-message-envelope-and-delivery.md) — the
  superseded record whose decision 7 proposed this aggregate and whose reasoning
  this record carries forward
- [ADR 0011](./0011-persistence-is-a-datastore-component.md)
  — the datastore as an eventual-consistency layer, the ordered writer's
  coalescing-by-key, and the unflushed-tail window
- [ADR 0040](./0040-semantic-search-over-the-archive.md)
  — the optional `VectorStore` capability, cited for the contrast in Decision 4
- `datastore/peeroutbox.go`, `datastore/handle.go`, `navi/peerlink.go` — the
  contract, the handle, and the peer link this record governs
- NAVI-760 — the increment; the durable outbox ADR 0059 decision 3 owed
- [ADR 0071](./0071-receiver-peer-inbox-durability.md) — the receiver-side
  counterpart; it settles this record's open question 1
