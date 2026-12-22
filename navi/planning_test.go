package navi

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
)

// ── pre-run planning through the live execution path (ADR 0052) ─────────
//
// These tests drive planning through the navi's own execution path
// (runOne → planFirstStep → runner), so they pin the real seam: the heuristic
// runs as the thought's first step inside the thought, children are created
// through the queue door with the implicit creator edge, each child is
// re-checked against the principal's compiled policy and mode, and no
// provider call is made for planning.

// planningTool builds a declared tool at the given access level: only its
// catalog entry and access class matter to the per-child policy gate.
func planningTool(name string, access tool.ToolAccess) tool.Tool {
	return scriptedTool(name, access, func(context.Context, map[string]any) (string, error) { return "ok", nil })
}

// addPlanningTools adds the read/write/execute catalog the planning tests gate
// against.
func addPlanningTools(t *testing.T, n *Navi) {
	t.Helper()
	for _, tl := range []tool.Tool{
		planningTool("todo_read", tool.AccessReadOnly),
		planningTool("todo_write", tool.AccessWrite),
		planningTool("shell_exec", tool.AccessExecute),
	} {
		if err := n.Tools.Add(tl); err != nil {
			t.Fatalf("Tools.Add(%s): %v", tl.Def.Name, err)
		}
	}
}

// planningAlice builds the trusted user principal the policy tests act as.
func planningAlice(t *testing.T) *Principal {
	t.Helper()
	alice, err := NewPrincipal(principal.MustParse("user:alice"))
	if err != nil {
		t.Fatalf("NewPrincipal: %v", err)
	}
	return alice
}

// planningNavi builds a navi with the planning tool catalog and a datastore.
// It declares no trust source, so thoughts with no recorded origin act as the
// navi's own service principal (ADR 0022 decision 3).
func planningNavi(t *testing.T, opts ...Option) *Navi {
	t.Helper()
	base := []Option{WithPlanCloseCheck(false), WithWorkers(1)}
	n := withDatastore(t, New("planning-test", append(base, opts...)...))
	addPlanningTools(t, n)
	return n
}

// planningNaviForAlice builds a planning navi with user:alice trusted and a
// role holding exactly the given grants.
func planningNaviForAlice(t *testing.T, alice *Principal, grants []Grant, opts ...Option) *Navi {
	t.Helper()
	principals, err := NewPrincipals(alice)
	if err != nil {
		t.Fatalf("NewPrincipals: %v", err)
	}
	base := []Option{WithPlanCloseCheck(false), WithWorkers(1), WithTrustSource(principals)}
	n := withDatastore(t, New("planning-test", append(base, opts...)...))
	addPlanningTools(t, n)
	role, err := NewRole("planner",
		TrustPolicy{Principals: []principal.Ref{alice.Ref()}},
		CapabilitySet{Allow: grants})
	if err != nil {
		t.Fatalf("NewRole: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("Roles.Add: %v", err)
	}
	return n
}

// gatedRunner is a Runner double that records the order thoughts ran in,
// and can hold its first run until released so a test can observe the queue
// while the plan's head is still running.
type gatedRunner struct {
	mu    sync.Mutex
	order []string
	hold  chan struct{}
	held  chan struct{}
	once  sync.Once
}

func (r *gatedRunner) Run(ctx context.Context, t *thought.Thought) error {
	r.mu.Lock()
	r.order = append(r.order, t.ID)
	first := len(r.order) == 1
	r.mu.Unlock()
	if first && r.hold != nil {
		r.once.Do(func() {
			if r.held != nil {
				close(r.held)
			}
		})
		select {
		case <-r.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *gatedRunner) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

// waitPlanMetadata polls until the thought records the named metadata key.
func waitPlanMetadata(t *testing.T, n *Navi, id, key string) *thought.Thought {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		if got, err := n.Thoughts.GetThought(id); err == nil {
			last = got.Metadata[key]
			if last != "" {
				return got
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("thought %s never recorded metadata %q (last %q)", id, key, last)
	return nil
}

// waitHeld waits for the recording runner to enter its held first run.
func waitHeld(t *testing.T, runner *gatedRunner) {
	t.Helper()
	select {
	case <-runner.held:
	case <-time.After(5 * time.Second):
		t.Fatal("the runner never started the thought")
	}
}

func aliceOrigin() (principal.Ref, thought.OriginInfo) {
	return principal.MustParse("user:alice"), thought.OriginInfo{Transport: "lan", Channel: "console"}
}

// TestPlanningStepCreatesChildrenBlockedBehindTheParent is the core first-step
// behaviour: the thought splits into chain children through the queue door
// with the right depends_on edges, each child carries the implicit creator
// edge so it stays blocked behind the parent (ADR 0052 decision 7), and the
// parent runs as the plan's head.
func TestPlanningStepCreatesChildrenBlockedBehindTheParent(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{hold: make(chan struct{}), held: make(chan struct{})}
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read"), Call("todo_write"), Call("shell_exec")),
		WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	origin, info := aliceOrigin()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "1. Read the notes\n2. Update the config",
		Priority: 4, Origin: origin, OriginInfo: info,
	}); err != nil {
		t.Fatal(err)
	}
	waitHeld(t, runner)

	// The plan's head is running before the children are claimable.
	if got := runner.ran(); !reflect.DeepEqual(got, []string{"t1"}) {
		t.Fatalf("runner order while the head is held = %v, want [t1]", got)
	}

	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeChain) {
		t.Fatalf("plan_shape = %q, want chain", parent.Metadata[thought.MetadataPlanShape])
	}
	if parent.Metadata[thought.MetadataPlanRefused] != "" {
		t.Fatalf("plan_refused = %q, want no refusal when every child is allowed", parent.Metadata[thought.MetadataPlanRefused])
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 2 {
		t.Fatalf("plan_children = %v, want 2 chain children", children)
	}

	first, err := n.Thoughts.GetThought(children[0])
	if err != nil {
		t.Fatal(err)
	}
	second, err := n.Thoughts.GetThought(children[1])
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != thought.ThoughtPending || second.Status != thought.ThoughtPending {
		t.Fatalf("children must wait behind the parent: statuses %s, %s", first.Status, second.Status)
	}
	for i, child := range []*thought.Thought{first, second} {
		if child.Metadata[thought.MetadataImplicitDep] != "t1" {
			t.Errorf("child %d implicit_dep = %q, want t1", i, child.Metadata[thought.MetadataImplicitDep])
		}
		if child.Metadata[thought.MetadataPlanParent] != "t1" {
			t.Errorf("child %d plan_parent = %q, want t1", i, child.Metadata[thought.MetadataPlanParent])
		}
		if child.Metadata[thought.MetadataOrigin] != thought.OriginSelf {
			t.Errorf("child %d origin = %q, want self", i, child.Metadata[thought.MetadataOrigin])
		}
		if child.Origin != origin || child.OriginInfo != info {
			t.Errorf("child %d did not inherit the requesting principal and request facts", i)
		}
		if !reflect.DeepEqual(child.Lineage, []string{"t1"}) {
			t.Errorf("child %d lineage = %v, want [t1]", i, child.Lineage)
		}
	}
	if !reflect.DeepEqual(first.DependsOn, []string{"t1"}) {
		t.Errorf("first stage depends_on = %v, want the implicit creator edge only", first.DependsOn)
	}
	if !sameIDSet(second.DependsOn, []string{first.ID, "t1"}) {
		t.Errorf("second stage depends_on = %v, want [%s t1]", second.DependsOn, first.ID)
	}
	if first.Metadata[thought.MetadataPlanIntent] != string(thought.IntentRead) ||
		second.Metadata[thought.MetadataPlanIntent] != string(thought.IntentWrite) {
		t.Errorf("child intents = %q, %q; want read, write",
			first.Metadata[thought.MetadataPlanIntent], second.Metadata[thought.MetadataPlanIntent])
	}

	// Release the head: it completes, then the children run in chain order.
	close(runner.hold)
	waitStatus(t, n, "t1", "complete")
	waitStatus(t, n, first.ID, "complete")
	waitStatus(t, n, second.ID, "complete")
	if got := runner.ran(); !reflect.DeepEqual(got, []string{"t1", first.ID, second.ID}) {
		t.Fatalf("runner order = %v, want the head then the chain in order", got)
	}
}

// TestPlanningFanOutParksBranchesBehindAJoin: a parallel prompt becomes
// independent branches plus a join depending on all of them (and every child
// still locked behind the parent by the implicit creator edge).
func TestPlanningFanOutParksBranchesBehindAJoin(t *testing.T) {
	runner := &gatedRunner{hold: make(chan struct{}), held: make(chan struct{})}
	n := planningNavi(t, WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Priority: 4,
		Prompt: "For each module in parallel:\n- Inspect module-a\n- Inspect module-b\n- Summarize the findings",
	}); err != nil {
		t.Fatal(err)
	}
	waitHeld(t, runner)

	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeFanOutFanIn) {
		t.Fatalf("plan_shape = %q, want fan_out_fan_in", parent.Metadata[thought.MetadataPlanShape])
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 3 {
		t.Fatalf("plan_children = %v, want 2 branches + 1 join", children)
	}
	branchA, err := n.Thoughts.GetThought(children[0])
	if err != nil {
		t.Fatal(err)
	}
	branchB, err := n.Thoughts.GetThought(children[1])
	if err != nil {
		t.Fatal(err)
	}
	join, err := n.Thoughts.GetThought(children[2])
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []*thought.Thought{branchA, branchB} {
		if !reflect.DeepEqual(branch.DependsOn, []string{"t1"}) {
			t.Errorf("branch %s depends_on = %v, want the implicit creator edge only", branch.ID, branch.DependsOn)
		}
	}
	if join.Metadata[thought.MetadataPlanStage] != "join" {
		t.Errorf("join stage = %q, want join", join.Metadata[thought.MetadataPlanStage])
	}
	if !sameIDSet(join.DependsOn, []string{branchA.ID, branchB.ID, "t1"}) {
		t.Errorf("join depends_on = %v, want both branches and the parent", join.DependsOn)
	}

	close(runner.hold)
	waitStatus(t, n, "t1", "complete")
	waitStatus(t, n, branchA.ID, "complete")
	waitStatus(t, n, branchB.ID, "complete")
	waitStatus(t, n, join.ID, "complete")
	order := runner.ran()
	if len(order) != 4 || order[0] != "t1" || order[3] != join.ID {
		t.Fatalf("runner order = %v, want the head first and the join last", order)
	}
}

// TestPerChildPolicyGateRefusesDisallowedChild: the compiled policy permits
// the read child (a callable read tool) and refuses the write child (no
// callable write tool) — the refused child is never enqueued and the refusal
// is recorded on the parent.
func TestPerChildPolicyGateRefusesDisallowedChild(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{}
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read")),
		WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	origin, info := aliceOrigin()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "1. Read the notes\n2. Update the config",
		Priority: 4, Origin: origin, OriginInfo: info,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanRefused] != "chain:2/2" {
		t.Fatalf("plan_refused = %q, want chain:2/2", parent.Metadata[thought.MetadataPlanRefused])
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 1 || children[0] != "plan-t1-01" {
		t.Fatalf("plan_children = %v, want only the allowed read stage", children)
	}
	waitStatus(t, n, children[0], "complete")
	if _, err := n.Thoughts.GetThought("plan-t1-02"); err == nil {
		t.Fatal("the write child was enqueued despite exceeding the principal's policy")
	}
	if got := n.Thoughts.GetThoughts(); len(got) != 2 {
		t.Fatalf("queue holds %d thoughts, want the parent and the one allowed child", len(got))
	}
	if got := runner.ran(); !reflect.DeepEqual(got, []string{"t1", children[0]}) {
		t.Fatalf("runner order = %v, want the head then the allowed child", got)
	}
}

// TestPerChildPolicyCheckIsNotInheritedAlone proves the per-child re-check:
// the parent thought is admitted and completes, and its first child runs, but
// the write stage its principal cannot exercise is refused — inheriting the
// parent's policy alone would have let authority decay a hop out (ADR 0052
// decision 2). The downstream stage is skipped rather than re-rooted.
func TestPerChildPolicyCheckIsNotInheritedAlone(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{}
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read")),
		WithMaxTurns(4), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	origin, info := aliceOrigin()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "1. Read a.go\n2. Update b.go\n3. Summarize the result",
		Priority: 4, Origin: origin, OriginInfo: info,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Status != thought.ThoughtComplete {
		t.Fatalf("the parent must still run as itself: status %s", parent.Status)
	}
	if parent.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeChain) {
		t.Fatalf("plan_shape = %q, want chain", parent.Metadata[thought.MetadataPlanShape])
	}
	if got, want := parent.Metadata[thought.MetadataPlanRefused], "chain:2/3,chain:3/3(upstream refused)"; got != want {
		t.Fatalf("plan_refused = %q, want %q", got, want)
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 1 || children[0] != "plan-t1-01" {
		t.Fatalf("plan_children = %v, want only the allowed first stage", children)
	}
	waitStatus(t, n, children[0], "complete")
	if _, err := n.Thoughts.GetThought("plan-t1-02"); err == nil {
		t.Fatal("the write child was enqueued though the principal may not write")
	}
	if _, err := n.Thoughts.GetThought("plan-t1-03"); err == nil {
		t.Fatal("the downstream stage was enqueued without its predecessor")
	}
	if got := runner.ran(); !reflect.DeepEqual(got, []string{"t1", children[0]}) {
		t.Fatalf("runner order = %v, want the parent then the allowed child", got)
	}
}

// TestPerChildPolicyGateRefusesChildOutsideTheParentsMode: the principal is
// allowed write tools in its own policy, but the parent runs under the
// read-only plan mode and the child inherits it — the child's inherited mode
// session refuses the write stage, proving the child is checked against the
// session policy and not only against the principal's grants.
func TestPerChildPolicyGateRefusesChildOutsideTheParentsMode(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{}
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read"), Call("todo_write"), Call("shell_exec")),
		WithMaxTurns(2), WithRunner(runner))
	if err := n.Modes.Add(PlanMode); err != nil {
		t.Fatalf("Modes.Add(PlanMode): %v", err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	origin, info := aliceOrigin()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "1. Read the notes\n2. Update the config",
		Priority: 4, Mode: PlanMode.Name, Origin: origin, OriginInfo: info,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanRefused] != "chain:2/2" {
		t.Fatalf("plan_refused = %q, want the write stage refused by the inherited plan mode", parent.Metadata[thought.MetadataPlanRefused])
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 1 {
		t.Fatalf("plan_children = %v, want only the read stage", children)
	}
	child, err := n.Thoughts.GetThought(children[0])
	if err != nil {
		t.Fatal(err)
	}
	if child.Mode != PlanMode.Name {
		t.Errorf("child mode = %q, want the inherited plan mode", child.Mode)
	}
	if _, err := n.Thoughts.GetThought("plan-t1-02"); err == nil {
		t.Fatal("the write child was enqueued despite the inherited read-only mode")
	}
}

// TestPlanningRefusesToSplitWhenPrincipalCannotSchedule: if the requesting
// principal does not hold the scheduling capability under the parent's mode,
// the runtime schedules no children at all and the thought runs as itself.
func TestPlanningRefusesToSplitWhenPrincipalCannotSchedule(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{}
	n := planningNaviForAlice(t, alice,
		Allows(Call("todo_read")),
		WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	origin, info := aliceOrigin()
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "1. Read the notes\n2. Update the config",
		Priority: 4, Origin: origin, OriginInfo: info,
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "t1", "complete")
	got, err := n.Thoughts.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeSelf) {
		t.Fatalf("plan_shape = %q, want self when the principal may not schedule children", got.Metadata[thought.MetadataPlanShape])
	}
	if got.Metadata[thought.MetadataPlanRefused] != "parent" {
		t.Fatalf("plan_refused = %q, want parent", got.Metadata[thought.MetadataPlanRefused])
	}
	if !strings.Contains(got.Metadata[thought.MetadataPlanReason], "not split") {
		t.Errorf("plan_reason = %q, want it to say the split was refused", got.Metadata[thought.MetadataPlanReason])
	}
	if thoughts := n.Thoughts.GetThoughts(); len(thoughts) != 1 {
		t.Fatalf("queue holds %d thoughts, want only the parent", len(thoughts))
	}
	if ran := runner.ran(); !reflect.DeepEqual(ran, []string{"t1"}) {
		t.Fatalf("runner order = %v, want [t1]", ran)
	}
}

// TestPlanningServicePrincipalIsAllowed: with no recorded origin the thought
// acts as the navi's service principal (ADR 0022 decision 3), which holds the
// compiled ceiling by construction — a system-originated split creates its
// children with no policy anomaly, even when a user role would have been
// refused.
func TestPlanningServicePrincipalIsAllowed(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{}
	// alice may only read; the service principal is not alice.
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read")),
		WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Priority: 4,
		Prompt: "For each module in parallel:\n- Inspect module-a\n- Update module-b\n- Summarize the findings",
	}); err != nil {
		t.Fatal(err)
	}

	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanRefused] != "" {
		t.Fatalf("plan_refused = %q, want none for the service principal", parent.Metadata[thought.MetadataPlanRefused])
	}
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 3 {
		t.Fatalf("plan_children = %v, want 2 branches + 1 join", children)
	}
	// Branches depend only on the parent, so assembly keeps the lineage set
	// by the planner: the parent's id.
	for _, id := range children[:2] {
		branch, err := n.Thoughts.GetThought(id)
		if err != nil {
			t.Fatal(err)
		}
		if !branch.Origin.IsZero() {
			t.Errorf("service-originated child %s has origin %s, want zero", id, branch.Origin)
		}
		if !reflect.DeepEqual(branch.Lineage, []string{"t1"}) {
			t.Errorf("child %s lineage = %v, want [t1]", id, branch.Lineage)
		}
	}
	for _, id := range children {
		waitStatus(t, n, id, "complete")
	}
}

// TestPlanningUsesNoProviderCall: planning makes no planner model call and no
// "planning mode" exists — the heuristic is deterministic over the same
// prompt, and the provider is never touched by the planning step (the stub
// runner does not call it at all).
func TestPlanningUsesNoProviderCall(t *testing.T) {
	mock := llm.NewMockProvider()
	runner := &gatedRunner{}
	n := planningNavi(t, WithProvider(mock), WithMaxTurns(2), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	for _, id := range []string{"t1", "t2"} {
		if err := n.Thoughts.Enqueue(&thought.Thought{
			ID: id, Priority: 4, Prompt: "1. Read the notes\n2. Update the config",
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, n, id, "complete")
		parent := waitPlanMetadata(t, n, id, thought.MetadataPlanChildren)
		for _, childID := range strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",") {
			waitStatus(t, n, childID, "complete")
		}
	}

	if got := mock.Calls(); got != 0 {
		t.Fatalf("provider was called %d time(s) for planning + stub runs, want 0", got)
	}
	first, _ := n.Thoughts.GetThought("t1")
	second, _ := n.Thoughts.GetThought("t2")
	for _, key := range []string{thought.MetadataPlanShape, thought.MetadataPlanScope, thought.MetadataPlanReason} {
		if first.Metadata[key] != second.Metadata[key] {
			t.Errorf("%s differs between identical prompts: %q vs %q", key, first.Metadata[key], second.Metadata[key])
		}
	}
}

// TestParentRunsAsHeadAndPromptNamesItsChildren: with a real AgentRunner and
// a scripted provider, the parent's prompt tells it what it heads and the
// provider is called once per thought (head + children) — never for planning.
func TestParentRunsAsHeadAndPromptNamesItsChildren(t *testing.T) {
	mock := llm.NewMockProvider(streamEvents("head done"), streamEvents("stage one"), streamEvents("stage two"))
	n := mockNavi(t, mock, WithMaxTurns(2), WithPlanCloseCheck(false))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Priority: 4, Prompt: "1. Read the notes\n2. Update the config",
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 2 {
		t.Fatalf("plan_children = %v, want 2 chain children", children)
	}
	for _, id := range children {
		waitStatus(t, n, id, "complete")
	}

	if got := mock.Calls(); got != 3 {
		t.Fatalf("provider saw %d calls, want exactly 3 (head + 2 children; no planner call)", got)
	}
	reqs := mock.Requests()
	head := joinedText(reqs[0])
	if !strings.Contains(head, "plan head") {
		t.Errorf("the parent prompt does not announce itself as the plan head: %q", head)
	}
	for _, id := range children {
		if !strings.Contains(head, id) {
			t.Errorf("the parent prompt does not name child %s: %q", id, head)
		}
	}
	if got := joinedText(reqs[1]); !strings.Contains(got, "Stage 1/2") {
		t.Errorf("first child prompt = %q, want Stage 1/2", got)
	}
	if got := joinedText(reqs[2]); !strings.Contains(got, "Stage 2/2") {
		t.Errorf("second child prompt = %q, want Stage 2/2", got)
	}
}

// TestPlanningSkipsVerificationAndDoesNotReplanChildren: planning is the
// thought's first step and happens once — a verification, cleanup, or
// conversation thought is not split, and a child a plan created is already
// planned (no recursive re-planning, even with a 1-turn ceiling that would
// otherwise split a single part).
func TestPlanningSkipsVerificationAndDoesNotReplanChildren(t *testing.T) {
	runner := &gatedRunner{}
	n := planningNavi(t, WithMaxTurns(1), WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Priority: 4, Prompt: "1. Read the notes\n2. Update the config",
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "t1", "complete")
	parent := waitPlanMetadata(t, n, "t1", thought.MetadataPlanChildren)
	children := strings.Split(parent.Metadata[thought.MetadataPlanChildren], ",")
	if len(children) != 2 {
		t.Fatalf("plan_children = %v, want 2 children", children)
	}
	for _, id := range children {
		waitStatus(t, n, id, "complete")
	}
	if got := n.Thoughts.GetThoughts(); len(got) != 3 {
		t.Fatalf("queue holds %d thoughts, want the parent and its 2 children (children must not re-plan)", len(got))
	}

	// Role-marked thoughts are not units of work to split.
	for _, tc := range []struct {
		id, role, want string
	}{
		{"v1", thought.RoleVerification, "complete"},
		{"m1", thought.RoleMemoryCleanup, "complete"},
		{"c1", thought.RoleConversation, "awaiting_input"},
	} {
		before := len(n.Thoughts.GetThoughts())
		if err := n.Thoughts.Enqueue(&thought.Thought{
			ID: tc.id, Priority: 4, Prompt: "1. Read the notes\n2. Update the config",
			Metadata: map[string]string{thought.MetadataRole: tc.role},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, n, tc.id, tc.want)
		got, err := n.Thoughts.GetThought(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Metadata[thought.MetadataPlanShape] != "" {
			t.Errorf("%s thought was planned (%q); role thoughts must not be split", tc.role, got.Metadata[thought.MetadataPlanShape])
		}
		if after := len(n.Thoughts.GetThoughts()); after != before+1 {
			t.Errorf("%s thought created %d extra thoughts; want none", tc.role, after-before-1)
		}
	}
}

// TestPlanningSmallPromptRunsAsItselfWithAssessmentRecorded: an ordinary
// thought records a self assessment and creates nothing.
func TestPlanningSmallPromptRunsAsItselfWithAssessmentRecorded(t *testing.T) {
	runner := &gatedRunner{}
	n := planningNavi(t, WithRunner(runner))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Priority: 4, Prompt: "Say hello."}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "t1", "complete")
	got, err := n.Thoughts.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeSelf) {
		t.Fatalf("plan_shape = %q, want self", got.Metadata[thought.MetadataPlanShape])
	}
	if got.Metadata[thought.MetadataPlanChildren] != "" {
		t.Fatalf("plan_children = %q, want none", got.Metadata[thought.MetadataPlanChildren])
	}
	if !strings.Contains(got.Metadata[thought.MetadataPlanReason], "fits one thought") {
		t.Errorf("plan_reason = %q, want the self assessment", got.Metadata[thought.MetadataPlanReason])
	}
	if thoughts := n.Thoughts.GetThoughts(); len(thoughts) != 1 {
		t.Fatalf("queue holds %d thoughts, want only the parent", len(thoughts))
	}
}

// TestPlanningSkipsCheckFollowUpsButSplitsOrdinaryOnes pins the exclusion in
// planFirstStep (ADR 0016 decision 3, ADR 0056) from both sides. The prompt in
// both cases is one the heuristic scores as a plan, so the only thing that can
// keep the first case from splitting is the check-follow-up guard: a follow-up
// that tripped Assess would mint its own verify-<planID>, a check spawning a
// check.
//
//   - Case A: the follow-up depends on a synthesized check, so
//     isCheckFollowUp recognises it through its durable depends_on edge and
//     planFirstStep returns before assessing anything — it records no plan
//     metadata and creates no children.
//   - Case B: the same prompt on an ordinary follow-up (no check ancestry)
//     still splits, so a blanket "never split a follow-up" would fail here.
func TestPlanningSkipsCheckFollowUpsButSplitsOrdinaryOnes(t *testing.T) {
	alice := planningAlice(t)
	runner := &gatedRunner{hold: make(chan struct{}), held: make(chan struct{})}
	origin, info := aliceOrigin()
	now := time.Now().UTC()

	// The closing check has already finished, so it is not claimable; the
	// worker's first thought is the follow-up. It is seeded straight into the
	// thought store because the queue refuses to adopt a finished thought via
	// Enqueue.
	st := seedStore(t, &thought.Thought{
		ID: "verify-1", Prompt: "check the plan", Priority: 4,
		Status:    thought.ThoughtComplete,
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleVerification},
		CreatedAt: now, UpdatedAt: now,
	})
	n := planningNaviForAlice(t, alice,
		Allows(Enqueue(), Call("todo_read"), Call("todo_write"), Call("shell_exec")),
		WithMaxTurns(2), WithRunner(runner), WithThoughtStore(st))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "f1", Prompt: "1. Read the notes\n2. Update the config", Priority: 4,
		DependsOn: []string{"verify-1"}, Origin: origin, OriginInfo: info,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// planFirstStep runs before the runner, so a held run means the assessment
	// has already happened.
	waitHeld(t, runner)

	got, err := n.Thoughts.GetThought("f1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata[thought.MetadataPlanChildren] != "" {
		t.Fatalf("check follow-up split into %q; a follow-up of a check must not be planned",
			got.Metadata[thought.MetadataPlanChildren])
	}
	if shape := got.Metadata[thought.MetadataPlanShape]; shape == string(thought.PlanShapeChain) {
		t.Fatalf("plan_shape = %q for a check follow-up, want no plan", shape)
	}
	if held := n.Thoughts.GetThoughts(); len(held) != 2 {
		t.Fatalf("queue holds %d thoughts; the check follow-up must create none", len(held))
	}

	close(runner.hold)
	waitStatus(t, n, "f1", "complete")

	// Case B: the same prompt on an ordinary follow-up — one that depends on a
	// thought but not on a check — must still split.
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "prev", Prompt: "an earlier ordinary step", Priority: 4,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t2", Prompt: "1. Read the notes\n2. Update the config", Priority: 4,
		DependsOn: []string{"prev"}, Origin: origin, OriginInfo: info,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	parent := waitPlanMetadata(t, n, "t2", thought.MetadataPlanChildren)
	if parent.Metadata[thought.MetadataPlanShape] != string(thought.PlanShapeChain) {
		t.Fatalf("ordinary follow-up plan_shape = %q, want chain: the exclusion must not be a blanket never-split",
			parent.Metadata[thought.MetadataPlanShape])
	}
	if parent.Metadata[thought.MetadataPlanChildren] == "" {
		t.Fatal("ordinary follow-up created no children; the exclusion is too broad")
	}
}
