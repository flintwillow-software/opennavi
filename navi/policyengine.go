package navi

import (
	"fmt"
	"sort"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the ENGINE half of ADR 0060 (decisions 3 and 8): given the
// compiled policy document the loader produced (policydocload.go) and the
// resolved principal a trust source supplied (principal.go), it answers one
// authorization question — allow or deny — in the Decide shape ADR 0021
// decision 11 and ADR 0022 decision 6 already use.
//
// It is PURE: no I/O, no store, no clock of its own, no reload. The document is
// compiled before it reaches here (the loader clamps it to the compiled
// surface), the principal is resolved before it reaches here (the trust source
// supplies claims, groups, and attached bundle names), and the request facts
// arrive on the RequestContext. That is deliberate: the engine is a function
// from three values to a Decision, so every rule below is testable on its own
// and evaluation never depends on ambient state.
//
// Three things are load-bearing and worth stating before the code:
//
//   - ACTION, RESOURCE, AND CONDITION MATCHING HAPPEN AT LOAD. The loader
//     expands every (action, resource) rule into concrete capabilities over the
//     compiled surface and compiles the conditions into the condition
//     vocabulary, so the engine matches a concrete Capability by equality
//     (Capability.covers) and asks the compiled conditions directly. It does
//     NOT re-walk resource paths or re-parse conditions — a second matcher
//     would be a second answer to the same question, and the two would drift.
//
//   - THE BUNDLE UNION IS THE INHERITANCE MODEL (ADR 0060 decision 2a). A
//     principal's effective policy is the union of the bundles attached to it
//     and to every group it belongs to, and the trust-store half of that union
//     is computed by the STORE, not here: Principal.Policies() already carries
//     the transitive principal+group union (U3, NAVI-953). The engine adds the
//     document's own `attachments:` half and stops.
//
//   - DENY WINS, ALLOW IS REQUIRED, DEFAULT DENY. Nothing here is "permit
//     unless", and a document that grants nothing grants nothing.

// PolicyEngine evaluates a compiled policy document against a resolved
// principal (ADR 0060 decisions 3 and 8). It holds the compiled document and
// nothing else: it is immutable after construction, so one engine can answer
// concurrent decisions.
type PolicyEngine struct {
	doc *CompiledDocument
}

// NewPolicyEngine builds an engine over a compiled document. A nil document is
// legal and means ZERO TRUST (ADR 0060 decision 2): the navi has loaded no
// policy, so every decision is a denial. Fail closed, never "allow all".
func NewPolicyEngine(doc *CompiledDocument) *PolicyEngine {
	return &PolicyEngine{doc: doc}
}

// PolicyRequest is one authorization question: who is asking, what it wants,
// and the request facts a condition is evaluated against (ADR 0060 decision 3,
// ADR 0022 decision 6).
type PolicyRequest struct {
	// Principal is the RESOLVED acting principal — its ref, claims, groups,
	// and attached bundle names. Nil is an unauthenticated request.
	Principal *Principal
	// Capability is what it wants to do, as the compiled vocabulary names it.
	Capability Capability
	// Context carries the request facts (channel, transport, source address,
	// time). Evaluate sets Context.Principal from Principal, so the caller
	// cannot supply a second, conflicting principal.
	Context RequestContext
}

// Evaluate answers one decision (ADR 0060 decision 3): explicit deny wins over
// any allow, an allow is required, and the default is deny.
func (e *PolicyEngine) Evaluate(req PolicyRequest) Decision {
	if e == nil || e.doc == nil {
		return Decision{Reason: "no policy is loaded (zero trust)"}
	}

	ctx := req.Context
	ctx.Principal = req.Principal

	stmts := e.applicable(req.Principal)
	if len(stmts) == 0 {
		return Decision{Reason: fmt.Sprintf("no policy statement applies to %s", principalOrNone(req.Principal))}
	}

	// (i) An explicit deny wins over ANY allow, across the whole union — the
	// statement may come from any bundle the principal holds or from the flat
	// list, and it does not matter which: deny is deny.
	for _, st := range stmts {
		if st.stmt.Effect != EffectDeny {
			continue
		}
		if statementApplies(st.stmt, req.Capability, ctx) {
			return Decision{
				Reason:  fmt.Sprintf("%s is explicitly denied by %s", req.Capability, st.label),
				Matched: st.label,
			}
		}
	}

	// (ii) An allow is required.
	for _, st := range stmts {
		if st.stmt.Effect != EffectAllow {
			continue
		}
		if statementApplies(st.stmt, req.Capability, ctx) {
			return Decision{Allowed: true, Matched: st.label}
		}
	}

	// (iii) Default deny.
	return Decision{Reason: fmt.Sprintf("no statement grants %s", req.Capability)}
}

// effectiveBundles resolves the bundle names a principal holds (ADR 0060
// decision 2a): the union of
//
//   - the trust-store half, Principal.Policies() — the bundles attached to the
//     principal's own entry and to every group that reaches it, over the
//     transitive group closure. The STORE computes that union; the names are
//     opaque to it, so resolving them is this engine's job; and
//   - the document's own `attachments:` half — every attachment whose subjects
//     match the principal by reference, by group, or by claim.
//
// The result is deduplicated and sorted, so the applicable-statement order
// below is deterministic. A name that is not a bundle in the document is
// IGNORED — the store carries names it neither resolves nor validates, and a
// name with no bundle matches nothing (fail closed). That is not an error.
func (e *PolicyEngine) effectiveBundles(who *Principal) []string {
	seen := map[string]bool{}
	if who != nil {
		for _, name := range who.Policies() {
			seen[name] = true
		}
	}
	for _, a := range e.doc.Attachments {
		for _, s := range a.Subjects {
			if subjectMatches(s, who) {
				seen[a.Bundle] = true
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// engineStatement is one applicable statement and the label that names where it
// came from, for the decision's Reason and Matched.
type engineStatement struct {
	stmt  CompiledStatement
	label string
}

// applicable returns the statements that bear on this principal, in a
// deterministic order (ADR 0060 decision 2a): every statement of every bundle
// the principal holds, bundle names in sorted order and statements in document
// order, followed by the document's flat statements that name the principal.
//
// A BUNDLE statement carries no subjects of its own — the ATTACHMENT named the
// holders — so it is included wholesale. A FLAT statement names its own
// principals, so it is included only when one of its subjects matches.
func (e *PolicyEngine) applicable(who *Principal) []engineStatement {
	var out []engineStatement
	for _, name := range e.effectiveBundles(who) {
		bundle, ok := e.doc.Bundles[name]
		if !ok {
			// A name the document does not define matches nothing. Fail
			// closed: the attachment is inert rather than an error (the store
			// carries bundle names opaquely).
			continue
		}
		for _, st := range bundle.Statements {
			out = append(out, engineStatement{stmt: st, label: "bundle:" + name})
		}
	}
	for _, st := range e.doc.Statements {
		if !anySubjectMatches(st.Subjects, who) {
			continue
		}
		out = append(out, engineStatement{stmt: st, label: "statement"})
	}
	return out
}

// statementApplies reports whether a statement bears on the request: at least
// one of its grants covers the capability and has every condition pass. Both
// halves are the compiled vocabulary's — Capability.covers for the verb and
// target (including the wildcard and the pub/sub namespace prefix) and
// conditionsPass for the conditions — so the engine re-implements neither.
func statementApplies(st CompiledStatement, cap Capability, ctx RequestContext) bool {
	for _, g := range st.Capabilities {
		if g.applies(cap, ctx) {
			return true
		}
	}
	return false
}

// subjectMatches reports whether a subject expression names this principal
// (ADR 0060 decision 3).
//
//   - "*" matches everyone, an unauthenticated request included. A statement
//     attached to everyone therefore reaches a request with no principal; that
//     is what "*" means, and a deployment that wants to keep unauthenticated
//     requests out scopes the statement with a condition (a channel or a
//     transport) rather than relying on the principal match.
//   - a REFERENCE matches the principal's own ref, or — when it names a GROUP —
//     any principal the trust source placed in that group. Because the store's
//     group membership is the TRANSITIVE closure (ADR 0060 decision 1), a
//     reference to a parent group matches a member of a nested child group
//     without the engine walking anything.
//   - a CLAIM match compares against the claims the trust source resolved.
func subjectMatches(s Subject, who *Principal) bool {
	switch s.Kind {
	case SubjectEveryone:
		return true
	case SubjectRef:
		if who == nil {
			return false
		}
		if who.Ref() == s.Ref {
			return true
		}
		return s.Ref.Kind() == principal.KindGroup && who.InGroup(s.Ref)
	case SubjectClaim:
		if who == nil {
			return false
		}
		return who.Claims()[s.ClaimName] == s.ClaimValue
	}
	return false
}

// anySubjectMatches reports whether any of a statement's subjects names the
// principal. An empty list matches nobody — a flat statement is required to
// name its principals at parse time, so this only arises for a bundle
// statement, which the caller never passes here.
func anySubjectMatches(subjects []Subject, who *Principal) bool {
	for _, s := range subjects {
		if subjectMatches(s, who) {
			return true
		}
	}
	return false
}
