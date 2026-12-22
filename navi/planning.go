package navi

import (
	"fmt"
	"slices"
	"strings"

	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
)

// This file is the runtime half of pre-run planning (ADR 0052 decisions 1, 2
// and 5): the heuristic assessment itself lives in thought.Assess (pure and
// deterministic); this seam runs it as the thought's first step inside the
// thought, checks the requesting principal's compiled policy and mode for the
// parent and for each child, and — when the estimate is a split — emits the
// child plan into the existing graph (child thoughts, depends_on edges,
// metadata). There is no planner model call and no "planning mode".
//
// The model decides the work; the runtime decides the envelope. The
// heuristic's count and shape are an estimate, not a cap, and a child refused
// at the policy gate is not enqueued (ADR 0052 decision 2). Every child
// carries the implicit creator edge (NAVI-657, ADR 0052 decision 7), so the
// parent runs as the plan's head and the children stay locked behind it until
// the parent completes.

// planFirstStep is the thought's first step inside the thought: it runs before
// the model does any work, makes no provider call, and records its assessment
// on the thought so "why did this split" is answerable. A thought already
// assessed (a retry/resume), a child a plan created, and a verification,
// cleanup, or conversation are not planned.
func (n *Navi) planFirstStep(t *thought.Thought) {
	if t == nil || n.Thoughts == nil {
		return
	}
	if t.Metadata[thought.MetadataPlanShape] != "" || t.Metadata[thought.MetadataPlanParent] != "" {
		return
	}
	if t.IsVerification() || t.IsMemoryCleanup() || t.IsConversation() {
		return
	}
	// The check-follow-up class is excluded here too (ADR 0016 decision 3;
	// ADR 0055): a follow-up that tripped Assess would split and mint its own
	// verify-<planID>, which is a check spawning a check. A follow-up is
	// recognised from its durable depends_on edge, so read the snapshot for
	// that edge — planFirstStep has no snapshot parameter of its own, and the
	// nil-queue guard above already ran.
	byID := make(map[string]*thought.Thought)
	for _, o := range n.Thoughts.GetThoughts() {
		byID[o.ID] = o
	}
	if isCheckFollowUp(t, byID) {
		return
	}

	assessment := thought.Assess(t.ID, t.Prompt, thought.PlanSignals{
		PromptTokens:    n.countTokens(planningPromptText(t)),
		AssembledTokens: n.countTokens(t.Assembled),
		MaxTurns:        n.planningMaxTurns(),
		ContextBudget:   n.thoughtBudget,
	})

	if assessment.Shape == thought.PlanShapeSelf {
		n.recordPlanMetadata(t, map[string]string{
			thought.MetadataPlanShape:  string(assessment.Shape),
			thought.MetadataPlanScope:  assessment.Scope,
			thought.MetadataPlanReason: assessment.Reason,
		})
		return
	}

	// The parent's own request: the runtime is about to schedule work on the
	// principal's behalf, so the origin principal must hold the scheduling
	// capability under the parent's mode (ADR 0052 decision 2). A refusal
	// leaves the thought running as itself — per-call authorization still
	// governs its tools, and nothing is scheduled the principal may not cause.
	if err := n.authorizePlannedParent(t); err != nil {
		n.recordPlanMetadata(t, map[string]string{
			thought.MetadataPlanShape:   string(thought.PlanShapeSelf),
			thought.MetadataPlanScope:   assessment.Scope,
			thought.MetadataPlanReason:  fmt.Sprintf("not split: %v (heuristic read %s: %s)", err, assessment.Shape, assessment.Reason),
			thought.MetadataPlanRefused: "parent",
		})
		return
	}

	created, refused := n.emitPlannedChildren(t, assessment)
	meta := map[string]string{
		thought.MetadataPlanShape:  string(assessment.Shape),
		thought.MetadataPlanScope:  assessment.Scope,
		thought.MetadataPlanReason: assessment.Reason,
	}
	if len(created) > 0 {
		meta[thought.MetadataPlanChildren] = strings.Join(created, ",")
	}
	if len(refused) > 0 {
		meta[thought.MetadataPlanRefused] = strings.Join(refused, ",")
	}
	n.recordPlanMetadata(t, meta)
}

// planningMaxTurns is the effective round-trip ceiling the run will use (the
// agent's own default when WithMaxTurns is unset), so the heuristic reads the
// same ceiling AgentConfig.MaxTurns receives (ADR 0052 decision 6).
func (n *Navi) planningMaxTurns() int {
	if n.maxTurns > 0 {
		return n.maxTurns
	}
	return agent.DefaultMaxTurns
}

// planningPromptText is what the run's user turn carries: the prompt plus its
// accumulated context. The heuristic sizes this against the context ceiling.
func planningPromptText(t *thought.Thought) string {
	if t.Context == "" {
		return t.Prompt
	}
	return t.Prompt + "\n\n" + t.Context
}

// authorizePlannedParent checks the parent's own request: the origin
// principal must hold the scheduling capability under the thought's mode.
func (n *Navi) authorizePlannedParent(t *thought.Thought) error {
	return n.authorizeCapabilitySession(n.originActor(t), Enqueue(), n.sessionFor(t))
}

// emitPlannedChildren creates the assessment's children in plan order through
// the queue's own door (Enqueue → validateDeps), each one gated against the
// requesting principal first. A child refused at the gate is not enqueued; a
// stage whose planned predecessor was refused is skipped rather than silently
// re-rooted or left joining nothing. Created ids and refused stage labels are
// returned for the assessment metadata.
func (n *Navi) emitPlannedChildren(parent *thought.Thought, a thought.PlanAssessment) (created, refused []string) {
	ids := make([]string, len(a.Children))
	for i, pc := range a.Children {
		if len(pc.DependsOn) > 0 {
			available := 0
			for _, dep := range pc.DependsOn {
				if dep >= 0 && dep < len(ids) && ids[dep] != "" {
					available++
				}
			}
			if available == 0 {
				refused = append(refused, pc.Stage+"(upstream refused)")
				continue
			}
		}

		child := n.newPlannedChild(parent, a.Shape, i, pc, ids)
		if err := n.authorizePlannedChild(child, pc.Intent); err != nil {
			n.log.Info("planning: child refused by policy", "parent", parent.ID, "stage", pc.Stage, "err", err)
			refused = append(refused, pc.Stage)
			continue
		}
		if err := n.Thoughts.Enqueue(child); err != nil {
			n.log.Error("planning: child not enqueued", "parent", parent.ID, "stage", pc.Stage, "err", err)
			refused = append(refused, pc.Stage)
			continue
		}
		ids[i] = child.ID
		created = append(created, child.ID)
	}
	return created, refused
}

// newPlannedChild builds one child thought record. The id is derived from the
// parent and stage index so a replay cannot create a duplicate; the child
// inherits the parent's verified origin, request facts, lineage (ADR 0022
// decision 3), mode, model, and declared skills; and it carries both the
// explicit stage edges and the implicit creator edge (ADR 0052 decision 7)
// that keeps it blocked behind the parent.
func (n *Navi) newPlannedChild(parent *thought.Thought, shape thought.PlanShape, index int, pc thought.PlannedChild, ids []string) *thought.Thought {
	child := &thought.Thought{
		ID:       fmt.Sprintf("plan-%s-%02d", parent.ID, index+1),
		Prompt:   pc.Prompt,
		Status:   thought.ThoughtPending,
		Priority: parent.Priority,
		Mode:     parent.Mode,
		Provider: parent.Provider,
		Model:    parent.Model,
		Skills:   append([]string(nil), parent.Skills...),
		Metadata: map[string]string{
			thought.MetadataOrigin:      thought.OriginSelf,
			thought.MetadataPlanParent:  parent.ID,
			thought.MetadataPlanShape:   string(shape),
			thought.MetadataPlanStage:   pc.Stage,
			thought.MetadataPlanIntent:  string(pc.Intent),
			thought.MetadataImplicitDep: parent.ID,
		},
	}
	child.InheritFrom(parent)
	deps := make([]string, 0, len(pc.DependsOn)+1)
	for _, dep := range pc.DependsOn {
		if dep >= 0 && dep < len(ids) && ids[dep] != "" {
			deps = append(deps, ids[dep])
		}
	}
	if !slices.Contains(deps, parent.ID) {
		deps = append(deps, parent.ID)
	}
	child.DependsOn = deps
	return child
}

// authorizePlannedChild is the per-child policy gate (ADR 0052 decision 2):
// the child is inherited from the parent AND re-checked, not inherited alone.
// It evaluates the requesting principal — the child's inherited Origin,
// narrowed by the child's inherited mode session — against:
//
//  1. Enqueue: the principal may cause this child to be scheduled at all;
//  2. the mode selection: a mode may not exceed the principal's own policy
//     (validateModeSelection, the door's existing check);
//  3. the stage's access class: the principal may exercise a tool at the
//     access level the heuristic read for the child's work, within the
//     child's mode. A tool with no declared surface (a navi with no tools)
//     imposes nothing; an unspecified intent adds no access requirement.
func (n *Navi) authorizePlannedChild(child *thought.Thought, intent thought.StageIntent) error {
	actor := n.originActor(child)
	session := n.sessionFor(child)
	if err := n.authorizeCapabilitySession(actor, Enqueue(), session); err != nil {
		return err
	}
	if err := n.validateModeSelection(child); err != nil {
		return err
	}
	need := planningAccess(intent)
	if need == tool.AccessAny {
		return nil
	}
	declaredTools := n.Tools.All()
	if len(declaredTools) == 0 {
		return nil
	}
	for _, declared := range declaredTools {
		if declared.Def.Access < need {
			continue
		}
		if !n.modePermitsTool(child.Mode, declared) {
			continue
		}
		if n.authorizeCapabilitySession(actor, Call(declared.Def.Name), session) == nil {
			return nil
		}
	}
	return fmt.Errorf("%w: child %s (%s): %s work needs %s access, which %s may not exercise under mode %q",
		portal.ErrUnauthorized, child.ID, child.Metadata[thought.MetadataPlanStage],
		intent, need, actor.Who, child.Mode)
}

// planningAccess maps a stage's intent class to the lowest tool access level
// that can carry it out. Unspecified imposes no extra requirement.
func planningAccess(intent thought.StageIntent) tool.ToolAccess {
	switch intent {
	case thought.IntentRead:
		return tool.AccessReadOnly
	case thought.IntentWrite:
		return tool.AccessWrite
	case thought.IntentExecute:
		return tool.AccessExecute
	default:
		return tool.AccessAny
	}
}

// modePermitsTool reports whether a thought's mode admits one declared tool,
// using the same rules as modeSession: the declared subset and the mode's
// permission policy. An empty mode is the navi default and permits every
// declared tool; an unknown mode permits nothing (fail closed).
func (n *Navi) modePermitsTool(mode string, declared tool.Tool) bool {
	if mode == "" {
		return true
	}
	m, ok := n.Modes.Get(mode)
	if !ok {
		return false
	}
	if requested := setOf(m.Tools); len(requested) > 0 {
		if _, ok := requested[declared.Def.Name]; !ok {
			return false
		}
	}
	return m.Permissions.PermitsTool(declared.Def.Name) && m.Permissions.Permits(declared.Def.Access)
}

// recordPlanMetadata writes the assessment to the thought's durable record
// through the queue (the queue owns the record; the worker holds a clone) and
// mirrors it onto the clone so the run's own prompt can tell the plan's head
// what it heads.
func (n *Navi) recordPlanMetadata(t *thought.Thought, meta map[string]string) {
	if len(meta) == 0 {
		return
	}
	if err := n.Thoughts.MergeMetadata(t.ID, meta); err != nil {
		n.log.Error("planning: record metadata", "thought", t.ID, "err", err)
	}
	if t.Metadata == nil {
		t.Metadata = make(map[string]string, len(meta))
	}
	for k, v := range meta {
		t.Metadata[k] = v
	}
}
