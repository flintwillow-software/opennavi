package agent

import (
	"fmt"
	"strings"
)

// TurnCounter is the run's position against its round-trip cap, handed to each
// per-turn hook. MaxTurns is the effective cap (already defaulted), Turn is the
// 1-based number of the round trip about to be sent, and TurnsLeft counts it:
// on the last permitted call TurnsLeft is 1, never 0. A hook that needs the cap
// only for context reads MaxTurns; one that gates on remaining progress reads
// TurnsLeft.
type TurnCounter struct {
	Turn      int
	MaxTurns  int
	TurnsLeft int
}

// PerTurnHook contributes text to every provider round trip in a run. It is
// called once per turn with the turn's number and its budget state, and returns
// a block of advisory text — or "" to say nothing this turn. The returned
// string is appended to the LLM-facing messages after context transformation,
// so a hook never mutates the stored conversation and never disturbs the
// tool-call/tool-result pairing that the transcript depends on.
//
// This is the seam for anything that must be *true at request time* rather than
// true when the thought was assembled. That distinction is the whole reason it
// exists: a thought's Assembled prompt is built once at Enqueue (ADR 0013
// decision 2) and frozen, so anything time- or progress-dependent put there is
// stale by the second turn. Today the only hook is the turn-budget notice; date
// and cwd injection would join it here rather than each growing its own
// threading through TransformContext's signature.
//
// Hooks are advisory and must be cheap: they run on the critical path between
// the transcript and the provider, once per round trip. Keep them to string
// building — no I/O, no locking.
type PerTurnHook func(TurnCounter) string

// resolvePerTurnHooks collects the hooks a config declares into a single
// callable, preserving declaration order and skipping nils. Nil when no hook is
// declared, so the loop can skip the call entirely and TransformContext stays
// byte-identical for a navi that declares none.
func resolvePerTurnHooks(hooks []PerTurnHook) PerTurnHook {
	var live []PerTurnHook
	for _, h := range hooks {
		if h != nil {
			live = append(live, h)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return func(tc TurnCounter) string {
		var b strings.Builder
		for _, h := range live {
			// TrimSpace, not TrimRight("\n"): a hook that returns only
			// whitespace has said nothing, and appending it would put a blank
			// user message on the wire.
			text := strings.TrimSpace(h(tc))
			if text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(text)
		}
		return b.String()
	}
}

// turnBudgetNotice builds the advisory injected during the last quarter of a
// run's round trips. Wording matters more than it looks: this is not a
// cancellation and not a failure report — the thought still has real work in
// flight and a real successor waiting. It names what is left and names the
// pivot path ADR 0052 decision 3 settled on: on new information or an
// over-long step the model deliberately moves on (a handoff written with
// stm_write, a dependent child queued with thoughts_create, the queue rewritten
// with thoughts_update and thoughts_delete) and finishes the thought with
// complete rather than grinding to the cap or parking. The trigger stays the
// model's decision; the runtime only supplies the signal.
//
// The cap is baked into the sentence rather than templated elsewhere so the
// notice is self-contained: a reader of the transcript can see the fraction it
// was reporting without cross-referencing the config that produced it.
func turnBudgetNotice(tc TurnCounter) string {
	frac := tc.TurnsLeft
	if frac < 0 {
		frac = 0
	}
	return fmt.Sprintf("[turn %d of %d] You have %d model round trip%s left before this run stops. ",
		tc.Turn, tc.MaxTurns, frac, plural(frac)) +
		"If what you have learned changes the plan, or this step is taking longer " +
		"than expected, pivot rather than grind: write the handoff with stm_write, " +
		"queue the successor as a dependent child with thoughts_create (depends_on " +
		"what it continues, and the skills it should load), rewrite the queue with " +
		"thoughts_update (depends_on replaces the whole explicit set; prompt and " +
		"context rewrite a stage), delete what is no longer needed with " +
		"thoughts_delete, then finish this thought with complete — the child runs " +
		"once you do. A pivot is a deliberate move-on, not a park and not a failure; " +
		"do NOT call thoughts_update with status pause to hand off (pause is for " +
		"being interrupted by more urgent work — a parked thought never resumes on " +
		"its own, so its child stays blocked); being cut off mid-step is. Batch " +
		"independent tool calls into one turn — each round trip you save is one you keep."
}

// turnWarningThreshold is the fraction of a run's round trips past which the
// budget notice starts appearing — the last quarter of the cap. Earlier turns
// get silence: a counter that ticks up from 1 tells the model nothing it can act
// on and costs tokens every turn it spends saying so.
const turnWarningThreshold = 0.75

// withinTurnWarning reports whether tc is inside the warning window. maxTurns <= 0
// means no cap was set, and an uncapped run has no budget to warn about.
func withinTurnWarning(tc TurnCounter, maxTurns int) bool {
	if maxTurns <= 0 {
		return false
	}
	started := int(float64(maxTurns) * turnWarningThreshold)
	if started < 1 {
		started = 1
	}
	return tc.Turn >= started
}

// turnBudgetHook returns the per-turn hook that reports a run's remaining round
// trips, gated to the last quarter of the cap. Returns nil when maxTurns <= 0 so
// a navi that sets no cap pays nothing for the feature.
func turnBudgetHook(maxTurns int) PerTurnHook {
	if maxTurns <= 0 {
		return nil
	}
	return func(tc TurnCounter) string {
		if !withinTurnWarning(tc, maxTurns) {
			return ""
		}
		return turnBudgetNotice(tc)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
