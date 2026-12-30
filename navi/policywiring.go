package navi

import (
	"fmt"
	"strings"

	"github.com/flintwillow-software/opennavi/object"
)

// This file wires the compiled policy into the navi (ADR 0021 decisions 3 and
// 11): the build-time declarations (n.Roles, n.Groups) and the assembly step
// that derives the ceiling and compiles them against it.

// CompilePolicy derives the capability ceiling from what the navi declares and
// compiles the declared roles and groups against it (ADR 0033). It is the
// public compile step: an author may compile and inspect a navi's policy
// WITHOUT serving it, which is what makes a composition-time authorization
// check possible.
//
// It depends only on declarations — the tool catalog, the exposed types, and
// the declared roles and groups — so it is available as soon as the
// declarations are complete, and it is idempotent: calling it again after a
// late declaration recompiles from the current set. It runs at assembly too
// (after every declaration and before the navi freezes), so a policy naming
// something undeclared fails the run rather than being discovered per request.
//
// Validate also compiles, so an author who validates gets a usable Policy.
func (n *Navi) CompilePolicy() error { return n.compilePolicy() }

// compilePolicy is the one compile step; CompilePolicy and assemble both call
// it, so there is a single definition of what "compiled" means.
func (n *Navi) compilePolicy() error {
	// The served declaration is composed FIRST (ADR 0064 decision 2): its
	// operations join the derived ceiling as `call:<service>.<op>`, so a role
	// granting one is inside the ceiling by construction and a grant naming an
	// operation the navi does not serve fails the compile (ADR 0021 decision 11,
	// ADR 0033). A malformed declaration fails here too, which is where a
	// declaration error belongs.
	if err := n.ensureService(); err != nil {
		return err
	}
	policy, err := NewPolicy(n.capabilityCeiling(), n.Roles.All(), n.Groups.All())
	if err != nil {
		return fmt.Errorf("navi: policy: %w", err)
	}
	n.policy = policy
	return nil
}

// memoryToolNames are the tools the short-term-memory service assembles during
// Run. They are declared once, here, so the derived ceiling and the policy
// document's structured surface (navi/policydocload.go) cannot drift.
var memoryToolNames = []string{
	"stm_write", "ltm_write", "ltm_search", "ltm_read", "ltm_prune", "ltm_backfill",
}

// capabilityCeiling is the navi's derived capability ceiling: every declared
// tool, and every exposed type with its fields and actions. Deriving it is what
// makes the referential rule true by construction — a capability naming
// anything else is outside the ceiling, so no policy can grant it.
func (n *Navi) capabilityCeiling() CapabilitySet {
	tools := n.Tools.All()
	toolNames := make([]string, 0, len(tools))
	for _, t := range tools {
		toolNames = append(toolNames, t.Def.Name)
	}
	// Memory tools are assembled during Run (assembleMemory), not at
	// declaration time. When WithShortTermMemory() is set they WILL exist at
	// runtime, so the ceiling must account for them now — otherwise a role
	// cannot grant call:stm_write because it exceeds the ceiling at Validate()
	// time (NAVI-656).
	if n.shortTermMemory {
		toolNames = append(toolNames, memoryToolNames...)
	}
	regs := n.Types.All()
	types := make([]object.Type, 0, len(regs))
	for _, reg := range regs {
		types = append(types, reg.Type)
	}
	// The declared peers contribute send:<peer> and pub:/sub: over their
	// scopes (ADR 0031 decision 7, ADR 0042 decision 6). A navi with no peers
	// derives no peer capabilities, so a peerless navi's ceiling is unchanged.
	ceiling := CeilingFromDeclarations(types, toolNames, n.Peers())
	// The navi's OWN declared topics contribute pub:/sub: over each topic
	// (NAVI-761, ADR 0070; ADR 0031 decision 7). A topic the navi declares to
	// join is one it may publish on and subscribe to; a topic it does not
	// declare contributes nothing, so the referential rule holds by construction
	// exactly as it does for a peer's scopes.
	ceiling.Allow = append(ceiling.Allow, Allows(TopicCapabilities(n.peerTopics)...)...)
	// The service this navi SERVES contributes `call:<service>.<op>` for each
	// declared operation (ADR 0064 decision 3): a navi provider's exposure is
	// authorized by the SAME referential rule every other capability obeys, so a
	// policy grant naming an operation the navi does not serve is outside the
	// ceiling and one naming an operation it does serve is inside it by
	// construction. A navi that serves no service contributes nothing, so its
	// ceiling is unchanged.
	ceiling.Allow = append(ceiling.Allow, Allows(ServiceCapabilities(n.serviceDecl)...)...)
	return ceiling
}

// Policy returns the compiled policy, or nil when nothing has compiled it yet.
// Both Validate and CompilePolicy clear the nil case, so an author who wants to
// inspect a policy without serving calls one of them first (ADR 0033). It is
// core navi: a portal never sees it, and asks the navi instead (ADR 0021,
// "Consequences"; ADR 0022 decision 8).
func (n *Navi) Policy() *Policy { return n.policy }

// validateRole checks a declared role.
func validateRole(r Role) error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("%w: role has an empty name", ErrInvalidRole)
	}
	if err := r.Holds.Validate(); err != nil {
		return err
	}
	return r.Grants.Validate()
}

// validateGroup checks a declared group.
func validateGroup(g *Group) error {
	if g == nil {
		return fmt.Errorf("%w: nil group", ErrInvalid)
	}
	if err := g.Ref().Validate(); err != nil {
		return err
	}
	return g.Grants().Validate()
}
