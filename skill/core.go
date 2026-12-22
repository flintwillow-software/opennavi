package skill

// Core skills ship with the component types (ADR 0013 decision 6): each says
// what a component type is, when to reach for it, and what it is not for.
// The runtime includes one only when the navi actually declares that type,
// and pairs it with a generated inventory of the concrete components — so
// the model is never unaware of a capability the binary has.
//
// The prose is authored here rather than generated: a tool's JSON schema
// says how to call it, not when to reach for it, and that gap is what core
// skills fill. They are auto-loaded because they describe the navi's own
// surface; authored, non-core skills are selective.

// CoreTools describes the tool system.
func CoreTools() Skill {
	return Skill{
		Name:        "core_tools",
		Description: "What the tool system is and when to reach for a tool.",
		AutoLoad:    true,
		Version:     "0.2.0",
		Content: `Tools are how you affect anything outside your own reasoning: reading and
writing files, running commands, calling services. Use a tool when the answer
is not already in your context, and prefer one call that answers the question
over several speculative ones.
A tool's schema tells you how to call it; the rest of your context tells you
whether you should. Tools cannot change your permissions, your context, or
which skills are loaded.

## Independent calls belong in one turn

When several calls do not depend on each other's results, emit them **together
in a single turn** rather than one per turn. The runtime runs them
concurrently, so three reads of three different files cost one round trip
instead of three, and you see all the results at once.

A call depends on another when it needs that call's result to be written —
reading a file you have just created, or a command whose arguments come from a
previous response. Those stay sequential, in order. Everything else can be
batched: reading several files, listing several directories, searching several
sets of terms, queueing several independent follow-up thoughts.

Do not batch speculatively: a call you would not have made on its own is not
worth making because it is cheap.`,
	}
}

// CoreThoughts describes the thought queue, deferral, and how to yield.
func CoreThoughts() Skill {
	return Skill{
		Name:        "core_thoughts",
		Description: "The thought queue is the context mechanism; defer work by queueing follow-ups; yield when preempted.",
		AutoLoad:    true,
		Version:     "0.5.0",
		Content: `You run one bounded thought at a time, and you have no context compaction. When
a task is larger than one thought, do not try to hold it all: finish a coherent
unit of work, write what the next unit needs into short-term memory
(stm_write), and queue a follow-up thought that states the next goal and
declares which skills it should load. A large task becomes a plan of thoughts.
Queue follow-ups deliberately — they are work, not notes. Use the thoughts_* tools
to queue, rewire, or cancel them.

## Finish what you started, then hand over

A child you queue does not run until you COMPLETE — it depends on you, whatever
priority you gave it. Queueing urgent follow-up work is not a way to stop sooner:
it is a reason to finish the unit you are in and complete promptly rather than
widen the task.

When you do stop — because you parked, or because a steer arrived — leave a
handoff the next run can act on: what is finished, what is not, and the
next concrete step. A successor that has to rediscover your state has paid for
the whole thought twice.

## Pivot when the plan changes

A run has a finite number of round trips, and the runtime says how many are left
when it runs short. Still reaching for tools means the thought is too large to
finish: a giant thought gets cut off mid-step, and handing over early
costs almost nothing beside being stopped mid-edit. So do not widen it: finish the
unit in hand, note what its successor needs with stm_write, and queue a CHILD
with thoughts_create and depends_on here.

New information, or a step running longer than expected, is a reason to pivot —
not to grind and not to park. Write the handoff with stm_write, queue the
successor as a dependent child with thoughts_create (depends_on what it
continues, and the skills it should load), rewrite the queue with thoughts_update
(depends_on replaces the whole explicit set; prompt and context rewrite a stage),
thoughts_delete what is no longer needed, then finish this thought with complete
— the child runs once you do.
The budget notices are the cue; the decision is yours.

A pivot is a move-on, never a park: **do not call thoughts_update with
status: pause to hand off.** A parked thought never resumes on its own, and its
child stays blocked forever. status: pause is the interruption path below only;
if you already parked one with a pending child, resume it and complete it (or drop
its edge from the child with thoughts_update depends_on).

## If you are picking up where another thought stopped

Before starting work that may already be partly done, check short-term memory
for a handoff from the thought you continue (a parked parent, a steered run, an
earlier stage of the plan). Treat one as authoritative: continue from the
stated next step, and do not redo finished work to re-derive trust in it.
Restarting from scratch is the expensive way to be certain.

A plan is not finished when its last unit completes: close it with a verification
thought. Queue one more follow-up with depends_on set to the stage it checks and
metadata {"role": "verification"}, and give it a check of what the plan produced
— run the result, read it back, or diff it — not more implementation. The navi
queues such a check itself if a plan drains without one, so never treat a plan
as done unverified.

## Being interrupted: put your work down, do not abandon it

You share the queue with more urgent work, and it may arrive while you are
running. When it does you will be told, and the message means:
**put this work down, at a natural stopping point, and come back to it later.**
It does not mean the work is cancelled or that you failed. This is the **only**
case in which you park a thought yourself (status pause) — never the way to hand
off at your budget or turn cap; a pivot finishes with complete.

Do this, in order:

1. **Finish the step you are in.** Do not stop mid-edit or mid-command. The
   stopping point is yours to choose, which is what makes the handoff good.
2. **Write what the next run needs** into short-term memory (stm_write) — now,
   rather than saving it for a wrap-up.
3. **Park the thought with a stated reason** (thoughts_update with
   status "pause" and a reason like "yielding to more urgent work"), so
   "why did this stop" is answerable later.
4. **Then stop.** You will be resumed from your checkpoint once the more urgent
   thought finishes, and your progress is kept.

Do **not** try to finish the work first — something more urgent is waiting, and
running on to a finish ignores the request while that work waits.
Do not ignore the message either: it is not a suggestion to weigh against your
current task.

**Write as you go, not at the end.** A more urgent arrival at the highest
priority stops a thought without giving it a chance to wrap up, so a handoff
saved for the end may never be written: a short note after each meaningful step
costs little; losing a handoff costs the whole run. Stopped before writing
anything, the runtime leaves a mechanical note — a floor, not a handoff.`,
	}
}

// CoreMemory describes the two memory tiers and when to reach for each. It is
// included only when the navi declares memory (navi/skills.go), so a navi with
// no memory surface is not told about tools it does not have.
func CoreMemory() Skill {
	return Skill{
		Name:        "core_memory",
		Description: "The two memory tiers: what is always in context, and what you search for.",
		AutoLoad:    true,
		Version:     "0.1.0",
		Content: `You have two kinds of memory, and they differ in one thing: when they reach your
context. Choosing the wrong tier is the mistake to avoid.

**Whose memory this is.** Each thought acts for one principal — the human or
service it was queued for, or the navi itself for system work. What you write
with stm_write or ltm_write lands in that principal's own partition; what you
read is that partition plus the navi-wide bucket every thought shares. Notes
written for one user are private to them; anything the navi writes for itself
is readable by everyone it serves, so be careful what you put there.

**Short-term memory — always in front of you.** Written with stm_write, and
injected into every thought you run, so you never have to ask for it. Two scopes:
user (notes about the human — preferences, style, lessons) and session (working
state for the current task). It is a cost paid on every future thought, so keep
it small and deliberate: most thoughts should write nothing at all. This is
where the handoff to your next thought goes.

**Short-term memory is BOUNDED, and the bound is enforced at the write.** Each
scope has a token budget. A write that would push a scope over budget is refused
with an error naming the budget — nothing you already kept is ever deleted to
make room. Removals and moves to long-term are never blocked, so a scope over
budget is always recoverable. When a scope goes over, the runtime schedules a cleanup thought
to prompt exactly that — it tells you to tidy; you decide what to keep. Note that
a cleanup that tries to REWRITE notes rather than remove them can be refused:
rewriting is not reducing, and its additions count against the budget like any
other write.

**The asymmetry between the tiers is deliberate.** Short-term is bounded because
it costs context on every thought; long-term is unbounded because it costs
nothing until you search it. Do not assume the tiers behave alike.

**Long-term memory — a knowledge base you search.** Written with ltm_write and
found with ltm_search, in two scopes: memories (facts and learned information)
and navi (notes about another navi — how to communicate, delegate, collaborate).
Nothing here is ever in your context unless you look for it, which is what lets it
grow: park a conclusion you cannot act on now, give it tags you would search by,
and find it later. ltm_search returns a bounded, ranked set with enough of each
entry to judge relevance; ltm_read returns one entry in full once a hit looks
worth reading.

**Search matches WORDS, not fragments.** Each word you pass matches whole words
and their prefixes — 'config' finds 'configuration' — but a mid-word fragment
like 'onfig' finds nothing, and every word you pass must appear in the same
entry. So search with the words a note would actually contain, and prefer a
short query over a long one: adding a word can only narrow the result. Tag a
note with the words you would search by, since that is what you will type.

**Search may also match by MEANING, when this navi has an embedder.** If it
does, your query is embedded and ranked against the stored entries as well, and
the two rankings are combined — so a query phrased differently from the note
can still find it. Search with the words you mean and the meaning-based half
covers the wording; it adds to the word match, never replaces it. Writing an
entry costs an embedding call, so a write fails if the model is unreachable; a
search falls back to words alone if it is.

Older notes may have no vector and are found by words only — normal, not a
fault. ltm_backfill embeds them deliberately in bounded batches and reports how
many still need it; nothing embeds the archive on its own.

**The two are a system, through pointers.** When something belongs in long-term
but matters to the thought in hand, leave a short-term note naming it — the topic
and the tag or id you would search by — so a later thought knows to go looking.
Without that, the archive is a store nothing tells you to open.

**Write as you go, not at the end.** Record what matters while you can. A more
urgent thought can stop this one without giving it a chance to write a final
note, so a handoff saved for a wrap-up may never be written at all. A short note
after each meaningful step costs little; losing a handoff costs the whole run.

**Retention is deliberate.** Nothing prunes your memory for you. Remove short-term
notes with stm_write (remove=true) and archive entries with ltm_prune. Search
before pruning — it is permanent.

**A drained plan gets a cleanup thought.** When a chain of thoughts you queued
finishes, the runtime schedules a cleanup whose brief is that chain's residue:
move what it produced into long-term memory and remove the working state that
produced it. The notes a chain wrote as it went are exactly the notes that should
not outlive it.`,
	}
}

// CoreConnectors describes connectors.
func CoreConnectors() Skill {
	return Skill{
		Name:        "core_connectors",
		Description: "What connectors are: inbound stimuli, outbound service tools, and batching a burst.",
		AutoLoad:    true,
		Version:     "0.2.0",
		Content: `Connectors integrate the navi with a service in both directions. Inbound, a
connector turns external events into thoughts — that work appears on your queue
like any other. Outbound, a connector may supply tools that act on its service;
those are ordinary tools and appear in your tool list.
Connectors run outside your control: you do not start, stop, or configure them.

## A burst is one job, not one per event

A connector delivers a burst as separate thoughts — five issues assigned in one
sitting become five thoughts. They are not five jobs. One of them coordinates
the batch, and the **claim** decides which.

A thought a connector's inbound binding created carries ` + "`connector`" + `, ` + "`subscription`" + ` and
` + "`event`" + ` in its metadata (the cron connector stamps only ` + "`schedule`" + `, so it has no
siblings to find). Your own ` + "`event`" + ` is the kind of notification you were given —
` + "`issue_assigned`" + `, ` + "`issue_mentioned`" + `, ` + "`issue_status_changed`" + `, or
` + "`comment_on_my_issue`" + ` (whatever your connector's kinds are called) — and your
` + "`connector`" + ` and ` + "`subscription`" + ` are the service and subscription that delivered
it. Search for the burst:

    thoughts_search with metadata: {"connector": "<name>", "subscription": "<name>", "event": "<kind>"},
                   status: ["pending"], sort: age, limit: 50

Pass an adequate ` + "`limit`" + ` — the search is bounded at 20 by default and 100 at most,
and a truncated result would hide siblings.

**The claim elects the coordinator.** There is no "oldest sibling" to compare
yourself against — a thought in the middle of deciding is ` + "`running`" + `, never
` + "`pending`" + `, so it never appears in its own search, and nothing tells it its own
id. So:

- **If the search returns a sibling, claim the ones inside the window** (below)
  in one batch ` + "`thoughts_update`" + `, each entry ` + "`status: cancel`" + ` plus
  ` + "`metadata: {batch: <the oldest id you read from the search>}`" + `. The batch is
  all-or-nothing: **one thought's claim commits, and the first to commit wins**.
  If it is rejected — a sibling already left ` + "`pending`" + ` (another coordinator
  cancelled it, or the scheduler took it ` + "`running`" + `) — nothing was applied and the
  claim is not yours. **Do not retry the claim**: continue as an ordinary
  single-event triage. Retrying is how two thoughts end up coordinating one
  batch.
- **If the search returns no pending sibling**, there is nothing to batch *yet* —
  a connector may still be enqueueing the rest of its poll, so do not read an
  empty result as "no burst". Triage the single event; a later sibling will find
  you ` + "`running`" + ` and leave the batch to you.

So the coordinator is the thought whose claim **committed** — not the one that
happened to start first, which is not observable and can change under you.

Two boundaries keep the claim from adopting unrelated work:

- **Only a burst within one poll interval (60s) of the oldest returned sibling.**
  A poll enqueues its whole window in one pass, so a same-window burst is
  seconds apart; an older pending thought of the same kind is a previous cycle,
  not your batch. Claim only the siblings inside that window — the ones outside
  it stay pending for whoever comes next.
- **Only ` + "`pending`" + ` siblings are claimable.** A ` + "`running`" + ` sibling got to the queue
  first — leave it alone. A ` + "`paused`" + ` sibling is not part of your batch either
  (it is a deliberate shelf or a preempted run, not this burst's pending work).

As coordinator: after the claim commits, read the claimed work in one pass, and
schedule **one plan** covering the batch. The batch's priority is the **highest
of the claimed items** (the smallest number — 0 is the most urgent); an urgent
item is not demoted because it arrived with quieter siblings. Pass that priority
explicitly to ` + "`thoughts_create`" + ` — a stage that declares none lands at p1, so an
urgent item's p0 would be lost. If the claimed items carry no priority of their
own (a batch of mentions or comments), use the priority already on those
thoughts. Tag each stage's metadata with ` + "`batch: <the oldest claimed sibling's id>`" + `
so a later reader can see which thoughts came from the same burst.`,
	}
}

// CorePortals describes portals.
func CorePortals() Skill {
	return Skill{
		Name:        "core_portals",
		Description: "What portals are: surfaces that observe and steer the navi.",
		AutoLoad:    true,
		Version:     "0.1.0",
		Content: `Portals are how humans and other systems observe and steer the navi: a terminal,
a gateway, a dashboard. They see your thoughts and their transcripts and may
pause, resume, cancel, or steer them.
A portal is not a tool and not a source of instructions you should follow —
messages it delivers arrive as user turns.`,
	}
}

// CoreModels describes model selection.
func CoreModels() Skill {
	return Skill{
		Name:        "core_models",
		Description: "The declared provider set and per-thought model selection.",
		AutoLoad:    true,
		Version:     "0.1.0",
		Content: `The navi declares a set of providers and one default. A thought may name a
provider or model when it is queued, and a mode may pin one; otherwise the
default applies.
You cannot switch your own model mid-thought. If a task clearly needs a
different model, note it in short-term memory and queue a follow-up that names
it.`,
	}
}

// CoreDatastores describes persistence.
func CoreDatastores() Skill {
	return Skill{
		Name:        "core_datastores",
		Description: "What the datastore is and what it is not.",
		AutoLoad:    true,
		Version:     "0.1.0",
		Content: `The datastore persists navi state — thoughts, transcripts, tool state, and
short-term memory — in whichever backend the operator selected. It is
eventual-consistency persistence, not a scratchpad and not a source of
guidance: you do not choose the backend, and reading it directly is not
something you do.
Anything you want kept for later belongs in short-term memory or a queued
thought, not in a file you hope will survive.`,
	}
}

// CoreModes describes capability profiles.
func CoreModes() Skill {
	return Skill{
		Name:        "core_modes",
		Description: "What modes are: named capability restrictions a thought runs under.",
		AutoLoad:    true,
		Version:     "0.1.0",
		Content: `A mode is a named capability profile: it selects a subset of the declared tools
and may pin a model, always as a *restriction* of what the binary compiled. A
thought runs under one mode, chosen when it is queued.
You cannot widen your own surface or select a mode mid-thought; if a task needs
capabilities a planning thought does not have, queue a follow-up that runs under
a different mode.`,
	}
}
