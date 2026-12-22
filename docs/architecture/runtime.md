---
status: draft
created: '2026-09-24'
updated: '2026-12-20'
tags:
  - architecture
  - runtime
  - thought
---

# Runtime

> The navi object, its collections, the thought system, and the run lifecycle.
> Decisions behind this shape: ADR [0002](../adr/0002-navi-is-a-composition-root.md),
> [0003](../adr/0003-thought-system-first-class.md),
> [0007](../adr/0007-thought-modes.md),
> [0009](../adr/0009-providers-set-with-per-thought-selection.md).

## Lifecycle: declare, freeze, run

```go
n := navi.New("name", navi.WithVersion(...), navi.WithPersonality(...))

// declaration phase — collections are mutable
n.Skills.Add(...)
n.Tools.Add(...)
n.Models.Add(...)
n.Connectors.Add(...)
n.Portals.Add(...)
n.Modes.Add(...)

// finalize: validate cross-cutting invariants, freeze, assemble, serve
if err := n.Run(ctx); err != nil { ... }
```

- `Add` does eager shape validation (non-empty metadata, well-formed schema,
  unique name within its collection).
- `Run` does cross-cutting validation: duplicate tool names across sources, port
  conflicts between portals/gateways, mode references to unknown tools,
  permission-ceiling consistency.
- After `Run` begins, collections are frozen. Nothing mutates while connectors
  and the worker pool are live.
- No `init()` registration and no global registry. Every component is an
  explicit value passed to a collection.

## The collections

| Collection | Core or added | Holds | Notes |
|---|---|---|---|
| `Thoughts` | core | the thought system | Always present; the runtime's main loop |
| `Skills` | added | compiled-in skill content | Loaded **selectively** — generated core skills (one per declared component type, plus a component inventory) auto-load and are bounded by what the navi actually has; authored skills load by author declaration (`AutoLoad`), a thought's declared request, or the `skill_load` tool. Every path resolves against the compiled-in set only. Never baked wholesale ([ADR 0013](../adr/0013-the-thought-queue-is-the-context-mechanism.md)) |
| `Tools` | added | agent-callable actions | Registered with full metadata; the active set is derived |
| `Models` | added | provider + model + version | One marked default; config may override the default |
| `Connectors` | added | inbound transport doors | Receive `Deps` at `Start` |
| `Portals` | added | human observe/control surfaces | Receive `Deps` at `Start`; list/schedule/steer thoughts |
| `Modes` | added | named tool/permission/model sets | Selected per thought |
| `Datastores` | added | persistence backends (`fs` is the compiled default, `sqlite`, …) | Candidates declared at build time, chosen at runtime; every aggregate routes to the active backend by default. Backs thought state, transcripts, tool state, and memory. RAM is the source of truth, the backend is eventual ([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)). `sqlite` is the single-file transactional backend: WAL plus a busy timeout for the datastore's one writer, a metadata projection (`thought_transcript_meta`) so enumerating thoughts or transcripts never reads a body, and transcript bodies encrypted when `NAVI_SESSION_KEY` is set. Every backend is proven by the shared conformance suite (`datastore/conformance`), which an implementation in its own module imports and runs |

`Permissions` is a field (the compiled policy ceiling; runtime config may only
tighten it), not a collection. Runtime plugins are deferred (ADR 0005) and have
no collection yet.

## Thought system

The thought system is the navi's main loop — the queue of pending work. It is
public (`thought/`) and owned by the navi. Knowledge a navi carries across
thoughts is a separate concern; see [memory.md](./memory.md).

```go
type Thought struct {
    ID, Prompt, Context string
    Result       string      // completion message (empty until complete)
    Metadata     map[string]string
    Priority     int
    Status       ThoughtStatus // pending | running | paused | awaiting_input | complete | failed | cancelled
    Provider, Model string   // per-thought overrides (ADR 0009)
    Mode         string      // capability profile (ADR 0007)
    Skills       []string    // compiled-in skills to load (ADR 0013)
    DependsOn    []string    // thoughts this one waits for (ADR 0015)
    DeferUntil   time.Time   // durable not-before schedule
    Foreground   bool
    CreatedAt, UpdatedAt time.Time
    // ...
}
```

The public value carries what a *component* acts on. Scheduler
bookkeeping — slot and worker assignment, preemption requests, the park
checkpoint, log paths — stays inside the runtime and is not part of this
interface. `Mode` is persisted with the thought (the durable thought
store carries a `mode` column) and consumed by the runner, which resolves
the tool surface, permission ceiling, and optional model from it; an
empty mode selects the navi's default surface.

A **conversation** is a foreground thought: `Foreground: true` (which `Enqueue`
normalizes for any thought carrying `Metadata[MetadataRole] = RoleConversation`,
`Thought.IsConversation()`) plus the `awaiting_input` lifecycle state — the
interactive lane, not a separate chat type or slot class. See
[Foreground thoughts](#foreground-thoughts).

Handle API exposed as `n.Thoughts`:

| Operation | Purpose |
|---|---|
| `Enqueue(t)` | Schedule a thought (durable; deferral rides the thought) |
| `GetThought(id)` / `GetThoughts()` | Inspect the queue (copies) |
| `RouteMessage(id, msg)` | Lifecycle-aware delivery: queued → append, running → steer (a running conversation → Context append + unconsumed input), paused → resume, awaiting_input → respond, terminal → reject |
| `Respond(id, msg)` | Wake an awaiting conversation: append `msg` to `Context`, `awaiting_input → pending` at the thought's own priority, emit the wake and delivery ack (`path respond`) |
| `CloseAwaiting(id, source)` | Explicit portal end of an awaiting conversation: `awaiting_input → complete` (never `cancelled`), stamp `closed_by = source`, emit `EventCompleted` (detail `closed`) |
| `Stop(id)` | Active-cancel of a running thought (portal `stop`): validates `running` (any other state refused with a lifecycle error naming it), hands the id to the runtime-wired `TurnStopper` outside the lock (`ErrTurnStopUnavailable` when none is registered); the runner aborts the in-flight turn, snapshots the checkpoint and persists the partial transcript, and the worker parks it `paused` deliberately (resumable via `Resume`; never `cancelled`/`complete`/`failed`) |
| `Transcript(id, after, limit)` | Read a thought's conversation, live and historical, bounded by cursor + limit ([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)) |
| `OnEvent(fn)` | Observe queue events (portal/connector fanout) |
| `Pause` / `Resume` / `Cancel` / `Retry` / `BumpPriority` | Control (`Cancel` refuses a running thought — pause first — and refuses an `awaiting_input` conversation: close it instead) |
| `Update(updates ...ThoughtUpdate)` / `UpdateDependencies(id, dependsOn)` / `InsertBetween(downstreamID, t)` | Rewire the plan graph and edit operational fields — `DependsOn`, `Priority`, `Prompt`, `Context`/`ContextAppend`, a `Metadata` merge (queue-owned `origin`/`implicit_dep` refused), and a lifecycle action (`pause`/`resume`/`cancel`/`retry`) — single or batch, candidate-graph validated, all-or-nothing under one lock ([ADR 0051](../adr/0051-dynamic-thought-graph-mutation.md)) |
| `Complete(id, result)` / `Fail(id, detail)` | Report a thought's outcome |

Semantics preserved from today's queue: priority scheduling, slot management,
preemption, foreground reservation, crash recovery, park-with-checkpoint, and
memory-first persistence with a dirty-set flusher.

**Park reasons and a graceful restart (NAVI-727).** `ParkReason` is what a
restart does with a paused row:

| `park_reason` | Who stamps it | On the next start |
|---|---|---|
| `preempted` | a strictly-higher-priority arrival (with `PreemptedBy`) | stays paused — its preemptor's release edge is the resume path |
| `deliberate` | a person or the navi chose it: `Resume`'s counterpart `Pause`/`PauseWithCheckpoint`, `ParkWithReason` (shelf), `thoughts_update status: pause`, the active-stop gesture | **stays paused** — the queue must not resurrect work someone stopped (ADR 0035 decision 8) |
| `interrupted` | the runtime when the run's ctx is cancelled at shutdown (`runOne` parks with the checkpoint + handoff floor) | **resumed** — recovery (`recover()` and the reconcile adoption of a late-bound datastore) turns it back to `pending`; the process that stamped it is gone, so it was park-not-kill, not a decision |

A cancelled worker stops claiming (`workLoop` checks `ctx.Err()` before
`Dequeue`), so a shutdown parks only the claim already in flight — not the
claimable queue behind it. `Resume` clears the park reason and release edge,
so a thought resumed from an interrupted park and then paused deliberately is
a deliberate pause. `Respond`,
`CloseAwaiting`, `Stop`, `EndTurn`, and the graph mutations (`Update`,
`UpdateDependencies`, `InsertBetween`) live on the concrete `*thought.Queue`
the navi holds (`n.Thoughts`) — `ThoughtSystem` is deliberately not widened,
so a component cannot rewire a plan and the model reaches the seam through
`thoughts_update`; the component-facing `thought.ThoughtSystem` interface
carries the rest, and portals reach the gesture operations through the object
surface's declared `respond`, `end`, and `stop` actions. The two newest portal
capabilities are optional interfaces so existing `Portal` implementations stay
unbroken: `portal.ConversationEnder` (`Control.EndConversation` →
`CloseAwaiting(id, "portal")`) and `portal.TurnStopper`
(`Control.StopTurn` → `Queue.Stop`), each authorized fail-closed by
`portal.ActionEnd` / `portal.ActionStop` (`act:thought.end` /
`act:thought.stop`).

**Doors and granularity.** Connector messages are thought-per-message (discrete,
schedulable work). Portals attach/steer existing thoughts or schedule new ones.
No path drives the agent around the queue.

**Schedules** are a thought-system primitive, not generic config: a recurring
routine is a thought factory. Default routines may be declared by the navi
author; operators may override schedules at runtime. When the connector is
constructed with `cron.WithStateStore(db)`, tick state persists
(`last_fired`/`fire_count`) and a tick that came due while the navi was down is
coalesced into one thought at `Start`; without it the connector keeps state in
memory only and a missed tick is skipped (NAVI-358).

## Foreground thoughts

The foreground lane is the interactive lane: a **conversation is a foreground
thought** ([ADR 0050](../adr/0050-foreground-thoughts.md)). It is the same
`Foreground` class the TUI already tags on enqueue, the same slot pool, and the
same priority and preemption rules as every other thought — no new slot class
and no separate chat concurrency knob. The role marker
`Metadata[MetadataRole] = RoleConversation` (`IsConversation()`) is the
difference between a conversation and a one-shot foreground thought; `Enqueue`
normalizes a conversation to `Foreground: true`, so the interactive lane
follows from the marker however the thought was built.

`awaiting_input` joins `ThoughtStatus` and the transition matrix with exactly
three moves:

- `running → awaiting_input` — the turn finished with no unconsumed input and
  there is nothing to do until the user speaks;
- `awaiting_input → pending` — a message arrives (`Respond`);
- `awaiting_input → complete` — a portal explicitly ends the conversation
  (`CloseAwaiting`).

`awaiting_input` is deliberately **outside the paused/park path**. It is not a
`ParkReason`, carries no checkpoint or park reason, and is never auto-resumed:
a preempted paused thought is released automatically, but a conversation
waiting for the user has nothing to run until they speak. **`awaiting_input`
holds no slot**: the slot is released when the conversation leaves `running`
(as `paused` does), the state is non-claimable (`Dequeue` walks only
`q.pending`), and the number of waiting conversations is unbounded — they cost
a durable row and their context, not a slot. Only actively processing
foreground thoughts are bounded by `ForegroundSlots`.

```
                         enqueue: Metadata[role] = conversation
                                 → Foreground: true
                                        │
                                        ▼
                                  ┌───────────┐
  Respond(id, msg) ─────────────▶ │  pending  │
  (wake at the thought's own      └─────┬─────┘
   priority, no promotion,              │ claim (a slot is free, or a
   no priority protection)              │ preemption freed one)
                                        ▼
                                  ┌───────────┐
                                  │  running  │
                                  └─────┬─────┘
                                        │ turn returns — EndTurn
                     ┌──────────────────┴───────────────────┐
         no unconsumed input              unconsumed input arrived mid-turn
                     │                  (appended to Context; auto-continue)
                     ▼                                    │
             ┌────────────────┐                           │
             │ awaiting_input │                           ▼
             │ dormant —      │                    back to pending
             │ holds no slot  │                    EventResumed detail
             └───────┬────────┘                    "auto-continued"
                     │
                     │ CloseAwaiting(id, source)
                     │ explicit portal end — never cancelled
                     ▼
               ┌───────────┐
               │ complete  │  closed_by = source
               └───────────┘  EventCompleted, detail "closed"

  No idle sweep: an awaiting_input conversation stays dormant until a portal
  calls Respond (wake) or CloseAwaiting (end). No timer, no reconcile pass,
  and no agent-callable end tool — the user, through a portal, is the only
  thing that ends a chat. Cancel refuses awaiting_input.
```

- **The turn-end decision is `Queue.EndTurn(id, result)`.** A one-shot thought's
  normal runner return is `Complete` exactly as before; a conversation's turn
  end asks whether input arrived during the turn and is unconsumed. If yes it
  returns to `pending` (auto-continue — no dormancy flash between two messages
  typed back to back) and emits `EventResumed` with detail `auto-continued`;
  if no it rests in `awaiting_input` and emits `EventAwaitingInput`. Either way
  the slot is released and the thought leaves `q.running`. The decision is
  consumed atomically under the queue lock, so input racing the turn-end
  boundary is never lost: either the turn-end decision sees it or it arrives
  after the transition and wakes the awaiting conversation.
- **Mid-run conversation input appends to `Context`, not only to the steering
  bridge.** `RouteMessage` on a running conversation appends the message to
  `Context` (sync-saved, so a crash mid-turn recovers the conversation as
  `pending` with the message in `Context`), marks unconsumed input, and only
  then attempts the bridge best-effort — so the conversation sees the message
  even if the turn ends before the bridge delivers it. The delivery ack path is
  `context-append`. A claim clears any stale unconsumed mark, so only input
  arriving after the claim is unconsumed.
- **Waking is `Queue.Respond(id, msg)`.** It validates `awaiting_input` (a
  lifecycle error names the state otherwise), appends `msg` to `Context` on the
  existing newline boundary, and transitions to `pending` **at the thought's
  own priority** — ordered by the derived rank (urgency asc → chain bonus asc →
  arrival asc → id asc, see ADR 0055), so the conversation takes its place in
  that order rather than a fixed position in its band: a woken sibling of a
  half-done chain moves ahead of equally-urgent fresh arrivals. There is no
  priority parameter in v1 and no promotion: `awaiting_input` confers no
  priority protection, and anything more urgent that arrived while it waited
  goes first. It emits `EventResumed` (detail `responded`) plus the delivery ack
  `EventMessageRouted` (path `respond`). `RouteMessage` on an awaiting
  conversation takes the same path.
- **Entering `awaiting_input` releases the conversation's preemption victims;
  its children stay blocked.** A dormant conversation holds no slot and is not
  running, so the queue opens back up: `resumeVictimsOf(id)` resumes the
  preemption-parked victims it held (the same release `Complete`, `Fail`, and
  `Cancel` perform). An auto-continue back to `pending` keeps the hold — the
  conversation is still continuing its work. Its dependents (the implicit
  creator edge and any `DependsOn`) are satisfied only by `complete`, so a
  child waits until the conversation is closed, not merely until it is waiting
  for the user.
- **Recovery and reconcile adopt awaiting rows as awaiting.** Both `recover()`
  and `reconcileOnce` have an explicit `awaiting_input` case: the row is
  adopted into `q.awaiting`, dormant, with no slot and no adoption event — never
  falling through the `default` branch that treats an unknown status as a
  crash artifact and resurrects it as claimable `pending` work.
- **No idle sweep.** Nothing in the runtime closes a conversation on a timer,
  and reconcile does not sweep it; the idle sweep was considered and rejected.
  A conversation stays in `awaiting_input` until a portal calls `Respond` or
  `CloseAwaiting`. `Cancel` is not a conversation's path: `Queue.Cancel`
  refuses a running thought (`pause it before cancelling`) and refuses an
  `awaiting_input` conversation outright (`close the conversation instead`),
  and there is no `awaiting_input → cancelled` transition.

### Three portal gestures

The portal's gestures mean different things and are not conflated (ADR 0050
decision 10):

- **Closing the chat window is a no-op on the thought.** Closing the portal or
  the chat view leaves the thought as it is: a running conversation keeps its
  turn and the user is notified when the reply lands, and a waiting one stays
  in `awaiting_input`. The user can send a message, walk away, and come back to
  the answer. The TUI's quit is just leaving the view.
- **Stopping a running turn is a separate gesture from ending.** `Cancel` does
  not apply to a running thought (the queue refuses it: pause it first) and
  does not close an awaiting conversation. The active-cancel gesture is
  `Queue.Stop(id)` (the portal's `stop` action, `Control.StopTurn`): it
  validates that the thought is `running` — a pending, paused, awaiting,
  failed, or terminal thought is refused with a lifecycle error naming its
  state — and hands the id to the runtime-wired `TurnStopper` outside the
  queue lock (`ErrTurnStopUnavailable` when none is registered). The in-flight
  registry marks the run user-stopped and aborts the agent (`Agent.Abort()`),
  the runner distinguishes that from shutdown cancellation, snapshots the
  checkpoint, and persists the partial conversation to the thought's
  transcript (`persistConversation` → `SubmitTranscript` — the log), returning
  a stop sentinel so the worker parks the thought with `PauseWithCheckpoint`
  → `paused` (`ParkDeliberate`, slot released, resumable via `Resume`). It
  never marks the thought `complete`, `cancelled`, or `failed`. The state an
  actively stopped conversation lands in was ADR 0050's open question 2; the
  operator ruling of 2026-12-16 settled it as **paused with the partial output
  written to the log**, and that is what the shipped portal does.
- **Explicit end is the `end` action → `CloseAwaiting(id, source)`.** It
  applies only to `awaiting_input`: it validates the state (any other state is
  a lifecycle error naming it), transitions to `complete` — **never
  `cancelled`** — moves the thought from `q.awaiting` to `q.terminal`, stamps
  `Metadata[MetadataClosedBy]` (`closed_by`) with the required non-empty source
  (the navi's `end` action passes `"portal"`), dirty-marks the record, and
  emits `EventCompleted` (detail `closed`) so the normal completion pipeline —
  planclose (ADR 0016), cleanup (ADR 0039), attribution (ADR 0027) — and the
  object surface observe a normal completion; its dependents are released and
  workers wake on the event. `CloseAwaiting` requires `awaiting_input`, so an
  explicit end never tears down a running turn. There is no agent-callable
  end-conversation tool: the navi must not prematurely close out a chat, and
  only a human-facing portal ends one.

### Slots, the foreground reservation, and cross-lane preemption

Concurrency stays the folded pair `MaxConcurrent` + `ForegroundSlots`.
`NewQueue` builds `MaxConcurrent` slots and validates
`PrioritySlots + ForegroundSlots <= MaxConcurrent`; the head `PrioritySlots`
slots are reserved for high-priority capacity (`reservedSlotBand`, priority
≤ 3) and the tail `ForegroundSlots` slots are reserved for foreground thoughts.
Reserved capacity is reserved **first, not exclusive**: a foreground thought
prefers its reserved slot and may spill into shared capacity, while ordinary
scheduling never hands a foreground slot to a non-foreground thought.

```
  MaxConcurrent = 4, PrioritySlots = 1, ForegroundSlots = 1
  (head and tail are disjoint; NewQueue validates the sum <= MaxConcurrent)

    slot-1          slot-2          slot-3          slot-4
   ┌────────────┐  ┌────────────┐  ┌────────────┐  ┌────────────┐
   │  reserved  │  │   normal   │  │   normal   │  │ foreground │
   │   (head)   │  │            │  │            │  │   (tail)   │
   └────────────┘  └────────────┘  └────────────┘  └────────────┘

   findSlotFor(t) — ordinary scheduling, in order:
     foreground thought   → its reserved foreground slot first,
                            then any free shared slot (spill)
     priority <= 3        → a reserved head slot first,
                            then any free shared slot
     anything else        → a free shared slot only; never a foreground
                            slot (nor a reserved head slot)

  awaiting_input conversations:
   ┌──────────────────────────────────────────────────────────┐
   │ not in q.running, not in q.pending — not claimable       │
   │ holds no slot; unbounded (no cap, no idle sweep)         │
   │ leaves only via Respond (→ pending) or CloseAwaiting     │
   └──────────────────────────────────────────────────────────┘
```

**Preemption across the foreground boundary.** Every ADR 0035 rule stands —
strictly-higher-priority only, equal priority never preempts, p0 cancels and
p1+ steers, the victim parks with its checkpoint and the runtime handoff
floor, and the victim is auto-resumed when its preemptor reaches a terminal
state or parks in `awaiting_input`. What changed (ADR 0050 decision 7) is that
a **strictly-higher-priority non-foreground thought may preempt a
lower-priority foreground thought**: `preemptCandidate` no longer skips a
foreground-slot victim for a non-foreground preemptor.

**The equal-priority tiebreak (NAVI-707).** Between two victims of equal
(lowest) priority the choice is lexicographic: a strictly shallower
`chainDepth` wins — both depths are computed once, inline in
`preferVictimOnTie` — and slot type is only a strict secondary, consulted at
equal depth through `preferNormalSlotVictim`. The qualifier matters, because
`preferNormalSlotVictim` returns false for a FOREGROUND preemptor: the
slot-type secondary only bites for a non-foreground arrival, including the
foreground-slot-versus-normal-slot choice ADR 0050 decision 7 opened.

An `awaiting_input`
conversation is never a preemption victim: it holds no slot and is not in
`q.running`.

```
  non-foreground arrival (strictly higher priority than the foreground victim)
          │
          ▼
  preemptCandidate picks the lowest-priority running victim (may hold the
  foreground slot) → preempt marks it (PreemptRequested for p0 cancel,
  SteerRequested for p1+ steer) and records PreemptedBy
          │
          ▼
  victim parks → paused (ParkReason preempted, checkpoint + handoff floor),
  slot is freed. If the vacated slot is a FOREGROUND slot and the preemptor
  is a pending non-foreground thought, record the narrow exemption:
          q.preemptClaims[preemptor] = vacated slot ID
          │
          ▼
  Dequeue claims the preemptor:
    1. findSlotFor(t)                 — unchanged; the reservation still
                                        holds for ordinary scheduling
    2. if that returned "": preemptClaimSlotFor(t) — the ONE foreground
       slot its victim vacated, THIS RUN ONLY
    3. the claim spends the exemption (delete q.preemptClaims[preemptor]);
       it is also dropped when another thought takes the slot or the
       preemptor leaves the queue
          │
          ▼
  preemptor completes / fails / is cancelled / parks in awaiting_input
          │
          ▼
  resumeVictimsOf(preemptor) → the victim returns to pending at its own
  priority and original arrival position (it does not jump the queue)
```

The exemption is deliberately **not** in `findSlotFor`: widening it would let
any non-foreground thought claim reserved capacity and the reservation would
stop being a reservation. It exists only on the claim path, only for the slot
a preemption victim actually vacated, and only until that one claim.

**Configuration.** `foreground_slots` is tunable in the runtime config:
`ThoughtQueueConfig.ForegroundSlots` (`internal/config/runtime.go`, validated
`>= 0` and `foreground_slots + priority_slots <= max_concurrent` when the block
names `max_concurrent`), applied by `applyQueueConfig` (`navi/runtime.go`),
whose "nothing set" early return includes `ForegroundSlots` so a block naming
only `foreground_slots` is not ignored, and mapped by `cmd/navi`'s `queueConfig`.
The config file is the deployment layer and wins over the build-time
`WithQueueConfig` reservation; a partial block keeps the fields it does not
name, and the reference binary's interactive default of one foreground slot
applies only when the config names none.

**Surfaces.** `thought` is an object type whose `status` enum includes
`awaiting_input` and whose declared actions include `respond` (a message that
wakes an awaiting conversation through `Queue.Respond`), `stop` (the
active-cancel gesture on a running thought through `Queue.Stop`), and `end`
(Confirm; `CloseAwaiting(id, "portal")`). The TUI's status filter vocabulary
includes `awaiting_input` so `object.Query.Filter` can select waiting
conversations; the current-thought view names it `awaiting input` (distinct
from `paused`) and shows a `reply ›` box; the chain DAG seeds awaiting
conversations and draws them with their own `◌` glyph and colour rather than
collapsing them into `paused` or the flat fallback. Sending a message to an
awaiting conversation dispatches `respond` rather than enqueueing a new
thought; the `x` binding (`stop`) is offered only for `running` and the `e`
binding (`end`) only for `awaiting_input`. The metrics collector tracks the
state exactly: `opennavi_thoughts_by_status{status="awaiting_input"}` and the
`in_queue` gauge (pending + paused + awaiting_input) key on
`EventAwaitingInput`, the `responded` and `auto-continued` `EventResumed`
details, and the `closed` `EventCompleted` detail so no transition is
mismatched.

## Thought dependencies

A plan is a chain, and a chain needs an order that priority cannot express: once
more than one worker runs, the next stage is claimable the instant a slot frees.
`Thought.DependsOn` is that order ([ADR 0015](../adr/0015-thought-dependencies-order-a-plan.md)):

- **A dependency is a scheduling relation, not a lifecycle status.** The thought
  is queued immediately — its record and position are visible — but `Dequeue`
  will not claim it until every id in `DependsOn` has reached `complete`.
  Completing a dependency already emits an event that wakes the pool, so the
  dependent is claimed on the next drain; there is no release step. "Blocked" is
  *derived* from the edges for display (`blocked_by` on the tool view, `blocked`
  in the portal row), so the scheduler and the record keep one vocabulary.
- **A paused dependency is not complete.** Preempting the head of a chain parks
  the whole chain, which is the honest reading: the work it stands for is not
  done.
- **A dead dependency cannot hang its dependents.** A dependency that fails,
  is cancelled, or is removed fails its pending dependents (transitively) with
  a detail naming the dependency; `Retry` re-applies the gate, so the recovery
  is retry-the-dependency-first. A dependency that is already dead when the
  graph loads (crash recovery or external adoption) settles the same way.
- **Edges are validated at the door and on every rewire.** Every id must
  already be known (a successor is enqueued after its predecessor),
  self-dependency is rejected, and an edge that would close a cycle is refused.
  The same validator (`validateDepsIn`, walking `dependsOnCycleIn`) runs on
  every mutation against the candidate graph, so a rewire cannot introduce a
  self-dependency or cycle either.
- **Edges are durable.** `depends_on` persists with the thought row (migration
  15) and recovery preserves the graph, so a restart cannot silently reorder a
  plan. A dependency recovered as `complete` satisfies its dependents.

The model expresses the relation through its own deferral surface:
`thoughts_create` takes `depends_on`, and each call returns the id the next
stage names — "this continues `t1`". `thoughts_update` rewrites an existing
stage's edges and content; the graph is mutable at runtime.

### The mutable graph

The graph is mutable while it runs ([ADR 0051](../adr/0051-dynamic-thought-graph-mutation.md)):
a thought that discovers the plan is wrong — an over-long step, a missing
stage, a downstream prompt that addresses the wrong problem — rewires the
queue instead of cancelling the downstream thought and re-creating it (which
would lose its id, record, transcript and result, and fail its own dependents
transitively). The rules, as shipped:

- **One update seam, and the queue is its only writer.**
  `Queue.Update(updates ...ThoughtUpdate) error` takes one entry for a single
  edit or several for a batch. `ThoughtUpdate` names one thought and the
  optional fields to change: `DependsOn` (the **whole replacement explicit
  set** — `nil` leaves the edges, `[]` clears them), `Priority`, a lifecycle
  `Action` (`pause`, `resume`, `cancel`, `retry`) with an optional `Reason`
  valid only with pause, `Prompt` and `Context` (whole replacement),
  `ContextAppend` (append on the newline boundary), and `Metadata` (merged key
  by key, refusing the queue-owned `origin` and `implicit_dep` keys). There is
  **no separate `Rework` / content-rework call** — it was dropped; prompt,
  context and metadata are fields on this same seam.
  `Queue.UpdateDependencies(id, dependsOn)` is the dependency-only convenience
  (`nil` clears, matching `[]`, and it routes through the same path), and the
  lifecycle fields keep their existing single-field methods
  (`Pause`/`Resume`/`Cancel`/`Retry`/`BumpPriority`/`MergeMetadata`/
  `AppendContext`).
- **A batch is validated against the candidate graph and is all-or-nothing.**
  Every entry is checked before any live record is touched, with the
  dependency checks evaluated against the live graph **plus every proposed
  `DependsOn` as an overlay** (`depGraph.proposed`): a cycle only the
  combination closes is caught, duplicate ids in one batch are refused, and a
  valid combination is not rejected entry-by-entry against the stale graph. An
  unknown id is `ErrThoughtNotFound` naming the id (a successor is enqueued
  after its predecessor), a self-dependency is refused, and a cycle is refused
  naming the id that closes it. A rejected entry leaves the whole batch
  unchanged; when every entry passes, all changes commit under the same
  `q.mu` hold with dead-dependency settling (`settlePendingDependents`) run
  against the committed graph, so no observer sees a half-applied batch.
- **Eligibility: every state except a finished record.** `pending`, `running`,
  `paused`, `failed` and `awaiting_input` records are editable; **`complete`
  and `cancelled` are immutable** (refused with an error naming the state),
  because they are the record of what happened and what plan close reads. A
  failed thought can be edited and reopened with `retry` (failed → pending).
  A running thought's record edits do not un-run it: the worker owns a claim
  clone, so a prompt/context/priority edit is for the next claim while its
  **edges change the graph immediately** — dependents and plan close read the
  record. Lifecycle actions still obey the transition matrix (a running
  thought must be paused before it can be cancelled, `awaiting_input` cannot
  be cancelled, `retry` applies only to `failed`), dispatched to the existing
  park/resume/cancel/retry paths so those paths emit their own events.
- **The implicit creator edge is queue-owned and survives every rewire.** The
  effective dependency set the queue stores and validates is the explicit set
  plus the creator named by `Metadata[MetadataImplicitDep]` (`implicit_dep`,
  NAVI-657), deduplicated. A `DependsOn` edit replaces only the explicit part
  and the queue re-adds the creator edge; `implicit_dep` is not writable
  through `Metadata` or `MergeMetadata`. `thought.Plan()` treats the implicit
  edge as the plan's head edge only when the creator is the **root of a
  split** — a parentless thought, or one whose only dependency is its own
  implicit creator edge — so the creator joins the plan as its head stage
  (NAVI-679, [ADR 0052](../adr/0052-proactive-thought-planning.md) decision 8)
  while the edge stays a scheduling gate only everywhere else; `PlanSinks`
  counts it so the creator is not mistaken for a sink.
- **`InsertBetween(downstreamID, newThought)` composes an enqueue and a rewire
  in one lock** (in-process only — **not** exposed as a tool). The split
  upstream set is `newThought.DependsOn` when the caller set it, and
  `downstreamID`'s current **explicit** set when it is empty (the implicit
  creator edge is never inherited as an explicit edge); the new thought passes
  the ordinary door checks, then the downstream's explicit set has every
  occurrence of the split ids replaced by `newThought.ID` (deduplicated) and
  validated as a candidate edge set. A downstream that does not depend on any
  split id is refused. Both records change under one `q.mu` hold and emit
  `EventEnqueued` (new) plus `EventGraphChanged` (downstream) after unlock.
- **A graph change is an evented, dirty-marked change, not a status
  transition.** Under `q.mu` a mutation validates, writes the changed fields,
  stamps `UpdatedAt` and calls `markDirty` (the dirty-set flusher persists it
  asynchronously — it is not on the synchronous `syncSave` list); after unlocking
  it emits the additive `EventGraphChanged`, whose `Detail` names what changed
  (e.g. `depends_on=[t2 t5]`, `priority=2`, `prompt`, `context`,
  `context_append`, `metadata`). Blockedness stays derived from the edges; a
  lifecycle action on the same seam emits its own lifecycle event.
- **A rewire leaves no history — deliberately.** The prior `DependsOn` (or any
  other previous field value) is not recorded; the record states the plan as
  it stands. The change is observable where it happens: `EventGraphChanged` at
  the time and the tool-call transcript as the record of what changed and why.
  A per-thought version history would be a second store to keep in sync, for
  no reader.

```
  BEFORE — a root split: t1 created t2, the chain declares the rest

      ┌───────────────────────┐
      │ t1  root (running)    │   plan head: the creator is the root of
      │     creates t2        │   the split (ADR 0052 decision 8)
      └───────────┬───────────┘
                  │ implicit_dep   queue-owned creator edge (Metadata
                  │                ["implicit_dep"]): not writable, and
                  ▼                survives every rewire
      ┌───────────┐   declared   ┌───────────┐   declared   ┌───────────┐
      │    t2     │ ──────────▶  │    t3     │ ──────────▶  │    t4     │
      │  gather   │  depends_on  │ transform │  depends_on  │  publish  │
      └───────────┘              └───────────┘              └───────────┘

      DependsOn: t2=[t1] (implicit only)   t3=[t2]   t4=[t3]

  AFTER — t5 inserted between t2 and t3, and t3's prompt rewritten (reworked)

      ┌───────────────────────┐
      │ t1  root (running)    │
      └───────────┬───────────┘
                  │ implicit_dep   (unchanged by the rewire)
                  ▼
      ┌───────────┐   declared   ┌───────────┐   declared   ┌───────────┐
      │    t2     │ ──────────▶  │    t5     │ ──────────▶  │    t3     │
      │  gather   │  depends_on  │ normalize │  depends_on  │ transform │
      └───────────┘              │   (new)   │              │ prompt ↺  │
                                 └───────────┘              └─────┬─────┘
                                                                  │ declared
                                                                  ▼ depends_on
                                                            ┌───────────┐
                                                            │    t4     │
                                                            │  publish  │
                                                            └───────────┘

      DependsOn: t2=[t1]  t5=[t2]  t3=[t5]  t4=[t3]
      t3 keeps its id, record, transcript and result; only its explicit
      edge set and its prompt moved. The queue re-adds t2's implicit edge.
```

The in-process `InsertBetween(t3, t5)` produces that same graph atomically in
one lock. The model performs the same rework **stepwise** across turns, because
the second step needs the id the first call returned: `thoughts_create` the new
stage, then `thoughts_update` the downstream thought(s) — one entry or a batch.
Each call is independently valid, so the intermediate graph (new stage queued,
edge not yet moved) is a valid graph, and a batch covers the several-thought
edits whose ids the model already holds.

```
  THE UPDATE SEAM — one validated, locked mutation path

    thoughts_update tool            *thought.Queue (in-process callers)
    single: id + fields             Update(updates ...ThoughtUpdate)
    batch:  updates[]                    │   UpdateDependencies(id, deps)
         │  maps to ONE call             │   InsertBetween(downstream, t)
         └──────────────┬────────────────┘
                        ▼
    ┌──────────────────────────────────────────────────────────────┐
    │ Queue.Update — one q.mu hold, validate then commit           │
    │                                                              │
    │ 1  validate EVERY entry against the candidate graph          │
    │      id required and known (ErrThoughtNotFound) · duplicate  │
    │      id refused · status is not complete/cancelled (the      │
    │      record is immutable) · metadata keys are not            │
    │      origin/implicit_dep · lifecycle action legal for the    │
    │      current state · DependsOn checked by validateDepsIn +   │
    │      dependsOnCycleIn over depGraph (live graph + every      │
    │      proposed DependsOn as an overlay)                       │
    │      → any failure: return the error, no record touched      │
    │ 2  commit all entries                                        │
    │      DependsOn (explicit set + queue-owned implicit creator  │
    │      edge) · Priority · Prompt · Context · ContextAppend ·   │
    │      Metadata merge · UpdatedAt · markDirty (flusher, not    │
    │      syncSave) · action → park/resume/cancel/retry paths ·   │
    │      priority → sortPending; deps → settlePendingDependents  │
    │ 3  unlock, then emit                                         │
    │      EventGraphChanged per edited thought (detail names the  │
    │      change) + the lifecycle event of any action             │
    └──────────────────────────────────────────────────────────────┘
                        │
                        ▼
    plan close listens on EventGraphChanged (sweepAll): a rewire can
    succeed a plan with no completion event. Dedupe: verify-<planID>
    from the sorted sinks, and "a check depending on exactly the current
    sinks" — a pending superseded check is cancelled, a ran one kept.
```

**The model's surface is `thoughts_update`.** It is either the single form
(`id` plus fields) or the batch form (`updates`, an array of entries each
carrying `id` and the same fields) — never both — and the handler maps the
call onto one `Queue.Update` call, so a single edit is a one-entry batch and
any batch is all-or-nothing. `status` accepts `pause`, `resume`, `cancel` and
`retry`; `depends_on` is the full replacement explicit set (read the thought
first and pass every dependency to keep — `[]` clears); `prompt` and `context`
replace, `context_append` appends; `reason` pairs with a pause per entry. The
handler does not pre-validate dependencies: the queue's error naming the id
and the rule is surfaced as-is, so the door rules live in one place. A single
edit returns one thought view; a batch returns the updated views in entry
order, and a rejected batch reports that no changes were applied. `InsertBetween`
is not exposed as a tool, and `thoughts_create`'s chaining guidance points at
`thoughts_update` for rewiring a wrong stage rather than cancelling and
re-creating it.

## Pre-run planning

A thought plans itself as its **first step inside the thought**
([ADR 0052](../adr/0052-proactive-thought-planning.md)): before the model does
any work, a heuristic over the prompt reads the work's scope and intent and
estimates whether the task fits one thought or splits into children, and in
what shape. `planFirstStep` (`navi/planning.go`) runs from `runOne` before the
runner starts. There is **no planner model call and no "planning mode"**, and
the plan is expressed in records that already exist — child thoughts,
`DependsOn` edges, and metadata — never in a plan object; the graph is the plan.

- **The heuristic is pure and deterministic** (`thought.Assess`,
  `thought/planning.go`). It parses the prompt into separable units (list items
  when the prompt has a list, otherwise clauses split on `;` and sentence ends
  and on the sequencing word "then", otherwise the whole prompt), reads each
  unit's **access intent** from a small verb vocabulary (`read` / `write` /
  `execute`, else `unspecified`), and sizes the work against the **same
  ceilings the run uses**: prompt plus assembled tokens against
  `ContextBudget`, an estimated `2 × parts` turns against `MaxTurns`
  (`planningMaxTurns` is the agent's `DefaultMaxTurns` when `WithMaxTurns` is
  unset). The same prompt and ceilings always give the same assessment.
- **It defaults to running as itself.** A task that fits both ceilings is
  `self`, and a split needs a crossed ceiling — never a guess. When a ceiling is
  crossed the prompt's own structure picks the shape: parallel markers ("for
  each", "in parallel", "per file") with separable parts become
  `fan_out_fan_in` (branches plus a `join` stage depending on every branch);
  two or more ordered parts become a `chain` (each stage depending on the one
  before); an unsplittable remainder becomes `one_child` (a `continuation`).
  **There is no structural child cap**: the count is an estimate and the budget
  signals govern.
- **The parent's own request is checked first** (`authorizePlannedParent`): the
  origin principal must hold `Enqueue()` under the thought's mode session (ADR
  0022, ADR 0026). A refusal leaves the thought running as itself and records
  `plan_refused: parent` — per-call authorization still governs its tools, and
  nothing is scheduled the principal may not cause.
- **Each child is re-checked, not inherited alone** (`authorizePlannedChild`,
  ADR 0052 decision 2). A child inherits the parent's verified `Origin`,
  `OriginInfo`, lineage, mode, model and declared skills (`newPlannedChild` →
  `InheritFrom`, ADR 0022 decision 3); the per-child gate then evaluates the
  requesting principal narrowed by the child's mode session against three
  things: `Enqueue()` (may this child be scheduled at all),
  `validateModeSelection` (a mode may not exceed the principal's own policy),
  and a callable tool at the **stage's access class** (`planningAccess`:
  read → `AccessReadOnly`, write → `AccessWrite`, execute → `AccessExecute`; an
  `unspecified` intent and a navi with no declared tool impose nothing) within
  the child's mode surface (`modePermitsTool`, fail closed on an unknown mode).
  Authority does not decay by a hop, so a descendant cannot come to schedule or
  call what the origin principal could not.
- **A refused child is not enqueued, and chain stages downstream of it are
  skipped** rather than re-rooted or left joining nothing; refused stage labels
  are recorded (`plan_refused`: `chain:2/3`, `join(upstream refused)`), so a
  plan that fell short is legible rather than silently smaller.
- **Children go through the queue's own door** (`Enqueue` → `validateDeps`,
  ADR 0015 decision 5) with explicit stage `depends_on` edges resolved to the
  ids already created **plus the queue-owned `implicit_dep` creator edge**
  (NAVI-657, ADR 0052 decision 7), so a child is locked behind the parent until
  it completes and never starts before the parent's `stm_write` handoff exists.
  Ids are deterministic — `plan-<parent>-NN` — so a replay cannot duplicate a
  plan.
- **The assessment is recorded on the thought** (`recordPlanMetadata` → queue
  `MergeMetadata`): `plan_shape`, `plan_scope` (part count and each part's
  intent class), `plan_reason` (which ceiling was crossed, or why it fits),
  `plan_children` (ids in plan order) and `plan_refused`. A planned child also
  carries `plan_parent`, `plan_shape`, `plan_stage` (`chain:1/3`,
  `branch:2/4`, `join`, `continuation`) and `plan_intent`. The presence of
  `plan_shape` or `plan_parent` marks the thought as already planned, so a
  retry or resume is not re-planned and a planned child is not planned again;
  verification, memory-cleanup and conversation thoughts are never planned.
- **The parent is the plan's head, and the model may rewrite the plan.** When
  the first step split the thought, the runner appends a **plan-head note** to
  the thought's user turn naming the child ids: they wait for this thought to
  complete, so finish the unit, write the handoff with `stm_write` and complete
  rather than duplicate the children's work. The model stays the author of the
  work — each child's prompt, its skills, the shape and the count are its call,
  and as head it may refine or rewrite the plan through `thoughts_update`,
  `thoughts_create` and `thoughts_delete` on the mutable graph. The runtime
  owns the envelope: the heuristic, the gate, the ceilings, the implicit edge
  and ADR 0016 plan close. For a root split the creator counts as the plan's
  head, so a single-child split is a two-stage plan that can close and be
  verified (NAVI-679; see [The mutable graph](#the-mutable-graph) and
  [Closing a plan](#closing-a-plan)).

```
  PRE-RUN PLANNING — the thought's first step, before the model does any work
  (ADR 0052 decisions 1, 2 and 5). No planner model call, no planning mode,
  no plan object: the graph is the plan.

     prompt + assembled context               ceilings: MaxTurns, ContextBudget
                   │                                      │
                   └──────────────────┬───────────────────┘
                                      ▼
   ┌──────────────────────────────────────────────────────────────────────────┐
   │ thought.Assess — pure, deterministic (thought/planning.go)               │
   │   scope:   list items → clauses (";" / ".") → "then" parts               │
   │   intent:  verbs → read / write / execute / unspecified, per part        │
   │   size:    Prompt+Assembled vs ContextBudget · 2×parts turns vs MaxTurns │
   └──────────────────┬─────────────────────────────────┬─────────────────────┘
              fits both ceilings                   crosses a ceiling
                      │                                 │
                      ▼                                 ▼
          ┌────────────────────────┐       ┌──────────────────────────────────────┐
          │ shape: self            │       │ shape: the prompt's structure picks  │
          │ runs as itself         │       │  1 part            → one_child       │
          │ (uncertain → self)     │       │  2+ ordered parts  → chain           │
          └────────────────────────┘       │  parallel markers  → fan_out_fan_in  │
                                           └───────────────────┬──────────────────┘
                                                               │ split
                                                               ▼
                         ┌────────────────────────────────────────────────┐
                         │ authorizePlannedParent — the origin principal  │
                         │ must hold Enqueue() under the parent's mode    │
                         └─────────────────────────────────────┬──────────┘
                                                               │
                    refused ───────────────────────────────────┤
                    runs as itself;                            │ allowed
                    plan_refused: parent                       ▼
                                            ┌────────────────────────────────────────┐
                                            │ authorizePlannedChild                  │
                                            │ re-checked, not inherited alone:       │
                                            │   Enqueue() · mode selection ·         │
                                            │   a callable tool at the stage's       │
                                            │   access class (read/write/exec)       │
                                            │   within the child's mode (fail        │
                                            │   closed on an unknown mode)           │
                                            └──────────────────┬─────────────────────┘
                                                               │
                    refused ───────────────────────────────────┤
                    not enqueued; the                          │ allowed
                    stage is recorded in                       │
                    plan_refused, and its                      │
                    chain stages are skipped                   ▼
                                            ┌────────────────────────────────────────┐
                                            │ newPlannedChild                        │
                                            │   id plan-<parent>-NN                  │
                                            │   depends_on: stage deps               │
                                            │     + implicit_dep (the parent)        │
                                            │   inherits origin, lineage, mode,      │
                                            │     model and declared skills          │
                                            └──────────────────┬─────────────────────┘
                                                               ▼
                                                   Enqueue → validateDeps
                                                               │
                                                               ▼
                                         every child stays locked behind the
                                         parent until it completes
```

```
  THE SPLIT SHAPES — the heuristic's estimate, emitted in plan order; every
  child also carries the queue-owned implicit_dep creator edge (the plan head),
  so no child runs before the parent completes.

    chain (ordered parts)     fan_out_fan_in (branches + join)      one_child
    ┌──────────────┐          ┌──────────────────────────────┐      ┌──────────────┐
    │ head         │          │ head                         │      │ head         │
    └──────┬───────┘          └──────┬─────────────────┬─────┘      └──────┬───────┘
           │ implicit_dep            │ implicit_dep    │                   │ implicit_dep
           ▼                         ▼                 ▼                   ▼
    ┌──────────────┐          ┌──────────────┐  ┌──────────────┐    ┌──────────────┐
    │ chain:1/3    │          │ branch:1/2   │  │ branch:2/2   │    │ continuation │
    └──────┬───────┘          └──────┬───────┘  └──────┬───────┘    └──────────────┘
           │ depends_on              └───────────────┬─┘
    ┌──────▼───────┐                                 ▼  depends_on (all branches)
    │ chain:2/3    │                          ┌──────────────┐
    └──────┬───────┘                          │ join         │
           │ depends_on                       └──────────────┘
    ┌──────▼───────┐
    │ chain:3/3    │
    └──────────────┘

   ids: plan-<parent>-01, plan-<parent>-02, … in plan order; the parent's prompt names them
   metadata: plan_parent, plan_shape, plan_stage, plan_intent (+ implicit_dep)
```

## The mid-run pivot

A running thought that learns something new about the task, or finds a step
taking longer than expected, **pivots**: it rewrites the queue and its memory
to reflect what it learned, then moves on to the next thought
([ADR 0052](../adr/0052-proactive-thought-planning.md) decisions 3 and 4). The
trigger is **an explicit model decision — no runtime threshold pivots a
thought**. The runtime's part is the cue and the tool surface.

- **The budget notices are advisory input, not a control signal.** Two notices
  reach the LLM-facing messages and never mutate the thought or its transcript:
  `turnBudgetNotice` (`internal/agent/perturn.go`, a `PerTurnHook` firing on
  every provider round trip inside the last quarter of `MaxTurns`, reporting the
  fraction left) and `budgetNotice` (`internal/agent/budget.go`, injected once
  at 80% of `ContextBudget`). Both name the whole pivot path and say the
  decision is the model's: a pivot is a deliberate move-on, not a park and not a
  failure, and being cut off mid-step is.
- **The successor legibility floor is two writes.** A pivot that leaves neither
  is just a thought that stopped early: a **`stm_write` handoff** (short-term
  memory is the inter-thought carrier, ADR 0037) and **the child created as a
  dependent** — `thoughts_create` with `depends_on` naming what it continues, a
  prompt stating the next concrete step, and the skills it should load (ADR 0013
  decision 5). The runtime floor from ADR 0035 decision 3 — the mechanical
  handoff note left when a thought is stopped without writing one — stands
  underneath; the thought's own writes are the ceiling.
- **The rewire runs through the model's tool surface.** `thoughts_create` adds
  the new stage and returns the id the next call names; `thoughts_update`
  (single or batch) replaces the stage's whole explicit `depends_on` set and
  rewrites `prompt` or `context`; `thoughts_delete` removes a stage that is no
  longer needed — a pending, paused or awaiting-input record (a running thought
  is protected, `complete`/`cancelled` records are kept for inspection, and any
  dependents it still had fail as `deleted`). Each call is independently valid,
  so the stepwise rework leaves a valid graph between calls (see [The mutable
  graph](#the-mutable-graph)).
- **`complete` releases the successor.** A child created by a running thought
  carries the queue-owned `implicit_dep` creator edge (NAVI-657), so it runs
  only once the pivoting thought completes: the pivot costs a turn boundary,
  not the thought, and the successor reads the handoff the parent wrote.
- **Nothing forces a pivot.** The runtime does not park a thought, split it, or
  cancel its work on a notice, so a thought that should have pivoted may still
  grind to the cap — the judgement risk is the accepted price of the model
  keeping the call (ADR 0052 consequences), with ADR 0016's verification
  backstop behind it.

```
  THE MID-RUN PIVOT — the model's decision, cued by the budget notices
  (ADR 0052 decisions 3 and 4). No runtime threshold pivots a thought.

   ┌────────────────────────────────────────────────────────────────────────┐
   │ T (running) learns something new about the task, or a step is          │
   │ taking longer than expected                                            │
   └────────────────────────────────────┬───────────────────────────────────┘
                                        │ advisory cue only — text in the LLM messages,
                                        │ never a status change and never a forced stop:
                                        │ turnBudgetNotice   last quarter of MaxTurns
                                        │ budgetNotice       once at 80% of ContextBudget
                                        ▼
   ┌────────────────────────────────────────────────────────────────────────┐
   │ the model decides: pivot, or keep going                                │
   └────────────────────────────────────┬───────────────────────────────────┘
                                        │ pivot — a deliberate move-on, not a park,
                                        │ not a failure, not a grind to the cap
                                        ▼
   ┌────────────────────────────────────────────────────────────────────────┐
   │ the write path, through the tools the thought already has:             │
   │   1  stm_write        the handoff the successor reads                  │
   │   2  thoughts_create  dependent child: depends_on what it continues,   │
   │                       and the skills it should load                    │
   │   3  thoughts_update  rewire the queue — depends_on replaces the whole │
   │                       explicit set; prompt and context rewrite a stage │
   │   4  thoughts_delete  drop what is no longer needed                    │
   │   5  complete         finish this thought — the child is released      │
   └────────────────────────────────────┬───────────────────────────────────┘

                                        ▼
      ┌────────────────────────┐ implicit_dep ┌────────────────────────────────────┐
      │ T  complete            │─────────────▶│ successor runs once T is complete; │
      │ handoff written        │ releases it  │ the stm handoff is in the context  │
      └────────────────────────┘              │ it assembles with                  │
                                              └────────────────────────────────────┘

    no park, no cancel, no forced stop: a pivot costs a turn boundary, not the thought
```

## Closing a plan

A plan of thoughts is not finished when its last stage completes
([ADR 0016](../adr/0016-a-plan-closes-with-a-verification-thought.md)): it closes
with a **verification thought** that checks what the plan produced rather than
extending it. The gap was found in the first end-to-end multi-thought run, where
the model noticed an inaccuracy at the end of a stage and moved on.

- **Guidance owns the check's content.** `core_thoughts` tells the model to end a
  multi-stage plan with a verification thought — `depends_on` the stage it checks,
  metadata `role: verification` — and says what a check is: run the result, read
  it back, diff it. What "verified" means is task-specific, so only the model that
  did the work can write it.
- **The runtime owns the guarantee.** When a plan drains with no check behind it,
  the navi queues one (`WithPlanCloseCheck`, on by default; false turns the
  backstop off and leaves the guidance). The rule is mechanical: the plan is the
  dependency-connected component of the completed thought, every **stage** must be
  `complete` (a verification is a check, not a stage, so it does not count toward
  the plan's shape), a check never spawns another, and the synthesized check
  depends on the plan's **sinks** — released only once the whole plan drained,
  parallel branches included. Its id derives from those sinks, so a replayed event
  or a restart cannot queue a duplicate. A plan is already checked only when a
  verification depends on **exactly the current sinks**, so a plan staged one
  stage at a time — it drains between stages, another of the shapes the graph
  allows — is closed against the sinks it ends at and re-closed when it grows: the
  check for the earlier, smaller sink set is superseded and, if it has not
  started, cancelled first. A check that already ran is kept.
  A **memory cleanup** is excluded from BOTH the subject reading and the stage
  reading: it descends from the plan it tidied, so it is never the thought that
  closes a plan and never a stage of one. Both readings are in
  `navi/planclose.go`'s `closeOne`; in `navi/cleanup.go`'s `schedulePlanClosed`
  the stage filter is the load-bearing exclusion and its subject guard is
  defence-in-depth only (ADR 0039 decision 5). A **check's follow-up** — the one
  bounded follow-up a check may queue after finding a real gap — is **terminal**:
  the class is **inherited** from the dependency edges — a memoised, cycle-safe
  walk, so a thought depending on a follow-up is in the class too — never from
  model-supplied metadata; it is hence neither a plan stage nor ever closed over,
  and `navi/planning.go`'s `planFirstStep` does not plan it either (ADR 0016
  decision 3; see `../adr/0056-a-check-follow-up-is-terminal.md`).
- **Plan close has two triggers: completion and a graph change.** A rewire can
  make a plan succeed with no `EventCompleted` firing at all — removing a
  pending member from the component, or attaching an already-complete thought —
  so the close listener also sweeps on `EventGraphChanged` (`sweepAll`,
  re-evaluating every complete stage's plan, ADR 0051 decision 9). The
  deterministic `verify-<planID(sinks)>` id and the exact-sink-set dedupe keep
  the repeated signal from queueing a duplicate, and `complete`/`cancelled`
  records are immutable so a finished member's edges never move. For a root
  split the creator counts as the plan's head (ADR 0052 decision 8), so a
  single-child split is a two-stage plan that can close and be verified.
- **A check is identifiable.** `role: verification` on the thought record and a
  `V` flag in the portal row, so a plan's closing check reads as a check rather
  than as more work.
- **A failed plan is not closed.** A stage that fails fails its dependents
  (ADR 0015), and there is nothing verified to report.

## Context assembly

The thought queue **is** the context mechanism ([ADR 0013](../adr/0013-the-thought-queue-is-the-context-mechanism.md)). Context pressure is resolved by bounding thoughts and deferring work into follow-up thoughts, not by compacting a long conversation: a thought that approaches its budget finishes a coherent unit, writes what the next one needs into short-term memory, and queues follow-ups that declare which skills to load. A task too large for one thought becomes a plan of thoughts.

- **Assembly happens at thought creation**, not per turn. The composition root installs the assembler on its own thought queue (`Queue.SetAssembler`), so every enqueue path assembles once, at the door: a thought carries its assembled context (`Thought.Assembled`, persisted with the row) and the runner consumes it. A thought that cannot be assembled — an unknown declared skill — is rejected at `Enqueue`, not mid-run. The assembled context is truncated past the navi's budget with a reported marker, never silently. A conversation is likewise assembled once at creation: each later turn is a fresh run over the same `Assembled` system prompt with the accumulated `Context` appended to the prompt, never a re-assembly.
- **The deferral trigger is a notice, not a guess.** As a run approaches the thought's context budget (80% of `ContextBudget`) the agent loop injects one notice naming the pivot path — finish a coherent unit, write the handoff with `stm_write`, queue a dependent successor with `thoughts_create` declaring its skills, rewire with `thoughts_update`, delete with `thoughts_delete`, `complete`. There is no compaction to fall back on, so deferral is the only continuation, and the pivot is the model's decision — see [The mid-run pivot](#the-mid-run-pivot).
- **The memory tools are split by tier, not by operation.** Short-term memory (`stm_write`) is injected into every thought and so is a context cost paid by all future work; long-term memory (`ltm_write`/`ltm_search`/`ltm_read`/`ltm_prune`) is searched and never injected, so it may grow. The tier is in the tool NAME rather than a `scope` argument, which makes the choice legible at the call site and the wrong one unrepresentable — a caller cannot write an archive entry into the always-injected set, or a working-state note into an archive nothing reads ([memory.md](./memory.md)).
- **The assembled context is recorded with the thought** as its first transcript entry (index 0), so it is readable through the same contract as the rest of the transcript ([ADR 0011](../adr/0011-persistence-is-a-datastore-component.md)) and inspectable by any portal ([ADR 0012](../adr/0012-portals-attach-to-one-navi-stream.md)).
- **Everything that shapes context is a build-time declaration** — sources, auto-loaded skills, component-derived guidance. Runtime config may only narrow it. The reason is the threat model, not tidiness: if a prompt can reach the assembler, the assembler is an injection surface (see [security.md](./security.md)).
- **Skills are a menu, not a fetch.** All three loading paths can only select from the compiled-in set, so the worst case of a manipulated request is loading a skill the author already shipped.
- **Core skills ship with the component types**: authored prose for semantics plus a mechanical inventory derived from component metadata, so the model is never unaware of a capability the binary has. The generated set is bounded by the declared component types and kept compact — it is paid on every thought that loads it. Measured cost of the auto-loaded core set for a 7-tool navi: ~1600 tokens (pinned by `TestInventoryTokenCost`, which keeps it under a 1700-token ceiling — raised from 1500 by NAVI-723 so the pivot guidance can name the pause call).
- **Compaction is gone.** It was removed rather than kept as a fallback (NAVI-370); deferral replaces it.

## Memory wiring

Memory is assembled once, beside the tools, when the navi declares
`WithShortTermMemory()` ([memory.md](./memory.md), ADR 0053).

- **Both tiers are built over the navi's own service principal.**
  `assembleMemory` (`navi/runtime.go`) constructs `memory.Service` and
  `memory.LongTerm` with `navi:<name>` — the common bucket — as the service's
  `Subject`; every other partition is named by the acting subject each call
  supplies. Memory requires a bound datastore candidate; declaring it without
  one fails assembly.
- **The acting subject is resolved once per thought.** `Navi.actingSubject(t)`
  (`navi/access.go`) is `t.Origin` when non-zero, otherwise `navi:<name>` for
  system-originated work — the same rule `originActor` applies for tool
  authorization, so a memory call acts as the principal it was authorized as.
  `bindOptions` (`navi/registry.go`) puts it on `BaseCtx` beside the thought id
  (`thought.WithOrigin` / `thought.SubjectFromContext`), and the memory tool
  handlers read it from there — no tool schema takes a `subject` argument, and a
  missing subject fails closed (`memory.ErrNoSubject`).
- **Assembly injects that same subject.** `assemble.go` calls
  `shortMemory.Inject(n.actingSubject(t))`, so a thought's always-loaded block
  is the navi-wide bucket plus, when the principal has a partition, its own
  notes.
- **Budgets are per scope, applied per partition.**
  `WithShortTermMemoryBudget(scope, tokens)` is collected into
  `memory.Config.Budgets`, and the service measures `(scope, subject)`, so one
  principal's notes cannot consume another's room; the default is
  `memory.DefaultShortTermMemoryBudget` (2000). Only the always-loaded scopes
  (`user`, `session`) are gated — the map stores a scope budget, so a budget
  declared for a long-term scope is never consulted. There is no runtime-config
  YAML key for the budget: the reference navi template reads
  `NAVI_STM_SESSION_BUDGET` / `NAVI_STM_USER_BUDGET` in `main.go` and passes them
  to the SDK option.
- **The token counter is shared.** When a tokenizer is declared
  (`WithTokenizer`) it is the memory budget's counter, the same one assembly
  truncation and the deferral notice use; with none, the heuristic fallback
  applies.
- **Over budget is per partition, and the cleanup acts for that partition.**
  `Config.OnOverBudget` carries `memory.Partition{Scope, Subject}`; the cleanup
  scheduler keys and de-duplicates by that partition, synthesizes a `p1`
  cleanup thought whose id names the scope and subject
  (`cleanup-over-<scope>-<subject>`), and enqueues it with that subject as its
  `Origin`, so it can reach the partition it was scheduled for. The plan-closed
  cleanup likewise acts as the plan's originator (`actingSubject`).
  `memory.Service.Usage(scope, subject)` reports a partition's fill.
- **The object surface sees through the same rule.** The `memory` type declares
  `object.Scope{Field: "subject", Shared: ["navi:<name>"]}`
  (`navi/objecttypes.go`), so `List`/`Get` for a connection's actor read its own
  partition plus the common bucket, and any other row reads absent. One limit
  to know: the live delta window is shared and not row-scoped, so a
  short-term-memory mutation still publishes its fields to every connection
  watching deltas.

## Modes

A mode is a named capability profile selected per thought:

```go
type Mode struct {
    Name        string
    Tools       []string          // active subset; empty = all
    Permissions PermissionPolicy
    Model       string            // optional
    Prompt      string            // optional fragment
}
```

The runner resolves the tool surface, permission ceiling, and model from the
thought's mode. Modes compose with per-thought provider/model overrides. A mode
can only restrict relative to the compiled policy — never escalate (ADR 0006).

## Models and providers

- The navi declares a set of models at build time; one default (ADR 0009).
- Runtime config sets the active default, endpoints, and credential references.
- A built-in `model_list` tool exposes the available set to the agent.
- A thought selects provider/model per run; unknown names fail the thought with
  a clear error (no silent fallback).
- Fallback chains and retry remain at the provider-config layer.

## Connectors and portals

Both are lifecycle components attached to a navi with a Deps interface:

```go
type Connector interface {
    Start(ctx context.Context, deps Deps) error
    Stop() error
}

type Portal interface {
    Start(ctx context.Context, deps Deps) error
    Stop() error
    Attach(who principal.Ref) error
    Steer(who principal.Ref, thoughtID, message string) error
    // ... Pause / Resume / Cancel / Enqueue
}

type Deps struct {
    // ThoughtSystem is the queue handle. It also carries each thought's
    // transcript, live and historical, so a portal reads a conversation
    // without a session handle and without knowing the backend (ADR 0011).
    ThoughtSystem thought.ThoughtSystem
    Model         model.Registry
    // Observation is the bounded, cursor-ed view of queue lifecycle and
    // running-agent events (NAVI-352). portal.Deps carries it; a portal
    // renders a running thought's output from this alone.
    Observation   portal.Observer
    // Objects is the typed-object surface (ADR 0017): the navi's own
    // aggregates and any component types it exposes, read through the
    // descriptor, mutated through declared actions, and kept current by
    // object deltas.
    Objects       object.Surface
    Log           *slog.Logger
}
```

`Deps` is a **lifecycle argument, not a constructor input**. The composition
root cannot supply it any earlier: a navi declares its collections first and
only assembles them in `Run`, so a component constructed before `Run` has
nothing to receive. Threading it through `Start` keeps constructors config-only
(`connector.Discord(connector.Config{...})`) and keeps these packages free of
any `navi` import (ADR 0004 rule 1). A portal needs the handles for the same
reason a connector does — observation arrives through `Deps.Observation`, a
bounded subscription a slow surface drains (and may fall behind) without ever
slowing the queue.

**A component's failed `Start` is logged and does not take the run down.** A
connector or portal that cannot start is auxiliary to the queue: `serve` logs
the failure and keeps serving the components that did start, rather than
aborting a run that could still process work. A component whose `Start` failed
must release whatever it acquired before failing, and `Stop` is not called for
it (the `Start`/`Stop` convention on the interfaces). The one-assembly design
made this the contract — the retired `internal/daemon`'s `startConnectors`
documented it verbatim — and it has already regressed silently once, when the
composition root replaced that path and the rule lived only in a comment on
the code being deleted. It is stated here so it cannot regress a third time;
surfacing a degraded door to an operator is the companion view (NAVI-329).

- **Connectors** are **bidirectional service integrations** ([ADR 0014](../adr/0014-connectors-are-bidirectional-service-integrations.md)). Inbound, they turn external stimuli into thoughts and manage their lifecycles (spawn/attach/route) — how a service gets the navi's attention. Outbound, they supply the tools that let the navi act on that service: egress tools (`github_issue_reply`, `discord_send`) close over the connector's live client and are added **explicitly** by the author via `connector.SendTool()` — never auto-registered, so the capability surface stays visible in `main.go`. The mechanism is contract-pure: `SendTool` builds an ordinary `tool.Tool` and references only the `tool` package, so an out-of-repo connector author inherits no implementation dependency (ADR 0020). Lifecycle gating is structural rather than a rule each author remembers — the connector publishes its client into a `connector.Live[C]` handle in `Start` and clears it in `Stop`, and a call outside that window returns `connector.ErrNotStarted` instead of dereferencing a nil client. Both halves share one connection, config, and credential. There is no generic egress payload: what is sent is service-specific. Role separation between navis is therefore **structural** — a function of which components and tools exist, not of what a prompt says. `connector/github` is the worked example — wired into the `navi-code` template, where the tool is added explicitly and the credential is an environment reference. A credential may be static (a reference resolved per call), read from the developer's `gh` login, or **minted**: `github.AppInstallation` signs an RS256 JWT with the app's private key and exchanges it for an installation token, caching and re-minting it — before the hour is up and on a 401 — so the token is never per-call (ADR 0020 decision 8). Its inbound half is the build-time subscription declaration and the poll loop (ADR 0023): a declared event becomes a thought, deduped so a redelivery does not spawn a second one. The polling binding is durable and bounded rather than best-effort: it follows the provider's `Link` pagination so a burst larger than one page is not truncated, persists each subscription's watermark beside the seen-set so a restart resumes from the last successful poll instead of a fixed lookback window, advances that watermark only after a fully successful cycle (a failed fetch or enqueue is re-read and retried, never dropped), treats a duplicate thought id as already-handled rather than retrying it every poll, matches a mention on a word boundary while ignoring code and quoted text, and ignores events the connector's own login authored so its egress cannot loop back as ingress. `connector/huly` carries the same inbound binding — a build-time subscription over the same persisted seen-set and per-subscription watermark, the same success-only advance and duplicate-id handling, and the same self-filter (an event authored by the connector's own Huly account) — paging by the sort key (`createdOn`, `modifiedOn`) because Huly's `find-all` has no offset or `Link` header, and reading a mention from the ProseMirror node's person id while ignoring code and quoted markup.

The **webhook binding** is the reachable-endpoint transport alongside polling (ADR 0029). The navi owns **one** webhook listener — one address, one certificate, one exposure — declared with `navi.WithWebhooks(addr)` (`--webhook-addr` / `webhook_addr`), and a **router** it hands to connectors through `connector.Deps.Webhooks`; a connector declares only its **route** and the handler that serves it, registering at `Start` and removing at `Stop`. The router is deliberately dumb — it maps a path to a handler and never parses, verifies, or interprets a payload — so it stays plumbing rather than a generic provider dispatcher, and the portal surface is not the webhook surface: a webhook never reaches a portal or object route, and a portal credential can never satisfy one. `connector.Router` is the default implementation and a navi that declares no listener hands connectors a nil router, so a connector with a webhook binding fails `Start` naming that rather than silently serving nothing. The binding itself is `github`'s: a **signature is verified over the raw body before any field is parsed** (HMAC-SHA256, constant time, over an **array** of secret references so a rotation can overlap), a binding whose secret cannot be resolved **refuses every delivery** rather than accepting unverified input — inert, not fatal — the body is bounded before it is read, and the acknowledgement is provider-correct (202 accepted/duplicate/ignored, 401 bad signature, 405 non-POST, 413 oversized, 429 shed, 400 malformed, 5xx only when a retry is the right answer). Dedupe keys the **same persisted seen-set** on the **same normalized event identity** the poll loop computes, so the two transports dedupe against each other and a redelivery is acknowledged without spawning a second thought; the provider's delivery id is recorded in the events log rather than used as the key. Every delivery passes the one router, which is what makes that log a single non-bypassable record (structured log lines now; the browsable object type is NAVI-433), and the navi rate-limits per source and per route, shedding rather than queueing.
- **Portals** are human-facing; they list, schedule, and steer, and stream the
  same queue and running-agent events a connector can observe — through
  `Deps.Observation`, whose bounded mailboxes keep a slow front-end from
  stalling the queue (NAVI-352). A portal also reads a thought's full
  conversation — live and historical — through `Deps.ThoughtSystem`, so attach
  and restart show what happened rather than only what happened next
  (ADR 0011). The portal path is one unified stream per portal, with access
  scoped by IAM rather than by separate read and write surfaces (ADR 0019).
- The SDK ships an HTTP **`portal/gateway`** component: a `portal.Portal`
  that frames the unified portal stream over HTTP — `GET /portal/stream` is
  the SSE downstream (the bounded opening snapshot, observation events, and
  object deltas) and `POST /portal/stream` is the upstream Surface call
  channel — and delegates authorization to the control portal (the `Hub`), so
  there is one authorization path and a remote front-end attaches through the
  same interface as every other portal. The object routes remain as a
  convenience API for non-portal clients (`GET /{type}`, `GET /{type}/{id}`,
  `GET /{type}/{id}/{detail}`, `POST /{type}/{id}/{action}`, plus `GET
  /_types`), as does `POST /portal/control` (which `navi enqueue` uses);
  `gateway.Client` is a stream client that implements both `object.Surface`
  and `portal.Stream`, so a remote portal reads the same objects an
  in-process one does. The TUI is likewise a public `portal.Portal` component
  built from `Deps`, registered by the reference navi through `n.Portals`,
  and its remote transport *is* the `gateway.Client`. The object-route wire
  framing is ADR 0018; the stream's is ADR 0019.
- **Control** is an interface capability too: `portal.Control` authorizes
  attach/control through a `portal.Authorizer` and applies the actions
  through the thought system it receives at `Start`. The gateway delegates
  to it, so a remote front-end can queue, steer, and manage thoughts in
  another process. Its conversation-end and turn-stop capabilities are
  optional interfaces (`portal.ConversationEnder`, `portal.TurnStopper`) so
  a `Portal` implementation that does not offer them still satisfies the
  interface; the gateway delegates both from `/portal/control`.

The composition root package is named `navi`; connectors and portals never
import it — they depend only on the component packages.

## Typed objects

A portal renders objects, not aggregates (ADR 0017). The navi exposes its own
aggregates as **types** by default — `thought` (with a bounded `transcript`
detail), `entry`, `memory` — and a component's type is registered by the navi
that wires it, reading through the same view the component was bound to (the
reference navi exposes `todo` and `note` over the stateful view its tools
share). `portal.Deps.Objects` is the `object.Surface` a portal consumes:

```
Types() ([]Type, error)           — the descriptor set (a stream can fail)
List / Get / Detail               — the read path: descriptor-enforced,
                                    RAM-first, bounded pages with a cursor
Act(type, id, action, args)       — the write path: a declared action
Watch(after) ([]Delta, int, bool, error)
                                  — the live path: deltas since a cursor
```

The surface enforces the descriptor rather than trusting the portal: an
undeclared field is dropped, a page is bounded, and a field marked
**sensitive** is included only when the acting principal holds
`read:<type>.<field>` — a `read:<type>` grant deliberately does not cover it, so
projection is **principal-aware** and sensitivity is a grant rather than a
static omission for everyone (ADR 0022 decision 7, ADR 0025). A field the
principal may not read is absent, never null. A delta never carries a sensitive
field: the live window is shared by every connection (ADR 0025 decision 4).
Which **rows** a principal sees is a third layer: a type may declare a `Scope`
(a named field that must equal the acting principal's reference), which the
surface ANDs into the caller's query — the scope wins, so a caller narrows but
never widens — and the provider applies **before paging**, so a page stays full
(ADR 0028). A scoped-out row reads as absent, not refused. An in-process portal
and the gateway's remote binding are two bindings of the same contract, so a
portal is written once.

**Actions.** A type declares its actions — a thought steers, responds, stops,
ends, pauses, resumes, cancels, bumps, and retries (`respond` wakes an awaiting
conversation through `Queue.Respond`; `stop` is the active-cancel gesture on a
running thought through `Queue.Stop`; `end` is the explicit portal close
through `Queue.CloseAwaiting`, Confirm-gated and bound to `awaiting_input`); a
todo completes, starts, and removes; a note removes — with optional JSON-Schema
arguments. `Act` resolves the type and the
action, then **authorizes before validating** (a caller who may not act learns
nothing about the arguments), validates through the tool registry's schema
checker (an action is checked by the same machinery a tool call is), and only
then delegates to the type's registered handler, which mutates through the view
the type was bound to. Authorization is **fail-closed** and shares the control
portal's authorizer: reads authorize `read:<type>` (a detail as its own type)
and actions authorize `act:<type>.<action>` as the surface's **actor** — the
principal the navi resolved plus the request facts the binding supplied. The
default actor is the in-process console; `portal.Scoper` lets a network binding
re-scope the surface to the connection's verified principal before every read
and action, so the surface no longer acts as one declared principal for every
connection (ADR 0022 decision 1). `navi.WithObjectAuthorizer` remains as an
explicit dev/test override. A refusal carries the engine's reason, so it is
loud at the call site.

**Deltas.** `Watch` is the live path: the surface translates the existing
observation fanout — it does not add a second one — into `object.Delta`. A
queue lifecycle transition is a thought `update` carrying the same projection a
`Get` would (a removal is a `delete`; a persist failure is not an object
change); streaming agent content and tool input/output are `append`s to the
thought's `transcript` detail; a persisted short-term-memory mutation is a
memory create/update/delete; and a mutation the surface performed publishes the
resulting state. Deltas land in a bounded, cursor-ed `object.DeltaWindow`
(shared by the in-process surface and the gateway's stream binding, so the two
cannot drift): a slow consumer drops the oldest and is told it has a gap,
never slowing a producer. A consumer is **woken** rather than polling — the
surface exposes `object.Notifier` (`Notify() <-chan struct{}`), and the
observation mailbox exposes `portal.Waker` — so an idle portal is not blind.
A portal therefore keeps its objects current without knowing queue or agent
event kinds.

**The remote binding.** `gateway.Client` opens the unified stream once
(`GET /portal/stream`) and issues Surface calls on the same endpoint's POST
channel, so a portal written against the surface runs in-process or remotely
without a second code path. Every stream is authorized on the fail-closed
`Attach` path, and actions are additionally authorized by the surface itself,
so the gateway never decides who may act. Reads are bounded (the surface's
page cap, not the caller's limit, is what bounds them), and the framing —
routes, bodies, and error mapping — is ADR 0018. The stream's opening snapshot
carries the descriptors and one bounded page per declared type, so a remote
portal renders from the first frame instead of racing an asynchronous fetch;
the delta cursor is captured before the pages are read, so a change during the
snapshot replays as a delta rather than being lost. A reconnecting client
resumes from its cursors (`from`, `events`); a reported gap forces a fresh
snapshot. `Types()` and `Watch()` return errors, so a broken stream is never
reported as "no changes" (ADR 0019 decision 8).

**Portals.** `portal/view` is the framework-agnostic half of a portal: it
resolves a type's descriptor into view models — a list's columns and
kind-formatted cells, a detail's ordered sections, a detail collection as chat
turns, a board's groups, a relation graph — and nothing in it renders, so the
same model feeds a terminal UI, a web UI, and a test. A portal implements each
view kind once, and a new type needs no new screen. The in-process TUI is the
first consumer: its list is descriptor-driven with a live overlay for state the
descriptor does not carry, `t` switches between exposed types, `enter` opens a
conversation or a detail view, and the action keys dispatch through
`Surface.Act`. Its conversation is the thought's `transcript` detail, which is
also why the remote path renders the same thing — reading the queue through the
surface replaced the old remote-only snapshot entirely.

**Transport is a separate axis.** Where a portal's state lives (in-process, a
streaming HTTP binding, a socket) is chosen once at the navi level; the CLI role
(`host` / `connect`) and the connection's identity are different questions. A
remote connection is **authenticated before it reaches any surface**: the client
presents a credential (`Authorization: Bearer <oidc-token>` for a human, or a
`Navi-Ed25519` signed request for a service), the navi resolves it through its
declared trust sources, and the portal acts on the verified principal or a
refusal — a portal never decides whether a credential is valid and never
evaluates policy (ADR 0021 decisions 6–8, ADR 0022 decision 8). The in-process
console is the exception by construction: it is the binary the operator is
sitting at, with no transport, so it presents no credential and does not come
through the seam at all. That is a statement about its **input channel**, not
about being in-process — a portal whose input is ambient (a room microphone, a
sensor) must authenticate as a real principal like any other. The
portal path is the unified stream (ADR 0019): one stream per portal carrying
the opening snapshot, observation events, object deltas, and control results,
with SSE + POST as the first remote binding and a socket only when a named
consumer needs a low-latency upstream. Both bindings **push**: the TUI's pump
(`tui.Pump`) is woken by the mailbox and hands batches to Bubble Tea's
`Program.Send`, so the 150 ms active / 1 s idle poll cadences are gone and an
idle portal is never blind. A slow UI loses only its own events (bounded,
drop-oldest mailbox) and reports a gap rather than stalling the queue.

## Observability

Two doors report how a running navi is doing; both are components, not
host-only plumbing.

- **Metrics** — `connector/metrics` is a `connector.Connector` that wires the
  Prometheus collector to the thought system and serves the `opennavi_*` text
  exposition at `/metrics` (pure Go — no OTel SDK, no `client_golang`). The
  reference navi declares it when a listen address is configured: the
  `--metrics-addr` flag or the runtime YAML's `metrics_addr` (the flag wins
  per the merge chain), so the address is the only switch. Gauges are seeded
  from a queue snapshot at wire time, so crash-recovered thoughts are visible
  at the first scrape.
- **Connector health** — the one-assembly design makes a connector's failed
  `Start` non-fatal: a headless run without a free metrics or portal port
  still processes work. `serve` records each door's start-time state (`ok`, or
  `failed` with the reason; `disabled` is supplied by the host for an
  undeclared door) and hands the view to a `navi.HealthRecorder`. The
  reference navi persists it beside the database, so `navi health` reports a
  degraded listener without reading logs.

## Agent and tools

Each thought run resolves an agent run: mode-selected tool surface → registry
active set → bridge into the executor. The registry owns metadata, validation,
active-set membership, and dispatch; the executor owns concurrency and timeout
envelopes. Session state (messages, checkpoints), stateful tool state (todo,
note), and the memory tiers all persist through the selected `Datastores` backend,
which is not on the read path: the run reads and writes RAM, and the backend
catches up asynchronously through one ordered writer (ADR 0011). Memory
requires a configured store — there is no volatile-memory mode.

## Related

- [overview.md](./overview.md) — package map and boundaries
- [security.md](./security.md) — permission ceiling and omission
- [extension-model.md](./extension-model.md) — third-party components
- [ADR 0011](../adr/0011-persistence-is-a-datastore-component.md) — datastores, RAM-first persistence
- [ADR 0012](../adr/0012-portals-attach-to-one-navi-stream.md) — the portal stream and IAM scoping (superseded by 0019)
- [ADR 0013](../adr/0013-the-thought-queue-is-the-context-mechanism.md) — context assembly, skills, and why the queue is the context limit
- [ADR 0014](../adr/0014-connectors-are-bidirectional-service-integrations.md) — connectors and connector-owned egress
- [ADR 0017](../adr/0017-navi-state-as-typed-objects.md) — typed objects, actions, and live deltas
- [ADR 0018](../adr/0018-object-surface-http-framing.md) — the object surface's HTTP framing
- [ADR 0019](../adr/0019-portal-transport-bindings.md) — portal transport bindings and the unified stream
- [ADR 0050](../adr/0050-foreground-thoughts.md) — foreground thoughts, the `awaiting_input` conversation lifecycle, and the slot/reservation model
- [ADR 0051](../adr/0051-dynamic-thought-graph-mutation.md) — the mutable thought graph and the one update seam
- [ADR 0052](../adr/0052-proactive-thought-planning.md) — pre-run planning, the per-child policy gate, and the mid-run pivot
- [rewrite-plan.md](./rewrite-plan.md) — migration milestones