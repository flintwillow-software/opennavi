---
status: accepted
date: '2026-12-30'
supersedes: []
amends:
  - ./0065-the-durable-peer-outbox-aggregate.md
tags:
  - adr
  - peer
  - p2p
  - datastore
  - inbox
  - delivery
  - persistence
---

# 0071 — Receiver-side peer inbox durability

## Context

[ADR 0065](./0065-the-durable-peer-outbox-aggregate.md) made the **sender's**
outbox durable and settled its own open question 1 by naming the gap this
record closes: the receiver's dedupe and order state is still in memory.

In `navi/peerlink.go` the receiver holds three pieces of per-sender state in
memory only:

- `seenIDs map[string]bool` — the envelope ids already processed;
- `order map[string]uint64` — the per-sender **last-delivered** sequence;
- `buffer map[string][]*Envelope` — the reorder window, bounded per sender by
  `inboxBuffer` (64).

The ordering rule is [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md)
decision 2: the receiver dedups by envelope id, **orders per sender by sequence
number**, buffers a gap up to a bounded window, and answers a redelivery with a
fresh ack. `accept` computes `expected := l.order[env.From] + 1` and either
delivers (`env.Seq == expected`), buffers (`env.Seq > expected`), or treats it
as an already-delivered duplicate (`env.Seq < expected`).

**The defect.** On a receiver restart, `order[from]` is reset to zero by the
fresh `peerLink`. The next envelope a peer sends — say `seq 8` — is then *ahead*
of `expected == 1`, so it is buffered as a gap and never delivered. Delivery
stalls until the sender's sequence wraps or the receiver is restarted with
matching state. The sender-side high-water persisted by ADR 0065 fixes only the
**sender**-restart case; a receiver restart is not covered.

This is the counterpart ADR 0065's open question 1 owes. The shape is the same
one that aggregate already uses, and the reasoning is carried forward rather
than re-derived: a new aggregate, per-message keys where the writer's
coalescing would collapse distinct entries, and a per-peer key where
replace-semantics is correct.

**Two facts make the design small.** First, the inbound thought id is
deterministic — `peer-<from>-<envelope id>` (`inbound`, ADR 0059 decision 2) —
so a redelivery that slips past dedup **collides on the queue** rather than
spawning a second thought. Persisting the receiver's state therefore cannot
duplicate work; the worst a lost write costs is a redelivery that collides.
Second, a per-sender sequence is monotone, so the high-water mark already
implies "everything at or below it was delivered" — which is what lets the seen
set be pruned and stay bounded.

## Decision

1. **The receiver's state is a new datastore aggregate, `peer_inbox`.** It
   joins thoughts/transcripts, tool state, memory, and the peer outbox as a
   first-class aggregate (`datastore.AggregatePeerInbox`), reached as a **view**
   — `PeerInbox` — through the handle (`d.Inbox()`), exactly as `PeerOutbox` is.
   The contract's aggregate count moves from four to five. It mirrors the
   outbox's decision 4: the capability is **required on the backend**, not
   optional-by-assertion, because a backend that could silently offer no durable
   inbox would let exactly this restart defect recur.

2. **The key space is two shapes, for the two kinds of state.**
   - `peer_inbox/order/<peer>` — the per-sender **ordering high-water**: the
     highest sequence number delivered from that peer. Replace-semantics is
     *correct* here (a high-water mark is latest-wins), and one key per peer
     needs no manifest. This mirrors `peer_outbox/seq/<peer>`.
   - `peer_inbox/seen/<id>` — one key per **seen envelope id**. This is the
     per-message shape the outbox uses for a message (`peer_outbox/<id>`): the
     ordered writer coalesces **by key and replaces**, so a single whole-set key
     would collapse distinct ids into the last one written. Per-id keys are what
     keep the seen set a *set*.

3. **The interface scopes every method on the OWNING RECEIVER**, exactly as
   `PeerOutbox` scopes on the owning sender. `owner` (the receiving navi's ref)
   is the first parameter of every method, so two receivers sharing one backend
   never see each other's inbox state.

   ```go
   // SeenID is one envelope id the receiver has processed.
   type SeenID struct {
       ID   string         // the envelope id, key peer_inbox/seen/<id>
       From principal.Ref  // the sender the id belongs to
       Seq  uint64         // the sender's sequence for it
   }

   type PeerInbox interface {
       // SaveSeen records one processed envelope id (idempotent: a re-save
       // of the same id replaces, which is what at-least-once redelivery
       // needs). Key: peer_inbox/seen/<id>.
       SaveSeen(owner principal.Ref, rec SeenID) error
       // RemoveSeen deletes one seen id; an unknown id returns
       // ErrInboxNotFound (wrapped), never a silent success.
       RemoveSeen(owner principal.Ref, id string) error
       // LoadSeen returns the receiver's seen ids. An empty set is an empty
       // slice and no error.
       LoadSeen(owner principal.Ref) ([]SeenID, error)
       // SaveOrderHighWater records the highest sequence delivered from a
       // peer, under key peer_inbox/order/<peer>. Replace-semantics is
       // CORRECT: a high-water mark is latest-wins.
       SaveOrderHighWater(owner principal.Ref, peer principal.Ref, seq uint64) error
       // LoadOrderHighWater returns the receiver's per-sender high-water
       // marks, keyed by the peer's reference string.
       LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error)
   }
   ```

   The handle offers the write helpers the peer link uses, mirroring the outbox
   ones: `SaveInboxSeen`/`StageInboxSeen`/`DeleteInboxSeen`/`StageInboxOrder`
   and the reads `LoadInboxSeen`/`LoadInboxOrder`. As with the outbox, the
   per-message seen write is staged (a lost write costs a redelivery that
   collides on the deterministic id), while the **high-water is written
   synchronously at delivery** (below).

4. **The seen set is pruned to what the high-water does not already cover.**
   A per-sender sequence is monotone, so any redelivery with `seq <= mark`
   lands in `accept`'s "already-delivered sequence" arm and is acked without
   delivery — the mark alone catches it. The persisted seen set therefore need
   only hold ids **above** the sender's high-water (the out-of-order envelopes
   currently buffered). On load, seen entries at or below their sender's mark
   are dropped (and removed from the store). This is what keeps the seen set
   bounded: it is the reorder window, not the whole conversation.

5. **Restart resumes ordering, it does not reset it.** At `Start`, alongside
   `loadOutbox`, the link loads the receiver state before the receive path can
   see an envelope:
   - `order[from]` is restored from the persisted high-water, so a peer's next
     envelope resumes at `mark + 1` instead of buffering as a gap;
   - the seen set is restored, so a redelivery **collides** on the deterministic
     inbound id rather than duplicating a thought.

   The peer link's in-memory maps remain the hot path; the aggregate is the
   restart seam, written on delivery and read once at start.

6. **The persisted high-water is a floor, never a claim — the no-silent-skip
   rule.** The mark must only ever be **advanced to a sequence that was actually
   delivered**. It is written when `accept`/`drainBuffer` hands an envelope to
   `inbound`, and never speculatively, so a genuinely missing sequence (a real
   gap) is never recorded as delivered: after a restart it still sits ahead of
   `mark + 1` and buffers exactly as it would have before the crash. The
   consequence is stated plainly: **a persisted high-water makes restart resume
   ordering; it does not make a missing sequence skippable.** A crash between
   delivery and the mark write costs at most a redelivery, which the
   deterministic inbound id absorbs. The bounded buffer is unchanged: an
   envelope ahead of a gap still occupies `inboxBuffer` and is dropped on
   overflow; the gap, being un-delivered, is still un-marked, so nothing is
   silently lost to the mark.

7. **A navi with no datastore keeps the in-memory receiver.** If no datastore is
   bound, the handle is unbound and the link keeps ADR 0059's memory-only
   behaviour — a restart resets ordering — logging once at start, exactly as
   ADR 0065 decision 7 keeps the memory-only outbox. Durability is what a bound
   datastore buys, not a precondition for the peer path (ADR 0011).

## Consequences

- **A receiver restart resumes ordering.** The defect this record exists to fix
  is gone: after a restart the next envelope from a peer is delivered, not
  buffered as a permanent gap.
- **The aggregate count moves from four to five, and the backend contract
  breaks deliberately.** Every in-repo backend (inmem, fs, sqlite) and the
  out-of-repo conformance fixture grow an `Inbox()`; a new backend must
  implement it to satisfy the contract. This is the intended cost of decision 1,
  and it is the same cost ADR 0065 decision 4 accepted.
- **A receiver restart does not duplicate a thought.** The deterministic inbound
  id (`peer-<from>-<envelope id>`) is the reason the seen set may be written
  asynchronously and why a lost write is safe.
- **The seen set is bounded by the reorder window**, not by the conversation
  length, because it is pruned against the per-sender high-water (decision 4).
- **The receiver's state survives a restart but not an unbound datastore.** A
  navi with no datastore still loses ordering on restart (decision 7).
- **The reorder window is still memory-resident while running.** Only the
  delivered high-water and the seen ids are persisted; the *buffered* envelopes
  themselves (a gap not yet filled) are not, so a restart drops an unfilled
  buffer. This is deliberate and is an open question below.

## Alternatives considered

- **Extending the `peer_outbox` aggregate with receiver state.** Rejected: the
  outbox is scoped on the *sender* and its record is the outbound sealed
  envelope; the inbox is scoped on the *receiver* and its state is a mark plus a
  set of ids. Folding them would put two scopes on one view and let a backend
  claim outbox support while offering no durable inbox — the silent-absence
  failure ADR 0065 decision 4 names.
- **One coalescing key for the whole seen set** (`peer_inbox/seen/<owner>`).
  Rejected for the same reason the outbox rejects a whole-mailbox key: the
  ordered writer replaces by key, so one key keeps one id and every earlier id
  is lost. Per-id keys are what make it a set (decision 2).
- **A single `peer_inbox/order/<peer>` key only, with no seen set.** Rejected:
  the mark catches a redelivery at or below it, but not an out-of-order
  envelope currently buffered, and not a duplicate whose sequence is above the
  mark. The seen set is what makes dedup survive the buffer.
- **Persisting the buffered envelopes themselves.** Rejected for this
  increment: it would make the inbox carry the envelope body (the sealed bytes)
  rather than just ids, growing the change past review and duplicating the
  outbox's verbatim-bytes reasoning for a case the sender's retry already
  covers — an unfilled gap is re-sent by the sender. Left as an open question.
- **Advancing the high-water optimistically when an envelope is *buffered*.**
  Rejected: it would make a genuine gap silently skippable, the exact defect
  decision 6 forbids. The mark is a floor written only at delivery.

## Open questions

1. **Whether the unfilled reorder buffer should be durable too.** A restart
   drops a gap's buffered envelopes; the sender's retry re-sends them, so they
   are recovered from the wire rather than the store. Whether that recovery
   latency ever justifies persisting the sealed envelopes themselves is not
   settled.
2. **Compaction of the seen set beyond the high-water prune.** Decision 4 keeps
   the set bounded to the reorder window; whether a long-lived receiver wants an
   explicit compaction pass (or a cap on per-peer seen ids) is not settled.
3. **Whether inbox state should be routable to a different backend than the
   outbox** (ADR 0011 decision 12's routing seam) — as with ADR 0065 open
   question 3, not settled.

## Related

- [ADR 0065](./0065-the-durable-peer-outbox-aggregate.md) — the durable peer
  outbox; this record closes its open question 1 and mirrors its shape
- [ADR 0059](./0059-peer-delivery-envelope-relay-and-presence.md) — the peer
  envelope, delivery, and presence; decision 2 is the ordering rule this makes
  durable
- [ADR 0046](./0046-the-peer-message-envelope-and-delivery.md) — the superseded
  record whose decision 7 proposed the outbox aggregate
- [ADR 0011](./0011-persistence-is-a-datastore-component.md) — the datastore as
  an eventual-consistency layer and the ordered writer's coalescing-by-key
- `datastore/peeroutbox.go`, `datastore/handle.go`, `navi/peerlink.go` — the
  contract, the handle, and the peer link this record governs
- NAVI-948 — the increment; ADR 0065 open question 1's follow-up
