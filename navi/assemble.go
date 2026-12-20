package navi

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/thought"
)

// DefaultThoughtBudget is the assembled-context budget in tokens when
// WithThoughtBudget is unset. It is a soft ceiling: assembly truncates past
// it with a reported marker, and the agent is told as it approaches it.
const DefaultThoughtBudget = 16000

// assembleThought is the creation-time assembler the navi installs on its own
// thought queue (ADR 0013 decision 2). It is the single place a thought's
// context is built: personality, the mode fragment, the skills it loads, and
// the always-loaded short-term memory. Because it runs at Enqueue, a thought
// carries its context to the runner and a thought that cannot be assembled is
// rejected at the door.
//
// Every input is a build-time declaration or in-RAM state — no runtime config
// path can add a source, which is the injection boundary of ADR 0013 decision
// 4. Assembly is reproducible: the same declarations and the same memory
// yield the same block.
func (n *Navi) assembleThought(t *thought.Thought) error {
	// A follow-up inherits its originator from the thought it continues (ADR
	// 0022 decision 3): a thought with no origin that declares a dependency
	// takes that dependency's principal, request facts, and lineage. This is
	// the queue-driven inheritance rule — `thoughts_create` chains a plan by
	// naming the ids it continues, and the runtime's own closing check
	// depends on the plan's sinks — so "on whose behalf" is carried without
	// the creating tool having to know it. A thought with neither an origin
	// nor a dependency is system-originated and acts as navi:<name>
	// (decision 3, ADR 0021 decision 10).
	if t.Origin.IsZero() {
		if parent := n.parentThought(t); parent != nil {
			t.InheritFrom(parent)
		}
	}

	// The mode chosen at enqueue is a session policy (ADR 0022 decision 4, ADR
	// 0026): a principal may request a mode whose permission policy does not
	// exceed its own, and a mode broader than the originator's policy is
	// refused here — at the door, so nothing is scheduled — rather than
	// silently narrowed when the thought runs.
	if t.Mode != "" {
		if err := n.validateModeSelection(t); err != nil {
			return err
		}
	}

	prompt := n.personality

	if t.Mode != "" {
		if m, ok := n.Modes.Get(t.Mode); ok && m.Prompt != "" {
			prompt = joinBlocks(prompt, m.Prompt)
		}
	}

	skills, err := n.skillsBlock(t)
	if err != nil {
		return err
	}
	prompt = joinBlocks(prompt, skills)

	if n.shortMemory != nil {
		// Injection reads the same resolved subject tool dispatch does
		// (ADR 0053 decision 2): the navi-wide common bucket plus, when the
		// thought acts for a principal with its own partition, that
		// principal's notes — never another principal's.
		prompt = joinBlocks(prompt, n.shortMemory.Inject(n.actingSubject(t)))
	}

	t.Assembled = n.truncateContext(prompt)
	return nil
}

// parentThought returns the first of a thought's declared dependencies that
// the queue can resolve, or nil. It runs from the assembler, outside the
// queue lock, so reading the parent is safe.
func (n *Navi) parentThought(t *thought.Thought) *thought.Thought {
	if n.Thoughts == nil {
		return nil
	}
	for _, id := range t.DependsOn {
		if p, err := n.Thoughts.GetThought(id); err == nil {
			return p
		}
	}
	return nil
}

// truncateContext enforces the thought budget, cutting at a rune boundary
// with a visible marker. Truncation is never silent.
func (n *Navi) truncateContext(block string) string {
	budget := n.thoughtBudget
	if budget <= 0 || n.countTokens(block) <= budget {
		return block
	}

	// Cut proportionally to the overage using the same counter that decided
	// we are over, then trim at a rune boundary. A counted counter returns
	// the real token count, so the byte budget is estimated by ratio rather
	// than the old fixed 4-bytes-per-token guess.
	keep := len(block) * budget / n.countTokens(block)
	if keep > len(block) {
		keep = len(block)
	}
	for keep > 0 && !utf8.RuneStart(block[keep]) {
		keep--
	}
	marker := fmt.Sprintf("\n\n[context truncated: over the %d-token budget]", budget)
	return strings.TrimRight(block[:keep], " \n") + marker
}

// countTokens sizes a string with the navi's declared tokenizer, or the
// heuristic when none is declared (ADR 0039 decision 3). It is the single
// entry point so assembly truncation, the memory budgets, and the agent's
// deferral notice all agree on how full a thought is — the ADR notes that
// two independent estimates could disagree, which is the bug this closes.
func (n *Navi) countTokens(s string) int {
	return llm.CountText(n.tokenizer, s)
}
