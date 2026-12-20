---
status: proposed
date: '2026-12-16'
supersedes: []
tags:
  - adr
  - thought
  - queue
  - concurrency
  - portal
---

# 0050 — Foreground thoughts: a conversation is a foreground thought with an awaiting_input state

## Context

A conversation with a navi has no primitive today. The thought model is a
**discrete task with a terminal lifecycle**: `thought/thought.go` defines six
statuses — `pending`, `running`, `paused`, `complete`, `failed`, `cancelled`
— and `validTransitions` is a one-way state machine. Every door into the navi
— a connector event, a cron tick, a webhook, the TUI's enqueue — creates a
thought, the pool claims it, and it runs to a terminal state. A user message
either becomes a **new thought** (losing thread continuity, because the
preceding thought is finished and its context is not carried) or **steers** a
running one (`Queue.RouteMessage`, `thought/routing.go`, which injects into the
agent's turn boundary via the steering router). Only the second preserves a
thread, and only while something is running — a chat session is continuous and
session-shaped, so between turns there is nothing to steer.

The pieces a conversational thought needs already exist, in a different shape:

- **A foreground lane exists.** `Thought.Foreground bool`
  (`thought/thought.go`) tags interactive work; the TUI already sets it on
  every enqueue (`portal/tui/tui.go`, `Enqueue` sets `Foreground: true`), and
  `cmd/navi/reference.go`'s `queueConfig` sets `ForegroundSlots = 1` for a
  foreground run. `thought.Config.ForegroundSlots` reserves the last N slots;
  `findSlotFor` (`thought/queue.go`) gives a foreground thought its reserved
  slot first and lets it spill into normal capacity, while a non-foreground
  thought can never claim a foreground slot. Reserved capacity is reserved
  *first*, not exclusive.
- **The config surface is incomplete.** `internal/config/runtime.go`'s
  `ThoughtQueueConfig` carries `max_concurrent`, `priority_slots`, and
  `slot_exhaustion` — but no `foreground_slots`, and `navi/runtime.go`'s
  `applyQueueConfig` rebuilds the queue from only those fields (and returns
  early unless one of them is set). A deployment cannot tune the interactive
  slot.
- **`paused` is the wrong shape for "waiting for your reply".** A parked
  thought is a `paused` thought with a `ParkReason`: `ParkPreempted` is
  auto-resumed when its preemptor reaches a terminal state (ADR 0035 decision
  7), `ParkDeliberate` is never auto-resumed (ADR 0035 decision 8).
  `park()` (`thought/queue.go`) requires the thought to be in `q.running`,
  transitions it to `paused`, frees its slot with `q.freeSlot(id)`, appends it
  to `q.paused`, and synchronously writes the checkpoint. A renderer cannot
  tell a shelved thought from a conversation waiting for the user without
  inspecting the reason, and the queue's auto-resume rule must not resurrect a
  conversation that has nothing to run until the user speaks.
- **Preemption refuses to touch a foreground slot for a non-foreground
  preemptor.** `preemptCandidate` (`thought/queue.go`) skips any running
  victim whose slot is `slot.Foreground` when the preemptor is not
  `Foreground`, with the comment "would free a slot the preemptor can never
  claim" — because `findSlotFor` would then refuse the freed slot to the
  preemptor. Every other rule of ADR 0035 stands: strictly-higher priority
  only, equal never preempts, p0 cancels and p1+ steers, and a preempted
  victim is resumed when its preemptor reaches a terminal state.
- **Routing has no dormant state to wake.** `RouteMessage` handles
  `pending` (append to `Context`), `running` (steering bridge at the turn
  boundary — no `Context` append), `paused` (resume with the message
  attached), and rejects `failed`/terminal. Every attempt emits
  `EventMessageRouted` with its delivery path.
- **A run always ends in a terminal or parked state.** `thought/worker.go`:
  when the runner's `Run` returns nil and the thought was not steered, the
  worker calls `Queue.Complete`; a cancelled run parks with a handoff floor; a
  steer parks. There is no "turn finished, but the thought is not done" step
  for the worker to take.
- **Recovery and reconcile know only the six statuses.** `recover()` maps
  `running`/`paused` to `pending`; `reconcileOnce` (`thought/reconcile.go`)
  adopts `pending`, `paused`, `failed`, and terminal rows, and its `default`
  branch treats anything else as a crash-artifact `running` row and pushes it
  to `pending`. A new status that is not handled explicitly would be silently
  resurrected as claimable work.
- **Completion is the pipeline event.** `Queue.Complete` transitions to
  `complete`, frees the slot, appends to `q.terminal`, marks dirty, and emits
  `EventCompleted`. In `navi/navi.go`, `EventCompleted` is what drives the
  closing check (ADR 0016 planclose), memory cleanup (ADR 0039), and the
  object-surface observations; attribution is recorded on the thought record
  (ADR 0027). `cancelled` is terminal but does not run that pipeline.

The decision is needed because a conversation must be one durable thought
that cycles through its lifecycle — message, answer, wait, message — without
inventing a second scheduling domain or a chat concurrency knob beside
`ForegroundSlots`. This ADR records that design; the individual mechanisms
are sized so they can be implemented from this record.

## Decision

1. **The foreground lane is the interactive lane; no new slot class and no new
   concurrency knob.** A conversation is a `Foreground` thought — the same
   class the TUI already tags (`portal/tui/tui.go` sets `Foreground: true` on
   enqueue). It competes for capacity and preemption under the same priority
   rules as every other thought.

2. **A conversation is a foreground thought whose lifecycle includes
   `awaiting_input`.** One new status, `ThoughtAwaitingInput` (`"awaiting_input"`),
   joins `ThoughtStatus` and the transition matrix:

   - `running → awaiting_input` — the turn finished and the conversation has
     nothing to do until the user speaks;
   - `awaiting_input → pending` — a message arrives (`Respond`);
   - `awaiting_input → complete` — the conversation is closed by a portal
     (`CloseAwaiting`).

   `awaiting_input` is deliberately **outside the paused/reconcile path**. It
   is not a `ParkReason`: a paused-preempted thought is auto-resumed, and a
   renderer cannot tell "shelved" from "waiting for your reply" without
   inspecting the reason. `park()` is not its path either — an awaiting
   thought is not in `q.running` and carries no checkpoint or park reason.

3. **`awaiting_input` holds no slot, and the number of parked conversations
   is unbounded.** Like `paused`, the slot is released when the thought
   leaves `running` — the existing invariant delivered by `park()`'s
   `q.freeSlot(id)` — and `awaiting_input` is claimable only from `pending`.
   A conversation that is waiting for the user holds no capacity and is not
   claimed by a worker. **Only actively processing foreground thoughts are
   bounded** (by `ForegroundSlots`); waiting conversations cost a durable
   record and their context, not a slot, and they remain in `awaiting_input`
   until a portal explicitly ends them (decision 10) — **no runtime mechanism
   auto-closes them**.

4. **Concurrency is the existing pair, folded.** Overall concurrency is
   `MaxConcurrent`; interactive concurrency is `ForegroundSlots`, reserved
   first with spill — a foreground thought prefers its reserved slot and may
   fall back to a normal slot, while a normal thought may never claim a
   foreground slot (`findSlotFor` already implements this; `NewQueue` already
   validates `ForegroundSlots + PrioritySlots <= MaxConcurrent`). There is no
   separate chat concurrency knob: `ForegroundSlots` is it. The runtime config
   exposes it as `foreground_slots` in `ThoughtQueueConfig`
   (`internal/config/runtime.go`), applied by `applyQueueConfig`
   (`navi/runtime.go`), whose "nothing set" early return must include
   `ForegroundSlots` so a block naming only `foreground_slots` is not ignored.

5. **The conversation state machine.** A running conversation's turn can be
   extended by input that arrives mid-turn; when the turn finishes the next
   state follows from whether any input is unconsumed:

   ```
   running (answering msg 1)
      │  msg 2 arrives mid-turn → append to Context, mark unconsumed
      ▼
   turn finishes ─┬─ unconsumed input? ─yes─► pending  (auto-continue, no dormancy blink)
                  └─ no new input ───────────► awaiting_input (dormant, holds no slot)
   awaiting_input ──msg arrives──► Respond: append + transition to pending
                                   (wake at the thought's own priority)
   ```

   **Mid-run input** appends to the thought's `Context` and marks the thought
   as having unconsumed input; it does not rely on the agent steering bridge
   alone, because the conversation must see the message even if the current
   turn ends before the bridge delivers it. At turn end, unconsumed input
   moves the conversation to `pending` (auto-continue — the user should not
   see a dormancy flash between two messages typed back to back) and no new
   input moves it to `awaiting_input`. In the worker's terms, a normal
   runner return is no longer unconditionally `Complete`: for a conversation
   it is the turn-end decision between `pending` and `awaiting_input`.

   **Entering `awaiting_input` releases the conversation's parked preemption
   victims.** A conversation that preempted lower-priority work and then
   parked in `awaiting_input` is no longer running, holds no slot, and has
   nothing left to wait for, so the queue opens back up: the transfer uses
   the same `resumeVictimsOf(id)` release that `Complete` and `Fail` perform
   (ADR 0035 decision 7). **Its children stay blocked behind it**: the
   implicit creator edge (and any `DependsOn` edge) is satisfied only by
   `complete`, so a dependent of a conversation waits until the conversation
   is closed, not merely until it is waiting for the user.

6. **Waking a conversation is `Queue.Respond(id, msg)`.** It validates that
   the thought is in `awaiting_input`, appends `msg` to `Context`, and
   transitions the thought to `pending`. It takes **no priority parameter in
   v1**: the thought wakes at its own priority, ordered by the existing
   `(priority, created_at)` comparator (ADR 0035 decision 4), so the
   conversation keeps its arrival position within its band as a resumed
   thought does. `Respond` is the `awaiting_input` delivery path alongside
   `RouteMessage`'s existing paths and should emit its delivery ack
   (`EventMessageRouted` or equivalent) so portals observe the wake. Portal
   input to a conversation calls `Respond()` rather than `Enqueue`.

   **`awaiting_input` confers no priority protection.** A woken conversation
   re-enters `pending` and is scheduled by the regular priority rules — it is
   not promoted and does not jump the queue; anything more urgent that
   arrived while it waited goes first.

7. **A strictly-higher-priority non-foreground thought may preempt a
   lower-priority foreground thought.** This relaxes the `preemptCandidate`
   guard that refuses to pick a foreground-slot victim for a non-foreground
   preemptor. The preemptor must be able to claim the freed slot:
   **preemption is exempt from the slot-type reservation for the preemptor.**
   Everything else in ADR 0035 is unchanged — strictly lower priority
   (numerically more urgent) only, equal priority never preempts, p0 cancels
   and p1+ steers, the victim parks with its checkpoint and the runtime
   handoff floor, and it is auto-resumed when the preemptor reaches a terminal
   state **or parks in `awaiting_input`** (decision 5). An `awaiting_input`
   conversation is never a preemption victim: it holds no slot and is not in
   `q.running`.

   The exemption is narrow and belongs on the claim path, not in
   `findSlotFor`: today `preempt()` only marks the victim and frees the slot
   when the victim parks, and the preemptor is then claimed by `Dequeue`
   through `findSlotFor`, which refuses foreground slots to non-foreground
   thoughts. Widening `findSlotFor` would let any non-foreground thought
   claim reserved capacity and the reservation would stop being a
   reservation; the claim for a preemptor may take the foreground slot its
   victim vacated, and only that run.

8. **Claiming stays strictly on `ThoughtPending`.** `awaiting_input` is
   non-claimable and holds no slot. `Dequeue` already walks only `q.pending`;
   the status must also be taught to the paths that map over statuses so it is
   not mishandled: `recover()` and `reconcileOnce` must adopt an
   `awaiting_input` row as an awaiting conversation (dormant, no slot) rather
   than falling through to the default branch that resurrects unknown states
   as `pending`; `Cancel` must not be a conversation's close path (an explicit
   end closes via `complete`, and an active cancel stops inference rather than
   closing); and the transition matrix must reject every transition not listed
   in decision 2.

9. **A conversation is marked, not inferred.** The per-thought marker is
   `Metadata[MetadataRole] = RoleConversation`, with `IsConversation()`
   alongside it — the same pattern as `RoleVerification` (ADR 0016) and
   `RoleMemoryCleanup` (ADR 0039), so every layer spells the role the same
   way and the metadata map stays free-form. Creating a conversation sets
   `Foreground: true`. A one-shot foreground thought keeps `Foreground: true`
   with no conversation role; the marker is the difference, not a new type or
   slot class.

10. **Three distinct portal gestures: window close, active cancel, and
    explicit end — and a conversation is never closed as `cancelled`.** The
    portal's gestures mean different things and must not be conflated:

    - **Closing the chat window is not ending the conversation.** A user who
      closes the portal or chat window leaves the thought running naturally —
      the navi keeps its current turn and the user is notified when the reply
      lands. A window close is a **no-op on the thought**. This lets a user
      send the conversation a message, let it do its thing, and receive the
      notification when the reply is sent.
    - **Actively cancelling the conversation stops inference.** A stop/cancel
      gesture in the portal stops the running turn's inference — the turn is
      actually stopped, not merely recorded for the turn boundary. What state
      the conversation lands in after that stop, and how the stopped turn's
      partial output is recorded, is still unresolved (open question 2).
    - **Ending / marking a conversation complete is the explicit portal close
      action.** For an `awaiting_input` conversation, the portal's explicit
      end calls `CloseAwaiting(id)` → `complete`, distinct from a window close
      and from an active cancel.

    A conversation is ended only by that **explicit end from a portal**, and
    portals bind to the action. **There is no agent-callable
    end-conversation tool**: the navi must not be able to prematurely close
    out a chat; only a human-facing portal ends a conversation. There is **no
    idle sweep and no auto-close**: a conversation sits in `awaiting_input`
    until a portal explicitly closes it.

    The explicit end transitions the thought to **`complete`**, which fires
    the normal post-thought pipeline: planclose (ADR 0016), cleanup (ADR
    0039), and attribution (ADR 0027), and the object surface observes a
    normal completion. The explicit close path **never** produces `cancelled`
    — it finishes the conversation as completed work, not as dead work (what
    an active cancel lands in is open question 2).

    The queue method is `CloseAwaiting(id)`: validate that the thought is in
    `awaiting_input`, transition it to `complete`, `markDirty`, and emit
    `EventCompleted`; stamp metadata `closed_by` with its source (the portal)
    so the record says how the conversation ended. `CloseAwaiting` requires
    the awaiting state, so the explicit end does not tear down a running
    turn; stopping a running turn is the active-cancel gesture above.

11. **Naming: *foreground thoughts*, not *chat thoughts*.** The primitive is
    the foreground lane with a conversation role; "chat thought" would name a
    second class that this ADR does not create. Types, statuses, tools, and
    prose use foreground thought / conversation throughout.

12. **Surfaces follow the state.** The portal TUI shows `awaiting_input` as
    its own state in the current-thought view (distinct from `paused`), sends
    a message to an awaiting conversation through `Respond()` rather than
    `Enqueue`, and offers the three distinct gestures of decision 10 — close
    window (no effect on the thought), active cancel (stops the running
    turn's inference), and explicit end. `awaiting_input` joins the
    thought status enum in `navi/objecttypes.go` and the TUI filter, so
    `object.Query.Filter` can select awaiting conversations. `awaiting_input`
    thoughts also **appear in the thought-queue DAG** with their own state,
    not collapsed into `paused`, so the queue's shape still shows a waiting
    conversation in the tree. The architecture narrative
    (`docs/architecture/runtime.md`'s status list and thought-system section)
    is updated to match by the docs work that accompanies this feature.

    **UX note:** a chat can be an object like a thought — a user opens a chat
    or sends a message, and the navi opens a foreground thought to respond;
    the chat view is that thought's transcript, its state in the DAG says
    whether it is running, waiting for the user, or complete, and the portal's
    explicit end closes it (decision 10 — closing the chat window does not:
    the conversation keeps running and notifies when the reply lands).

## Consequences

- **A conversation is one thought with a continuous record.** Thread
  continuity, attribution, transcript, and the portal's current-thought view
  all hang off the ordinary thought record — no chat session object, no second
  store.
- **Parked conversations are free capacity but not free storage.** Because
  `awaiting_input` holds no slot and is unbounded, a navi can have many
  waiting conversations without serialising them behind `ForegroundSlots`.
  The cost is in durable rows and their context, and **no automatic close
  bounds it**: awaiting conversations persist until a portal explicitly ends
  them. The operator accepts that awaiting conversations persist until
  explicitly closed — the user (through a portal) is the only thing that
  ends a chat.
- **A conversation outlives the bounded-thought premise of ADR 0013 decision
  1.** A thought is supposed to be short-lived and bounded; a conversation is
  deliberately long-lived. The design keeps the premise honest by parking
  between turns (no slot held, nothing running) and closing through the normal
  `complete` pipeline. There is no idle sweep as an escape hatch: a
  conversation accumulates context until a portal closes it, and that is
  accepted by ruling.
- **Entering `awaiting_input` opens the queue back up.** A conversation that
  preempted lower-priority work releases its parked preemption victims when
  it parks in `awaiting_input`, so a waiting chat does not hold the queue
  blocked behind a thought that is not running. Its **children stay blocked**
  behind it until it completes: the implicit creator edge is kept, so a
  dependent cannot start while its parent conversation merely waits for the
  user.
- **Awaiting has no priority protection.** A woken conversation re-enters
  `pending` at its own priority and follows the regular priority rules; being
  interrupted and waiting does not promote it, and anything more urgent goes
  first.
- **A closed chat window does not kill a reply.** Closing the portal or chat
  window is a no-op on the thought: the conversation keeps its current turn
  running and the user is notified when the reply lands, so a user can fire
  off a message and come back to the answer. An active cancel is the gesture
  that stops inference; an explicit end is the gesture that marks complete.
- **Only a portal can end a chat.** There is no agent-callable
  end-conversation tool, so the navi cannot prematurely close out a chat; an
  explicit end is a human-facing portal action and records `closed_by`. That
  is a deliberate constraint on the navi's authority over the conversation.
- **Foreground work can now be interrupted by urgent non-foreground work.**
  Previously a foreground thought on a foreground slot was protected from
  preemption by any non-foreground thought; now a strictly higher priority
  preempts it and the preemptor may claim the freed slot. The reservation
  still guarantees interactive work is not starved by equal- or
  lower-priority backlog, but it is no longer protection against a p0 outage.
- **The slot-type exemption is narrow and easy to widen by mistake.** If the
  exemption is implemented by relaxing `findSlotFor` rather than on the
  preemptor's one claim, any non-foreground thought can hold reserved
  interactive capacity and the reservation is gone.
- **The status surface grows, and every status-mapping switch must know it.**
  A new status touches the transition matrix, `recover`, `reconcileOnce`,
  the object enum, the portal filter, the DAG, and the TUI's state rendering.
  The existing `default` branches that treat unknown statuses as crash-artifact
  `running` rows are the sharp edge: they are fine for a crash artifact and
  wrong for a deliberately parked conversation, so each gets an explicit
  case.
- **A normal runner return no longer always means `Complete`.** The worker
  must ask the turn-end question for a conversation: unconsumed input →
  `pending`, else → `awaiting_input`. That is a change to the run-result path,
  not only to the queue.
- **Only one new runtime knob.** `foreground_slots` joins `ThoughtQueueConfig`
  and `applyQueueConfig`; `Respond`, `CloseAwaiting`, the status, and the
  role are queue/thought API additions, and the portal's close and cancel
  gestures are the only new surfaces.

## Alternatives considered

- **A separate chat-thought type (and slot class).** Rejected: it duplicates
  the foreground lane and the reservation the queue already has, invents a
  second scheduling domain, and would need its own preemption, recovery, and
  persistence story.
- **A `park` reason for awaiting (e.g. `ParkReasonAwaitingInput` under
  `paused`).** Rejected: a preempted paused thought is auto-resumed, and a
  renderer cannot tell "shelved" from "waiting for your reply" without
  inspecting the reason. Waiting for the user is a lifecycle state, not a
  reason for being parked.
- **A separate chat concurrency knob.** Rejected: `ForegroundSlots` is the
  interactive budget; folding the pair (`MaxConcurrent` + `ForegroundSlots`)
  keeps one concurrency model.
- **Cap the number of parked/awaiting conversations.** Rejected and out of
  scope: awaiting conversations hold no slot, so slot capacity does not bound
  them, and there is no cap or automatic close — they persist until a portal
  explicitly ends them.
- **An idle sweep / auto-close for awaiting conversations.** Rejected by
  ruling: an `awaiting_input` conversation stays in that state until the user
  explicitly closes it; nothing in the runtime closes a chat on a timer.
- **An agent-callable end-conversation tool.** Rejected by ruling: the navi
  must not be able to prematurely close out a chat; ending a conversation is
  bound to a portal action only.
- **Treat a window close as ending or cancelling the conversation.**
  Rejected by ruling: closing the chat window is not ending the conversation
  — the thought keeps running and the user is notified when the reply lands;
  ending is an explicit portal action and active cancel is a separate
  gesture. The reason an explicit end happened is metadata (`closed_by`), not
  a terminal status.
- **Preserve the foreground-slot preemption guard and let a conversation
  wait out its preemptor.** Rejected: a p0 outage should not be blocked by an
  interactive thought, and the reserved slot is a reservation against
  backlog, not a guarantee against strictly more urgent work.
- **Hold the conversation's parked preemption victims until it completes.**
  Rejected: once the conversation is in `awaiting_input` it holds no slot
  and is not running, so holding the queue closed behind it would let a
  waiting chat starve work; victims are released on entering
  `awaiting_input`, while the conversation's children remain blocked behind
  it.
- **Honour the close gesture only at the turn boundary (or refuse it until
  `awaiting_input`).** Rejected by ruling: the portal has distinct gestures —
  window close is a no-op on the thought, and an active cancel must stop the
  running turn's inference rather than merely be recorded for the turn
  boundary. What state the thread lands in afterwards is the remaining open
  question.

## Open questions

1. **Whether ending requires a stated reason — and where it is recorded.**
   A portal-bound end may optionally state why the conversation was closed;
   whether a reason is required, and whether it lands in metadata alongside
   `closed_by` or in a dedicated field, is undecided.
2. **What state an actively cancelled conversation lands in.** An active
   cancel during a running turn stops the inference, but whether the
   conversation returns to `awaiting_input` (so the thread stays open), is
   `paused`, or is `complete`, and how the stopped turn's partial output is
   recorded, is not yet decided.
3. **Preemption priority for foreground work.** Whether a foreground
   conversation that is repeatedly preempted by non-foreground arrivals needs
   any protection beyond the slot reservation (related to ADR 0035's plan
   starvation question), or whether the strict-priority rule should hold
   uniformly.

## Related

- [ADR 0013](./0013-the-thought-queue-is-the-context-mechanism.md) — the thought queue is the context mechanism; bounded thoughts and deferral
- [ADR 0015](./0015-thought-dependencies-order-a-plan.md) — dependencies order a plan; a paused dependency blocks its chain (as does an awaiting conversation for its children)
- [ADR 0016](./0016-a-plan-closes-with-a-verification-thought.md) — a plan closes with a verification thought (the `complete` pipeline)
- [ADR 0035](./0035-priority-classes-and-strict-preemption.md) — priority is urgency, strict preemption, and automatic resumption
- [ADR 0038](./0038-the-portal-tui-is-a-richer-client.md) — the portal TUI as a richer client
- [ADR 0039](./0039-short-term-memory-is-budgeted-and-self-pruning.md) — memory cleanup listens for completions; the metadata-role pattern
- [ADR 0049](./0049-the-portal-tui-is-a-tabbed-client.md) — the tabbed TUI and its current-thought page
- [runtime.md](../architecture/runtime.md) — the thought system, queue, slots, and preemption
