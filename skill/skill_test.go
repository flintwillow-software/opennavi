package skill

import (
	"strings"
	"testing"
)

func TestSkillValue(t *testing.T) {
	s := Skill{
		Name:        "code-review",
		Description: "review code changes",
		Content:     "Focus on correctness and security when reviewing.",
		Tags:        []string{"review"},
		Version:     "0.1.0",
	}
	if !s.Embedded() {
		t.Fatal("embedded skill should report content")
	}
	if s.Name != "code-review" || s.Content == "" {
		t.Fatalf("skill fields wrong: %+v", s)
	}
	empty := Skill{Name: "stub", Description: "pointer"}
	if empty.Embedded() {
		t.Error("empty content should not report embedded")
	}
}

// TestCoreThoughtsClosesAPlan pins the guidance half of ADR 0016: a model
// reading the core thought skill is told that a plan is not finished until
// a verification thought closes it, and how to mark that thought.
func TestCoreThoughtsClosesAPlan(t *testing.T) {
	content := CoreThoughts().Content
	for _, want := range []string{"verification", "depends_on", "role"} {
		if !strings.Contains(content, want) {
			t.Fatalf("core_thoughts does not mention %q:\n%s", want, content)
		}
	}
}

// TestCoreThoughtsTeachesHowToObeyASteer pins NAVI-582's guidance against
// ADR 0035 decision 3, so the prose and the decision cannot drift. Each of
// these is a distinct obligation the ADR names; dropping one leaves a steered
// thought with an instruction it cannot act on, which the ADR says is worse
// than a cancellation because the thought keeps running while the more urgent
// work waits.
func TestCoreThoughtsTeachesHowToObeyASteer(t *testing.T) {
	content := CoreThoughts().Content

	obligations := []struct {
		what string
		want []string
	}{
		{"it is a yield, not an abandonment", []string{"put this work down", "not mean the work is cancelled"}},
		{"finish the step you are in", []string{"Finish the step you are in", "mid-edit"}},
		{"write what the next run needs", []string{"stm_write", "what the next run needs"}},
		{"park with a stated reason", []string{"pause", "reason"}},
		{"you will be resumed", []string{"resumed", "checkpoint"}},
		{"do not run on to a finish", []string{"Do not", "try to finish the work first"}},
		{"do not ignore the message", []string{"Do not ignore the message"}},
		{"write as you go, because a p0 gives no chance to wrap up", []string{"Write as you go", "without giving it a chance to wrap up"}},
	}
	for _, ob := range obligations {
		for _, want := range ob.want {
			if !strings.Contains(content, want) {
				t.Errorf("core_thoughts does not cover %q (missing %q)", ob.what, want)
			}
		}
	}
}

// TestCoreThoughtsDistinguishesSteeredFromCancelled is the ADR 0035 decision 3
// distinction: a p0 cancellation gives no opportunity to wrap up, so a thought
// must not assume it will always get to park cleanly.
func TestCoreThoughtsDistinguishesSteeredFromCancelled(t *testing.T) {
	content := CoreThoughts().Content
	if !strings.Contains(content, "highest\npriority stops a thought without giving it a chance to wrap up") &&
		!strings.Contains(content, "without giving it a chance to wrap up") {
		t.Fatalf("core_thoughts does not distinguish a steered yield from a cancellation:\n%s", content)
	}
}

// TestCoreThoughtsTeachesHandoff pins the two obligations that keep a plan of
// thoughts from paying twice: finish before you queue, and inherit the handoff
// rather than restart.
//
// The first exists because a child depends on its creator (NAVI-657), so
// queueing urgent follow-up work does not let a thought stop sooner — it makes
// finishing promptly MORE important. The second exists because a parked or
// steered parent leaves a handoff, and a successor that ignores it redoes
// finished work to re-derive trust in it.
func TestCoreThoughtsTeachesHandoff(t *testing.T) {
	content := CoreThoughts().Content

	obligations := []struct {
		what string
		want []string
	}{
		{"a child waits for its creator", []string{"does not run until you COMPLETE", "depends on you"}},
		{"so finish promptly instead of widening", []string{"complete promptly", "widen the task"}},
		{"leave a handoff, not a log", []string{"what is finished, what is not", "next concrete step"}},
		{"a successor reads the handoff first", []string{"check short-term memory", "handoff"}},
		{"and does not redo finished work", []string{"do not redo finished work", "Restarting from scratch"}},
	}
	for _, o := range obligations {
		for _, want := range o.want {
			if !strings.Contains(content, want) {
				t.Errorf("core thoughts does not teach %s (missing %q)", o.what, want)
			}
		}
	}
}

// TestCoreThoughtsTeachesPivot pins the guidance half of ADR 0052 decisions 3
// and 4 (NAVI-681): on new information or an over-long step a thought pivots —
// the handoff, the dependent successor, the rewire, the delete, then complete —
// and the decision is the model's, with the budget notices as the cue. The
// runtime supplies the signal and the tools; this prose is what tells the model
// what to do with them, so the two cannot drift apart.
func TestCoreThoughtsTeachesPivot(t *testing.T) {
	content := CoreThoughts().Content

	obligations := []struct {
		what string
		want []string
	}{
		{"a pivot is a deliberate move-on, not a grind and not a park", []string{"reason to pivot", "not to grind and not to park"}},
		{"the handoff is written to short-term memory", []string{"Write the handoff with stm_write"}},
		{"the successor is a dependent child with its skills declared", []string{"dependent child with thoughts_create", "depends_on what it", "skills it should load"}},
		{"the queue is rewired through thoughts_update", []string{"thoughts_update", "depends_on replaces the whole explicit set", "prompt and context rewrite a stage"}},
		{"what is no longer needed is deleted", []string{"thoughts_delete"}},
		{"the thought finishes with complete so the child is released", []string{"finish this thought with complete", "the child runs once you do"}},
		{"the notices are the cue and the decision is the model's", []string{"budget notices are the cue", "the decision is yours"}},
	}
	for _, o := range obligations {
		for _, want := range o.want {
			if !strings.Contains(content, want) {
				t.Errorf("core_thoughts does not teach %s (missing %q)", o.what, want)
			}
		}
	}
}

// TestCoreThoughtsForbidsParkingOnAPivot pins the NAVI-723 wording half: a
// pivot ends with complete — a parked thought never resumes on its own and its
// child depends on it, so pause is the interruption path only and never a way
// to hand off. The model reached for the pause instruction of the "Being
// interrupted" section when its budget ran out; the two sections now say
// which is which.
func TestCoreThoughtsForbidsParkingOnAPivot(t *testing.T) {
	content := CoreThoughts().Content

	obligations := []struct {
		what string
		want []string
	}{
		{"a pivot never parks to hand off", []string{"do not call thoughts_update with\nstatus: pause to hand off", "A pivot is a move-on, never a park"}},
		{"a parked thought never resumes and its child is blocked", []string{"never resumes on its own", "child stays blocked forever"}},
		{"pause is the interruption path only", []string{"only**\ncase in which you park a thought yourself", "never the way to hand\noff"}},
		{"the repair if already parked is named", []string{"if you already parked one with a pending child", "resume it and complete it"}},
	}
	for _, o := range obligations {
		for _, want := range o.want {
			if !strings.Contains(content, want) {
				t.Errorf("core_thoughts does not state %s (missing %q)", o.what, want)
			}
		}
	}
}

// TestCoreThoughtsTeachesTurnSplit pins the obligation NAVI-662 adds: a thought
// that keeps reaching for tools is too large, and the response is to finish and
// queue a child — not to spend more round trips in place.
//
// The runtime now reports remaining round trips during the last quarter of a
// run, but a number alone is not instruction. This test exists so the prose that
// tells the model what TO do with that number cannot drift away from the notice
// that delivers it: if either side changes shape, one of these two fails.
func TestCoreThoughtsTeachesTurnSplit(t *testing.T) {
	content := CoreThoughts().Content

	obligations := []struct {
		what string
		want []string
	}{
		{"reaching for tools signals an oversized thought", []string{"too large to", "finish"}},
		{"the handoff names the mechanism", []string{"stm_write", "thoughts_create", "depends_on"}},
		{"and says to queue a child, not widen in place", []string{"queue a CHILD", "do not widen it"}},
		{"stopping early is framed as cheap, not failure", []string{"costs almost nothing"}},
	}
	for _, o := range obligations {
		for _, want := range o.want {
			if !strings.Contains(content, want) {
				t.Errorf("core thoughts does not teach %s (missing %q)", o.what, want)
			}
		}
	}
}

// TestCoreConnectorsTeachesBatching pins the burst rule: a connector delivers a
// burst as separate thoughts, and one of them coordinates the batch — it claims
// the pending siblings and, if the claim commits, schedules ONE plan at the
// batch's max priority within a one-poll window. The rule is connector-agnostic,
// which is why it lives in the core skill rather than in one navi's authored
// skill.
//
// It pins the real tool contract, not phrasing: thoughts_update's `status` enum
// is pause|resume|cancel|retry (an action, not a state) and a `reason` is only
// legal with pause, so the claim must be `status: cancel` with no reason and a
// metadata tag; the search must carry the connector-stamped metadata keys, an
// explicit limit, and the event-kind vocabulary so a thought can pick its own
// kind from its notification; the election is a claim that is not retried.
func TestCoreConnectorsTeachesBatching(t *testing.T) {
	s := CoreConnectors()
	content := s.Content

	// The search query: the metadata keys it filters on, the pending filter,
	// the age order, a raised limit, and the kind vocabulary the thought can
	// actually resolve from its own notification (no <your own ...> placeholders).
	for _, want := range []string{
		`metadata: {"connector": "<name>", "subscription": "<name>", "event": "<kind>"}`,
		`status: ["pending"]`,
		"sort: age",
		"limit: 50",
		"issue_assigned", "issue_mentioned", "issue_status_changed", "comment_on_my_issue",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("core_connectors search query missing %q", want)
		}
	}
	if strings.Contains(content, "<your own event kind>") || strings.Contains(content, `"subscription": <name>`) {
		t.Error("core_connectors leaves an unaddressable placeholder the thought cannot resolve")
	}

	// The election: claimed, all-or-nothing, first to commit wins, not retried.
	for _, want := range []string{
		"**claim** decides which",
		"one batch",
		"status: cancel",
		`metadata: {batch: <the oldest id you read from the search>}`,
		"all-or-nothing",
		"first to commit wins",
		"Do not retry the claim",
		"single-event triage",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("core_connectors claim rule missing %q", want)
		}
	}
	// No `reason` with the cancel, and no state name where an action belongs.
	if strings.Contains(content, "status: cancelled") {
		t.Error("core_connectors prescribes status: cancelled; the enum is cancel")
	}
	if strings.Contains(content, "reason naming") || strings.Contains(content, "reason:") {
		t.Error("core_connectors pairs a reason with a cancel; reason is pause-only")
	}

	// The boundaries and the coordinator's obligations.
	for _, want := range []string{
		"one poll interval",
		"oldest returned sibling",
		"running", "paused",
		"one plan",
		"highest",
		"Pass that priority",
		"p1",
		"batch: <the oldest claimed sibling's id>",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("core_connectors batch rule missing %q", want)
		}
	}

	if s.Version != "0.2.0" {
		t.Errorf("core_connectors version = %q, want 0.2.0 (batch rule)", s.Version)
	}
}
