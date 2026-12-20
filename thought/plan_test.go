package thought

import (
	"slices"
	"testing"
)

// think builds a pending thought with dependencies for the graph tests.
func think(id string, status ThoughtStatus, deps ...string) *Thought {
	return &Thought{ID: id, Status: status, DependsOn: deps}
}

// TestPlanIsTheDependencyComponent: a plan is the connected graph around
// a thought — its dependencies, its dependents, and their transitive
// edges — and nothing unrelated.
func TestPlanIsTheDependencyComponent(t *testing.T) {
	t1 := think("t1", ThoughtComplete)
	t2 := think("t2", ThoughtComplete, "t1")
	t3 := think("t3", ThoughtRunning, "t2")
	side := think("side", ThoughtPending, "t2")
	unrelated := think("other", ThoughtPending)
	all := []*Thought{t1, t2, t3, side, unrelated}

	got := idsOf(Plan(t3, all))
	if want := []string{"t3", "t2", "t1", "side"}; !sameSet(got, want) {
		t.Fatalf("Plan(t3) = %v, want the component %v (and not %v)", got, want, unrelated.ID)
	}

	// Entering from any member yields the same component.
	fromRoot := idsOf(Plan(t1, all))
	if !sameSet(fromRoot, got) {
		t.Fatalf("Plan(t1) = %v, want the same component as Plan(t3) = %v", fromRoot, got)
	}

	// A standalone thought is its own one-member plan, and an unknown id
	// cannot join one.
	if n := len(Plan(unrelated, all)); n != 1 {
		t.Fatalf("standalone plan has %d members, want 1", n)
	}
	ghost := think("ghost", ThoughtPending, "nowhere")
	if got := idsOf(Plan(ghost, all)); len(got) != 1 || got[0] != "ghost" {
		t.Fatalf("Plan(unknown dependency) = %v, want just the ghost", got)
	}
}

// splitChild builds a child the way thoughts_create writes it (NAVI-657):
// the creator is appended to DependsOn and tagged Metadata["implicit_dep"].
func splitChild(id string, status ThoughtStatus, creatorID string, explicit ...string) *Thought {
	deps := append(append([]string(nil), explicit...), creatorID)
	return &Thought{
		ID:        id,
		Status:    status,
		DependsOn: deps,
		Metadata:  map[string]string{"implicit_dep": creatorID},
	}
}

// TestPlanRootSplitIncludesCreatorAsHead pins NAVI-679 / ADR 0052 decision
// 8: a parentless creator is the head of its split's plan, so a
// single-child split is a two-stage plan that plan close can verify, and
// the child — not the creator — is the sink.
func TestPlanRootSplitIncludesCreatorAsHead(t *testing.T) {
	parent := think("parent", ThoughtComplete)
	child := splitChild("child", ThoughtComplete, "parent")
	all := []*Thought{parent, child}

	for _, subject := range []*Thought{child, parent} {
		got := Plan(subject, all)
		if ids := idsOf(got); !sameSet(ids, []string{"parent", "child"}) {
			t.Fatalf("Plan(%s) = %v, want the root split [parent child]", subject.ID, ids)
		}
		if !PlanSucceeded(got) {
			t.Fatalf("Plan(%s) with both stages complete did not succeed", subject.ID)
		}
		if sinks := PlanSinks(got); !slices.Equal(sinks, []string{"child"}) {
			t.Fatalf("Plan(%s) sinks = %v, want [child] (the creator is the head, not a sink)", subject.ID, sinks)
		}
	}

	// A pending child keeps the plan from succeeding before it drains, even
	// when entered from the completed creator.
	parentDone := think("parent", ThoughtComplete)
	pending := splitChild("child", ThoughtPending, "parent")
	if PlanSucceeded(Plan(parentDone, []*Thought{parentDone, pending})) {
		t.Fatal("root split with a pending child reported success")
	}
}

// TestPlanRootSplitFanOutIncludesCreatorAsHead: a parentless creator with
// two children is one plan headed by the creator, with both children as its
// sinks — the children no longer read as separate one-member plans.
func TestPlanRootSplitFanOutIncludesCreatorAsHead(t *testing.T) {
	parent := think("parent", ThoughtComplete)
	left := splitChild("left", ThoughtComplete, "parent")
	right := splitChild("right", ThoughtComplete, "parent")
	all := []*Thought{parent, left, right}

	for _, subject := range []*Thought{parent, left, right} {
		got := Plan(subject, all)
		if ids := idsOf(got); !sameSet(ids, []string{"parent", "left", "right"}) {
			t.Fatalf("Plan(%s) = %v, want [parent left right]", subject.ID, ids)
		}
		if sinks := PlanSinks(got); !slices.Equal(sinks, []string{"left", "right"}) {
			t.Fatalf("Plan(%s) sinks = %v, want [left right]", subject.ID, sinks)
		}
	}
}

// TestPlanNestedSplitStaysWithItsRoot: a thought whose only dependency is
// its own implicit creator edge is the head of its own split, so a split
// nested beneath a parentless root reads as one plan down to the leaf.
func TestPlanNestedSplitStaysWithItsRoot(t *testing.T) {
	root := think("root", ThoughtComplete)
	mid := splitChild("mid", ThoughtComplete, "root")
	leaf := splitChild("leaf", ThoughtComplete, "mid")
	all := []*Thought{root, mid, leaf}

	got := Plan(leaf, all)
	if ids := idsOf(got); !sameSet(ids, []string{"root", "mid", "leaf"}) {
		t.Fatalf("Plan(leaf) = %v, want [root mid leaf]", ids)
	}
	if sinks := PlanSinks(got); !slices.Equal(sinks, []string{"leaf"}) {
		t.Fatalf("nested split sinks = %v, want [leaf]", sinks)
	}
}

// TestPlanNonRootCreatorKeepsImplicitEdgeOut is the narrowness regression:
// when a child's creator is an interior stage of a declared plan (it has
// an explicit dependency of its own), the implicit creator edge is not a
// plan stage edge and the child behaves as before.
func TestPlanNonRootCreatorKeepsImplicitEdgeOut(t *testing.T) {
	upstream := think("upstream", ThoughtComplete)
	parent := think("parent", ThoughtComplete, "upstream")
	child := splitChild("child", ThoughtComplete, "parent")
	all := []*Thought{upstream, parent, child}

	if got := idsOf(Plan(child, all)); len(got) != 1 || got[0] != "child" {
		t.Fatalf("Plan(child) = %v, want just [child] (implicit edge to a non-root creator)", got)
	}
	declared := Plan(parent, all)
	if got := idsOf(declared); !sameSet(got, []string{"upstream", "parent"}) {
		t.Fatalf("Plan(parent) = %v, want the declared plan [upstream parent]", got)
	}
	if sinks := PlanSinks(declared); !slices.Equal(sinks, []string{"parent"}) {
		t.Fatalf("declared plan sinks = %v, want [parent]", sinks)
	}
}

// TestPlanSplitRootUnderInteriorCreatorHeadsItsOwnPlan: a thought whose
// only dependency is its own implicit creator edge is the root of its own
// split even when its creator is an interior stage of a declared plan, so
// the split it heads is still a closable plan.
func TestPlanSplitRootUnderInteriorCreatorHeadsItsOwnPlan(t *testing.T) {
	upstream := think("upstream", ThoughtComplete)
	parent := think("parent", ThoughtComplete, "upstream")
	mid := splitChild("mid", ThoughtComplete, "parent")
	leaf := splitChild("leaf", ThoughtComplete, "mid")
	all := []*Thought{upstream, parent, mid, leaf}

	if got := idsOf(Plan(leaf, all)); !sameSet(got, []string{"mid", "leaf"}) {
		t.Fatalf("Plan(leaf) = %v, want mid's own split [mid leaf]", got)
	}
	if got := idsOf(Plan(upstream, all)); !sameSet(got, []string{"upstream", "parent"}) {
		t.Fatalf("Plan(upstream) = %v, want the declared plan [upstream parent]", got)
	}
}

// TestPlanExternalRowsAndDanglingCreatorUnchanged covers the regressions:
// an adopted/external row with explicit dependencies is an ordinary graph
// member, and an implicit creator the snapshot cannot resolve stays
// excluded (its root cannot be established).
func TestPlanExternalRowsAndDanglingCreatorUnchanged(t *testing.T) {
	base := think("base", ThoughtComplete)
	external := think("external", ThoughtPending, "base")
	all := []*Thought{base, external}
	if got := idsOf(Plan(external, all)); !sameSet(got, []string{"base", "external"}) {
		t.Fatalf("Plan(external) = %v, want the declared plan [base external]", got)
	}

	orphan := splitChild("orphan", ThoughtPending, "gone")
	if got := idsOf(Plan(orphan, all)); len(got) != 1 || got[0] != "orphan" {
		t.Fatalf("Plan(orphan) = %v, want just [orphan]", got)
	}
	if sinks := PlanSinks(Plan(orphan, all)); !slices.Equal(sinks, []string{"orphan"}) {
		t.Fatalf("orphan sinks = %v, want [orphan]", sinks)
	}
}

// TestPlanSinksAreWhereOutputLands: a sink is a member nothing else in the
// plan depends on — the stage(s) a closing check must wait for.
func TestPlanSinksAreWhereOutputLands(t *testing.T) {
	// A chain has one sink (the last stage).
	chain := []*Thought{
		think("a", ThoughtComplete),
		think("b", ThoughtComplete, "a"),
		think("c", ThoughtComplete, "b"),
	}
	if got := PlanSinks(chain); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("chain sinks = %v, want [c]", got)
	}

	// A fork has two, sorted for determinism: a → b, a → c.
	fork := []*Thought{
		think("a", ThoughtComplete),
		think("c", ThoughtComplete, "a"),
		think("b", ThoughtComplete, "a"),
	}
	if got := PlanSinks(fork); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("fork sinks = %v, want [b c]", got)
	}

	// A join (b and c both feed d) has one: d.
	join := []*Thought{
		think("a", ThoughtComplete),
		think("b", ThoughtComplete, "a"),
		think("c", ThoughtComplete, "a"),
		think("d", ThoughtComplete, "b", "c"),
	}
	if got := PlanSinks(join); !slices.Equal(got, []string{"d"}) {
		t.Fatalf("join sinks = %v, want [d]", got)
	}
}

// TestPlanSucceeded: only an all-complete plan is worth closing.
func TestPlanSucceeded(t *testing.T) {
	done := []*Thought{think("a", ThoughtComplete), think("b", ThoughtComplete, "a")}
	if !PlanSucceeded(done) {
		t.Fatal("an all-complete plan must report success")
	}
	for _, bad := range []ThoughtStatus{ThoughtPending, ThoughtRunning, ThoughtPaused, ThoughtFailed, ThoughtCancelled} {
		members := []*Thought{think("a", ThoughtComplete), think("b", bad, "a")}
		if PlanSucceeded(members) {
			t.Fatalf("plan with a %s member reported success", bad)
		}
	}
	if PlanSucceeded(nil) {
		t.Fatal("an empty plan is not a succeeded plan")
	}
}

func idsOf(ts []*Thought) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.ID)
	}
	return out
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}
