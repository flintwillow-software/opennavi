package thought

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Pre-run planning (ADR 0052 decision 1): before a thought runs, a heuristic
// over its prompt parses the scope and intent of the work and estimates
// whether it is one thought or several, and in what shape. There is no
// planner model call and no "planning mode": the heuristic is a pure,
// deterministic function of the prompt and the run's ceilings (MaxTurns,
// ContextBudget), so it can run as the thought's first step inside the
// thought and is unit-testable without a provider or a queue.
//
// The assessment is recorded in existing records only (ADR 0052 decision 9):
// metadata on the thought (`plan_shape`, `plan_scope`, `plan_reason`,
// `plan_children`, `plan_refused`) and — when it splits — child thoughts with
// `depends_on` edges into the existing graph. There is no plan object.

// PlanShape is the shape of a thought's own plan (ADR 0052 decision 1).
type PlanShape string

const (
	// PlanShapeSelf is a task that fits one thought: it runs as itself.
	PlanShapeSelf PlanShape = "self"
	// PlanShapeOneChild splits an oversized task that does not decompose into
	// a single follow-up: the remainder as one child.
	PlanShapeOneChild PlanShape = "one_child"
	// PlanShapeChain splits the work into stages in order, each stage
	// depending on the one before it.
	PlanShapeChain PlanShape = "chain"
	// PlanShapeFanOutFanIn splits the work into independent branches joined
	// by a final stage that depends on all of them.
	PlanShapeFanOutFanIn PlanShape = "fan_out_fan_in"
)

// StageIntent is the access class a planned stage's work implies, read from
// the stage's verbs by the pre-run heuristic. It is the heuristic's estimate
// of what the child will need to DO — the runtime uses it as the per-child
// capability request to gate (ADR 0052 decision 2): read work needs a
// read-access tool, write work a write tool, execute work an execute tool.
// Unspecified is the honest default when no verb matched; it adds no access
// requirement beyond the child's inherited mode.
type StageIntent string

const (
	IntentUnspecified StageIntent = "unspecified"
	IntentRead        StageIntent = "read"
	IntentWrite       StageIntent = "write"
	IntentExecute     StageIntent = "execute"
)

// Metadata keys the pre-run planner records. On the thought being planned:
// `plan_shape`, `plan_scope`, `plan_reason`, `plan_children`, `plan_refused`.
// On each planned child: `plan_parent`, `plan_shape`, `plan_stage`,
// `plan_intent` (plus the queue-owned `implicit_dep` creator edge).
const (
	// MetadataPlanShape records the shape the planner chose for this thought
	// (a PlanShape value), or "self" when it runs as itself. Its presence is
	// also the marker that the thought has already been planned: a resumed or
	// retried thought is not re-planned, and a planned child is not planned
	// again.
	MetadataPlanShape = "plan_shape"
	// MetadataPlanScope records the parsed scope: how many work units the
	// prompt contains and the intent class read for each.
	MetadataPlanScope = "plan_scope"
	// MetadataPlanReason records why the planner chose the shape, naming the
	// ceiling crossed (context budget or turn cap).
	MetadataPlanReason = "plan_reason"
	// MetadataPlanChildren records the comma-joined ids of the children the
	// planner created for this thought, in plan order.
	MetadataPlanChildren = "plan_children"
	// MetadataPlanRefused records the stage labels of planned children whose
	// per-child policy check (or enqueue) refused them, so a plan that fell
	// short is legible rather than silently smaller.
	MetadataPlanRefused = "plan_refused"
	// MetadataPlanParent names the thought whose planning step created this
	// child. Its presence also marks the child as already planned.
	MetadataPlanParent = "plan_parent"
	// MetadataPlanStage names the child's place in the plan: "chain:1/3",
	// "branch:2/4", "join", or "continuation".
	MetadataPlanStage = "plan_stage"
	// MetadataPlanIntent records the StageIntent the planner read for this
	// child's work (the per-child capability request).
	MetadataPlanIntent = "plan_intent"
)

// PlanSignals are the inputs the heuristic estimates size against (ADR 0052
// decision 6): the same ceilings the run uses, never new signals. A zero or
// negative ceiling disables that half of the estimate (0 means unbounded).
type PlanSignals struct {
	// PromptTokens is the token count of the prompt plus its accumulated
	// context — what the run's user turn carries.
	PromptTokens int
	// AssembledTokens is the token count of the assembled context the
	// thought was created with (ADR 0013 decision 2).
	AssembledTokens int
	// MaxTurns is the effective per-thought round-trip cap; <= 0 means no
	// turn ceiling.
	MaxTurns int
	// ContextBudget is the per-thought token ceiling; <= 0 means no context
	// ceiling.
	ContextBudget int
}

// PlannedChild is one child a PlanAssessment calls for. DependsOn holds
// indices into the assessment's Children (never the parent: the runtime adds
// the implicit creator edge to every planned child, ADR 0052 decision 7).
type PlannedChild struct {
	// Stage names the child's place in the plan, e.g. "chain:1/3",
	// "branch:2/4", "join", or "continuation".
	Stage string
	// Prompt is the child's prompt, derived deterministically from the
	// parent prompt and the stage's work text.
	Prompt string
	// Intent is the access class the child's work implies.
	Intent StageIntent
	// DependsOn indices of earlier children in this plan.
	DependsOn []int
}

// PlanAssessment is the pre-run heuristic's assessment of one thought. It is
// never stored as a plan object: only its fields are recorded in metadata and
// its children become thoughts.
type PlanAssessment struct {
	Shape    PlanShape
	Scope    string
	Reason   string
	Children []PlannedChild
}

// Assess is the pre-run planning heuristic (ADR 0052 decision 1): it parses
// the prompt's scope and intent and estimates whether the task fits one
// thought, and if not, in what shape. It is pure and deterministic — the same
// prompt and signals always yield the same assessment — and reads no model,
// no provider, and no queue.
//
// The rule is the ADR's: a task whose prompt plus assembled context fits one
// thought's ContextBudget and enough MaxTurns runs as itself; one that does
// not is split. When it splits, the prompt's own structure picks the shape:
// parallel markers with separable parts become fan-out-then-fan-in, ordered
// parts become a chain, and an unsplittable remainder becomes one child. When
// the estimate is uncertain it runs as itself: splitting needs a crossed
// ceiling, never a guess.
func Assess(parentID, prompt string, sig PlanSignals) PlanAssessment {
	parts := parseScope(prompt)
	scope := scopeSummary(parts)
	total := sig.PromptTokens + sig.AssembledTokens
	estimatedTurns := 2 * len(parts)

	overBudget := sig.ContextBudget > 0 && total > sig.ContextBudget
	overTurns := sig.MaxTurns > 0 && estimatedTurns > sig.MaxTurns
	if !overBudget && !overTurns {
		return PlanAssessment{
			Shape:  PlanShapeSelf,
			Scope:  scope,
			Reason: fitsReason(len(parts), total, estimatedTurns, sig),
		}
	}
	cause := exceedsReason(total, estimatedTurns, sig)

	// Fan-out-then-fan-in: parallel markers AND separable parts. Without
	// enumerable parts the branch count is unknown, so the heuristic does not
	// invent one.
	if len(parts) >= 2 && isFanOut(prompt) {
		return PlanAssessment{
			Shape:    PlanShapeFanOutFanIn,
			Scope:    scope,
			Reason:   fmt.Sprintf("%s; %d parallel parts -> fan-out-then-fan-in", cause, len(parts)),
			Children: fanOutChildren(parentID, parts),
		}
	}
	// Chain: ordered parts, each stage after the last.
	if len(parts) >= 2 {
		return PlanAssessment{
			Shape:    PlanShapeChain,
			Scope:    scope,
			Reason:   fmt.Sprintf("%s; %d ordered parts -> chain", cause, len(parts)),
			Children: chainChildren(parentID, parts),
		}
	}
	// One child: an oversized task the prompt does not decompose.
	return PlanAssessment{
		Shape:    PlanShapeOneChild,
		Scope:    scope,
		Reason:   fmt.Sprintf("%s; no separable parts -> one child", cause),
		Children: oneChild(parentID, prompt),
	}
}

func fitsReason(parts, total, turns int, sig PlanSignals) string {
	return fmt.Sprintf("fits one thought: %d prompt+assembled tokens, %d parts, ~%d turns (budget %s, cap %s)",
		total, parts, turns, budgetLabel(sig.ContextBudget), capLabel(sig.MaxTurns))
}

func exceedsReason(total, turns int, sig PlanSignals) string {
	var why []string
	if sig.ContextBudget > 0 && total > sig.ContextBudget {
		why = append(why, fmt.Sprintf("%d prompt+assembled tokens > %d-token budget", total, sig.ContextBudget))
	}
	if sig.MaxTurns > 0 && turns > sig.MaxTurns {
		why = append(why, fmt.Sprintf("~%d estimated turns > %d-turn cap", turns, sig.MaxTurns))
	}
	return "exceeds one thought: " + strings.Join(why, " and ")
}

func budgetLabel(budget int) string {
	if budget <= 0 {
		return "unbounded"
	}
	return fmt.Sprintf("%d tokens", budget)
}

func capLabel(cap int) string {
	if cap <= 0 {
		return "unbounded"
	}
	return fmt.Sprintf("%d turns", cap)
}

func scopeSummary(parts []string) string {
	if len(parts) == 0 {
		return "0 parts"
	}
	noun := "parts"
	if len(parts) == 1 {
		noun = "part"
	}
	intents := make([]string, len(parts))
	for i, p := range parts {
		intents[i] = string(classifyIntent(p))
	}
	return fmt.Sprintf("%d %s: %s", len(parts), noun, strings.Join(intents, ","))
}

func chainChildren(parentID string, parts []string) []PlannedChild {
	children := make([]PlannedChild, 0, len(parts))
	for i, part := range parts {
		child := PlannedChild{
			Stage:  fmt.Sprintf("chain:%d/%d", i+1, len(parts)),
			Prompt: fmt.Sprintf("Stage %d/%d of the plan from thought %s: %s", i+1, len(parts), parentID, part),
			Intent: classifyIntent(part),
		}
		if i > 0 {
			child.DependsOn = []int{i - 1}
		}
		children = append(children, child)
	}
	return children
}

func fanOutChildren(parentID string, parts []string) []PlannedChild {
	branches := parts
	joinText := ""
	if len(parts) >= 3 && isJoinLead(parts[len(parts)-1]) {
		joinText = parts[len(parts)-1]
		branches = parts[:len(parts)-1]
	}
	children := make([]PlannedChild, 0, len(branches)+1)
	branchStages := make([]string, len(branches))
	for i, part := range branches {
		stage := fmt.Sprintf("branch:%d/%d", i+1, len(branches))
		branchStages[i] = stage
		children = append(children, PlannedChild{
			Stage:  stage,
			Prompt: fmt.Sprintf("Branch %d/%d of the plan from thought %s: %s", i+1, len(branches), parentID, part),
			Intent: classifyIntent(part),
		})
	}
	joinIntentText := joinText
	if joinIntentText == "" {
		joinIntentText = "combine the branches' results and verify the outcome"
	}
	join := PlannedChild{
		Stage:     "join",
		Prompt:    fmt.Sprintf("Join the plan from thought %s after branches %s: %s", parentID, strings.Join(branchStages, ", "), joinIntentText),
		Intent:    classifyIntent(joinIntentText),
		DependsOn: make([]int, 0, len(branches)),
	}
	for i := range branches {
		join.DependsOn = append(join.DependsOn, i)
	}
	return append(children, join)
}

func oneChild(parentID, prompt string) []PlannedChild {
	return []PlannedChild{{
		Stage:  "continuation",
		Prompt: fmt.Sprintf("Continue the plan from thought %s after it completes (read its handoff in short-term memory first): %s", parentID, strings.TrimSpace(prompt)),
		Intent: classifyIntent(prompt),
	}}
}

// ── prompt parsing (scope and intent) ───────────────────────────────────

var listPrefix = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)])\s+`)

// parseScope reads the prompt's separable units of work, in order: list items
// when the prompt has a list, otherwise sentences/clauses (including "then"
// sequencing), otherwise the whole prompt as one unit.
func parseScope(prompt string) []string {
	text := strings.TrimSpace(prompt)
	if text == "" {
		return nil
	}
	if items := listItems(prompt); len(items) >= 2 {
		return items
	}
	if clauses := clausesOf(prompt); len(clauses) >= 2 {
		return clauses
	}
	return []string{text}
}

func listItems(prompt string) []string {
	var items []string
	for _, line := range strings.Split(prompt, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		loc := listPrefix.FindStringIndex(line)
		if loc == nil {
			continue
		}
		if item := strings.TrimSpace(line[loc[1]:]); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func clausesOf(prompt string) []string {
	var out []string
	for _, line := range strings.Split(prompt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, chunk := range splitClauses(line) {
			if chunk != "" {
				out = append(out, chunk)
			}
		}
	}
	return out
}

func splitClauses(line string) []string {
	var sentences []string
	start := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ';':
			sentences = append(sentences, strings.TrimSpace(line[start:i]))
			start = i + 1
		case (c == '.' || c == '!' || c == '?') && i > start && i+1 < len(line) && line[i+1] == ' ':
			sentences = append(sentences, strings.TrimSpace(line[start:i+1]))
			start = i + 1
		}
	}
	sentences = append(sentences, strings.TrimSpace(line[start:]))
	var out []string
	for _, chunk := range sentences {
		for _, piece := range splitOnThen(chunk) {
			if piece = cleanClause(piece); piece != "" {
				out = append(out, piece)
			}
		}
	}
	return out
}

// splitOnThen splits a clause on the sequencing word "then" (a whole word), so
// "read the file then edit it" reads as two ordered parts.
func splitOnThen(chunk string) []string {
	lower := strings.ToLower(chunk)
	var out []string
	start := 0
	for i := 0; i+4 <= len(lower); i++ {
		if lower[i:i+4] != "then" {
			continue
		}
		if !wordBoundary(lower, i-1) || !wordBoundary(lower, i+4) {
			continue
		}
		out = append(out, chunk[start:i])
		start = i + 4
		i += 3
	}
	return append(out, chunk[start:])
}

func wordBoundary(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return true
	}
	r := rune(s[i])
	return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
}

func cleanClause(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ",;:")
	s = strings.TrimSpace(s)
	for {
		lower := strings.ToLower(s)
		stripped := false
		for _, tail := range []string{" and", ", and"} {
			if strings.HasSuffix(lower, tail) {
				s = strings.TrimSpace(s[:len(s)-len(tail)])
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	lower := strings.ToLower(s)
	for _, lead := range []string{"and ", "then ", "finally "} {
		if strings.HasPrefix(lower, lead) {
			s = strings.TrimSpace(s[len(lead):])
			lower = strings.ToLower(s)
		}
	}
	return s
}

// Intent vocabulary: the verbs the heuristic reads to estimate a stage's
// access class. It is deliberately small and ordered by privilege
// (execute > write > read); no match is IntentUnspecified, which imposes no
// requirement beyond the inherited mode.
var (
	execWords = map[string]bool{
		"run": true, "execute": true, "exec": true, "deploy": true, "build": true,
		"compile": true, "install": true, "launch": true, "restart": true,
		"test": true, "tests": true, "shell": true, "command": true, "commands": true,
	}
	writeWords = map[string]bool{
		"write": true, "edit": true, "implement": true, "create": true, "add": true,
		"modify": true, "update": true, "fix": true, "refactor": true, "delete": true,
		"remove": true, "rename": true, "patch": true, "apply": true, "generate": true,
		"commit": true, "change": true, "migrate": true,
	}
	readWords = map[string]bool{
		"read": true, "inspect": true, "review": true, "search": true, "find": true,
		"list": true, "summarize": true, "summarise": true, "summary": true,
		"explain": true, "analyze": true, "analyse": true, "check": true, "verify": true,
		"look": true, "show": true, "audit": true, "explore": true, "understand": true,
		"gather": true, "report": true, "describe": true,
	}
	fanOutMarkers = []string{
		"for each", "each of", "in parallel", "independently", "separately",
		"fan out", "fan-out", "per item", "per file", "per branch", "per module",
		"each item", "each file", "each module", "each package", "each service",
		"each branch",
	}
	joinLeads = []string{
		"combine", "merge", "summarize", "summarise", "join", "verify", "check",
		"report", "review", "consolidate", "aggregate", "collect", "wrap up",
		"close out", "finalize", "sum up",
	}
)

func classifyIntent(text string) StageIntent {
	var read, write, exec bool
	for _, word := range wordsOf(text) {
		if execWords[word] {
			exec = true
		}
		if writeWords[word] {
			write = true
		}
		if readWords[word] {
			read = true
		}
	}
	switch {
	case exec:
		return IntentExecute
	case write:
		return IntentWrite
	case read:
		return IntentRead
	default:
		return IntentUnspecified
	}
}

func wordsOf(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
	})
}

func isFanOut(prompt string) bool {
	lower := strings.ToLower(prompt)
	for _, marker := range fanOutMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isJoinLead(part string) bool {
	lower := strings.TrimLeft(strings.ToLower(strings.TrimSpace(part)), ",;: -")
	for {
		stripped := false
		for _, lead := range []string{"and ", "then ", "finally ", "after that "} {
			if strings.HasPrefix(lower, lead) {
				lower = strings.TrimSpace(strings.TrimPrefix(lower, lead))
				stripped = true
			}
		}
		if !stripped {
			break
		}
	}
	for _, lead := range joinLeads {
		if strings.HasPrefix(lower, lead) {
			return true
		}
	}
	return false
}
