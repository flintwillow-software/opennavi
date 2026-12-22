package navi

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/thought"
)

// DefaultThoughtBudget is the assembled-context budget in tokens when
// WithThoughtBudget is unset and the model's context window cannot be
// resolved. It is a soft ceiling: assembly truncates past it with a reported
// marker, and the agent is told as it approaches it.
const DefaultThoughtBudget = 16000

// ThoughtBudgetFraction is the share of a model's context window a derived
// thought budget takes (NAVI-721). The window also holds the response and
// the tool results the thought produces, so the assembled context is budgeted
// at half: the same kind of headroom the 16K fallback gives a small-window
// model. A 1,040,000-token model budgets 520,000 tokens, not 16,000.
const ThoughtBudgetFraction = 0.5

// MinUsableContextWindow is the floor below which a provider's reported
// window is treated as "unknown" rather than a real answer (NAVI-721). The
// provider adapters fall back to 4096 when their lookup fails; deriving from
// that would shrink every thought's budget to 2,048 — far worse than the
// default — so a window this small means the model was not resolved and the
// DefaultThoughtBudget fallback applies.
const MinUsableContextWindow = 8192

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

// deriveThoughtBudget resolves the default per-thought budget from the
// model's context window (NAVI-721). Precedence: the explicit WithThoughtBudget
// (kept verbatim, including 0 = disabled) > the declared context-window
// override (model.WithContextWindow) > the provider's MaxContextWindow
// (known table + live lookup) > DefaultThoughtBudget when neither resolves
// a usable window.
func (n *Navi) deriveThoughtBudget() {
	if n.thoughtBudgetSet {
		return
	}
	window := n.contextWindowFor(n.selection.Provider, n.selection.Model)
	if window < MinUsableContextWindow {
		n.thoughtBudget = DefaultThoughtBudget
		return
	}
	n.thoughtBudget = int(float64(window) * ThoughtBudgetFraction)
}

// contextWindowFor resolves the context window in tokens for a provider/model
// pair, with the same precedence in assembly and in a per-thought fallback
// (a thought may name another model than the default):
//
//  1. the declared override, model.WithContextWindow on the descriptor that
//     serves the model (and, when the named provider does not declare the
//     model, on a descriptor declaring it — a thought may name another
//     provider's model);
//  2. the provider adapter's MaxContextWindow(config), which consults the
//     known table and the best-effort live lookup;
//  3. the injected provider (WithProvider, the test/embedding seam) when no
//     descriptor declares a window;
//
// 0 means no usable window ("unknown") — the caller falls back.
func (n *Navi) contextWindowFor(providerName, modelName string) int {
	cfg := llm.Config{Provider: providerName, Model: modelName}
	// WithProvider replaces the declared set entirely (documented on the
	// option: "It bypasses the declared set and credential resolution
	// entirely"): the injected provider is the only source, so neither a
	// descriptor's declared override nor the fallback chain is consulted.
	if n.override != nil {
		return n.override.MaxContextWindow(cfg)
	}
	if w := n.declaredContextWindow(providerName, modelName); w > 0 {
		return w
	}
	// The fallback chain applies to the default path only (ADR 0009); its
	// MaxContextWindow delegates to the primary, which is what budgeting
	// wants — the primary is the model most runs take.
	if n.fallback != nil && (providerName == "" || providerName == n.selection.Provider) {
		return n.fallback.MaxContextWindow(cfg)
	}
	if n.providers == nil || providerName == "" {
		return 0
	}
	p, err := n.providers.For(providerName)
	if err != nil {
		return 0
	}
	return p.MaxContextWindow(cfg)
}

// declaredContextWindow returns the explicit model.WithContextWindow override
// for a provider/model pair, or 0 when none is declared. The named provider is
// tried first; a thought that names a model the provider does not declare
// (an upstream routing to another model) falls back to a descriptor that does.
func (n *Navi) declaredContextWindow(providerName, modelName string) int {
	if n.providers == nil || modelName == "" {
		return 0
	}
	if providerName != "" {
		if d, ok := n.providers.Find(providerName); ok {
			if w := d.ContextWindowFor(modelName); w > 0 {
				return w
			}
		}
	}
	for _, d := range n.providers.Descriptors() {
		if w := d.ContextWindowFor(modelName); w > 0 {
			return w
		}
	}
	return 0
}
