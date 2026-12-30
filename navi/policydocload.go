package navi

import (
	"fmt"
	"sort"
	"strings"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/tool"
)

// This file is the LOADER half of ADR 0060 (decisions 5 and 6): it takes a
// parsed document (policydoc.go, policydocpath.go) and the navi's COMPILED
// capability surface and produces the compiled document an evaluating engine
// consumes. The clamp is the whole point — a resource naming something the
// navi does not compile is a loud load error, and a wildcard expands only over
// what IS compiled — so no document can make a tool appear. That is a
// referential-validity clamp, not a policy decision: the binary states what
// exists, the document states who may reach it (ADR 0060 decision 5).
//
// The loader is PURE: bytes plus a structured surface in, a compiled document
// out. The surface is a plain value (policySurface), so the whole thing is
// unit-testable with no navi; Navi.LoadPolicyDocument is the thin
// declaration-reading wrapper. The loader never evaluates anything — that is
// the engine's job (ADR 0060 decision 8, U2).

// ── the compiled document ───────────────────────────────────────────────

// CompiledDocument is what the loader produces: the document's bundles, its
// attachments, and its flat statements, with every resource expanded over the
// compiled surface. The engine evaluates this; the loader does not.
type CompiledDocument struct {
	// Bundles are the named statement lists, compiled. The map key is the
	// bundle name, exactly as the document wrote it.
	Bundles map[string]CompiledBundle
	// Attachments bind a bundle to the subjects that hold it.
	Attachments []CompiledAttachment
	// Statements are the document's flat, unattached statements, compiled.
	Statements []CompiledStatement
}

// CompiledBundle is one named statement list, compiled.
type CompiledBundle struct {
	// Statements are the bundle's statements, in document order.
	Statements []CompiledStatement
}

// CompiledStatement is one statement with its subjects parsed and its
// resources expanded over the compiled surface. A statement naming a resource
// that matched nothing compiled never reaches here: it is a load error.
type CompiledStatement struct {
	// Effect is allow or deny.
	Effect Effect
	// Subjects are the parsed subject expressions. A bundle statement's list
	// may be empty (the attachment names the holders).
	Subjects []Subject
	// Capabilities are the statement's grants, each carrying the statement's
	// compiled conditions. Expansion IS the clamp: every one of these is a
	// capability the compiled surface actually offers.
	Capabilities []Grant
}

// CompiledAttachment binds a compiled bundle to the subjects that hold it.
type CompiledAttachment struct {
	// Bundle names the bundle the subjects hold.
	Bundle string
	// Subjects are the parsed subject expressions.
	Subjects []Subject
}

// ── the compiled surface ────────────────────────────────────────────────

// policySurface is the navi's compiled capability surface in a form the loader
// can walk: the declared tools, the exposed types with their fields'
// sensitivity and their details and actions, the portals, and the peers with
// their scopes — plus the derived ceiling itself, so the defensive clamp has
// something to check against. It is a plain value, which is what keeps
// compilePolicyDocument pure and unit-testable.
//
// Every resource the surface offers maps to a capability the compiled ceiling
// already contains, and that is deliberate: it is what makes the clamp hold by
// construction. A declared thing with no ceiling capability is absent from the
// surface — a served service's `call:<svc>.<op>` (no path names it yet; ADR
// 0060 decision 4 leaves it to a later unit) and the presence gate before its
// type lands (ADR 0060 decision 7, U5). Nothing may be granted by a path that
// does not exist, and a document naming one is a loud load error.
type policySurface struct {
	naviName string
	tools    []string
	types    []typeSurface
	portals  []string
	peers    []principal.Ref
	scopes   []string
	ceiling  CapabilitySet
}

// typeSurface is one exposed type: its fields (with sensitivity), its details
// (with the type each reads), and its declared actions.
type typeSurface struct {
	name string
	// pathless marks a type that has NO `types/<name>` path of its own — the
	// presence carve-out (ADR 0060 decision 7, isPathlessType): it is
	// addressable only at its own path kind (`navi/<n>/presence`), so a grant
	// on `types/*` cannot reach it and its grant cannot reach types.
	pathless bool
	fields   []fieldSurface
	details  []detailSurface
	actions  []string
}

// fieldSurface is one field, and whether it is sensitive — a sensitive field
// is its own grant, and prefix inheritance does not reach it (ADR 0022
// decision 7; Path.Covers).
type fieldSurface struct {
	name      string
	sensitive bool
}

// detailSurface is one detail collection and the type it reads.
type detailSurface struct {
	name   string
	target string
}

// compiledResource is one thing the surface offers, addressed by the path
// grammar: a path and the capability it stands for. The two are paired
// explicitly rather than derived from the kind because one path can carry more
// than one capability — a topic scope is both `pub:` and `sub:`.
type compiledResource struct {
	path Path
	cap  Capability
}

// resources enumerates the surface as path/capability pairs: the set a
// document's rules are expanded over. A path may appear twice with different
// capabilities (a topic scope), and a capability may be reachable by two paths
// (a detail reads its target type, which is itself addressable).
func (s policySurface) resources() []compiledResource {
	var out []compiledResource
	add := func(p Path, c Capability) {
		out = append(out, compiledResource{path: p, cap: c})
	}
	navi := s.naviName

	for _, name := range s.tools {
		add(Path{Navi: navi, Kind: PathTools, Tool: name}, Call(name))
	}

	registered := make(map[string]bool, len(s.types))
	for _, ty := range s.types {
		registered[ty.name] = true
	}
	for _, ty := range s.types {
		// A PATHLESS type (the presence gate) offers NO `types/...` resource
		// at all — not its type, not its fields, not its details. It is
		// addressable only at its own path kind (`navi/<n>/presence`), so
		// `types/*` cannot reach it and a presence grant cannot reach types
		// (ADR 0060 decision 7). Every other type is addressable at
		// `types/<name>`.
		if ty.pathless {
			continue
		}
		add(Path{Navi: navi, Kind: PathTypes, Type: ty.name}, Read(ty.name))
		for _, f := range ty.fields {
			add(Path{Navi: navi, Kind: PathTypes, Type: ty.name,
				Form: FormField, Member: f.name, Sensitive: f.sensitive},
				ReadField(ty.name, f.name))
		}
		for _, d := range ty.details {
			// A detail is SUGAR: the object surface authorizes a detail read
			// as a read of the detail's TARGET type (navi/types.go), so the
			// path expands to the same capability `types/<target>` names. A
			// detail naming a type the navi does not expose reads nothing, so
			// it offers no path.
			if !registered[d.target] {
				continue
			}
			add(Path{Navi: navi, Kind: PathTypes, Type: ty.name,
				Form: FormDetail, Member: d.name},
				Read(d.target))
		}
		for _, a := range ty.actions {
			add(Path{Navi: navi, Kind: PathTypes, Type: ty.name,
				Form: FormAction, Member: a},
				Act(ty.name, a))
		}
	}

	// The presence gate (ADR 0060 decision 7): the presence TYPE is addressable
	// only here, at `navi/<n>/presence`, which grants `read:presence`. It is
	// NOT offered under `types/*` (the pathless carve-out above), so
	// visibility is its own grant and neither wildcard reaches the other.
	if registered[TypePresence] {
		add(Path{Navi: navi, Kind: PathPresence}, Read(TypePresence))
	}

	for _, name := range s.portals {
		if !pathableSegment(name) {
			continue
		}
		add(Path{Navi: navi, Kind: PathPortals, Portal: name}, Connect())
	}

	for _, ref := range s.peers {
		add(Path{Navi: navi, Kind: PathPeers, Peer: ref.String()}, Send(ref.String()))
	}
	for _, scope := range s.scopes {
		p, ok := topicPath(navi, scope)
		if !ok {
			// A scope the path grammar cannot express (more than two segments)
			// has no resource path; the capability stays in the ceiling but no
			// document can name it, exactly as a served operation cannot.
			continue
		}
		add(p, Pub(scope))
		add(p, Sub(scope))
	}

	// The two target-less verbs every navi has (ADR 0060 decision 4).
	add(Path{Navi: navi, Kind: PathQueue}, Enqueue())

	return out
}

// topicPath renders a declared scope as a topic path. The grammar allows
// `topics/<scope>[/<topic>]`, so a one- or two-segment scope has a path and a
// longer one does not.
func topicPath(navi, scope string) (Path, bool) {
	segs := strings.Split(strings.TrimSpace(scope), "/")
	switch len(segs) {
	case 1:
		if segs[0] == "" {
			return Path{}, false
		}
		return Path{Navi: navi, Kind: PathTopics, Scope: segs[0]}, true
	case 2:
		if segs[0] == "" || segs[1] == "" {
			return Path{}, false
		}
		return Path{Navi: navi, Kind: PathTopics, Scope: segs[0], Topic: segs[1]}, true
	}
	return Path{}, false
}

// pathableSegment reports whether a name can be written as a literal path
// segment. A component that describes itself with a character the grammar
// reserves (an anonymous portal, say) has no path, and is skipped rather than
// turned into a path no document could write.
func pathableSegment(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	return !strings.ContainsAny(name, "/*+")
}

// admitsVerb reports whether a rule path admits a verb. It is Path.AdmitsVerb
// with one addition: the whole-navi wildcard `navi/<n>/*` matches every kind
// and every descendant, so it admits every verb (ADR 0060 decision 4).
func admitsVerb(rule Path, verb Verb) bool {
	if rule.Kind == PathKind(Wildcard) {
		return true
	}
	return rule.AdmitsVerb(verb)
}

// ── the loader ──────────────────────────────────────────────────────────

// policyCompiler carries the surface (and its resources and ceiling) through
// one document's compilation.
type policyCompiler struct {
	surface   policySurface
	resources []compiledResource
}

// compilePolicyDocument compiles a parsed document against a surface. It is
// pure: no navi, no I/O, no evaluation. Its parameter is the navi's internal
// structured surface, so the public seam is Navi.LoadPolicyDocument; keeping
// the pure form separate is what makes every clamp rule testable on its own.
func compilePolicyDocument(surface policySurface, doc *PolicyDocument) (*CompiledDocument, error) {
	c := &policyCompiler{surface: surface, resources: surface.resources()}
	out := &CompiledDocument{Bundles: make(map[string]CompiledBundle, len(doc.Bundles))}

	// Bundles first, in a stable order so a diagnostic is reproducible.
	names := make([]string, 0, len(doc.Bundles))
	for name := range doc.Bundles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cb := CompiledBundle{}
		for i, st := range doc.Bundles[name] {
			cs, err := c.compileStatement(st)
			if err != nil {
				return nil, fmt.Errorf("bundle %q statement %d: %w", name, i, err)
			}
			cb.Statements = append(cb.Statements, cs)
		}
		if err := c.clamp(cb.Statements); err != nil {
			return nil, fmt.Errorf("bundle %q: %w", name, err)
		}
		out.Bundles[name] = cb
	}

	for i, st := range doc.Statements {
		cs, err := c.compileStatement(st)
		if err != nil {
			return nil, fmt.Errorf("statement %d: %w", i, err)
		}
		out.Statements = append(out.Statements, cs)
	}
	if err := c.clamp(out.Statements); err != nil {
		return nil, err
	}

	for i, a := range doc.Attachments {
		subjects, err := compileSubjects(a.Principals)
		if err != nil {
			return nil, fmt.Errorf("attachment %d: %w", i, err)
		}
		out.Attachments = append(out.Attachments, CompiledAttachment{Bundle: a.Bundle, Subjects: subjects})
	}
	return out, nil
}

// compileStatement expands one statement: its subjects are parsed, its
// conditions compiled, and every (action, resource) pair expanded over the
// compiled set. A resource naming nothing compiled — or an action that does
// not apply to its resource's kind — is an error.
func (c *policyCompiler) compileStatement(st Statement) (CompiledStatement, error) {
	out := CompiledStatement{Effect: st.Effect}

	subjects, err := compileSubjects(st.Principals)
	if err != nil {
		return out, err
	}
	out.Subjects = subjects

	when, err := compileConditions(st.Conditions)
	if err != nil {
		return out, err
	}
	if err := validateConditions(when); err != nil {
		return out, err
	}

	type action struct {
		verb     Verb
		wildcard bool
	}
	actions := make([]action, 0, len(st.Actions))
	for i, a := range st.Actions {
		v, wildcard, err := ParseAction(a)
		if err != nil {
			return out, fmt.Errorf("action %d: %w", i, err)
		}
		actions = append(actions, action{verb: v, wildcard: wildcard})
	}

	seen := make(map[string]bool)
	for i, raw := range st.Resources {
		rule, err := ParsePath(raw)
		if err != nil {
			return out, fmt.Errorf("resource %d: %w", i, err)
		}
		if err := c.checkNavi(rule, raw); err != nil {
			return out, fmt.Errorf("resource %d: %w", i, err)
		}
		rule, err = c.canonicaliseConnector(rule, raw)
		if err != nil {
			return out, fmt.Errorf("resource %d: %w", i, err)
		}
		for _, a := range actions {
			grants, err := c.expand(rule, raw, a.verb, a.wildcard)
			if err != nil {
				return out, fmt.Errorf("resource %d: %w", i, err)
			}
			for _, g := range grants {
				g.When = when
				key := g.Capability.String()
				if seen[key] {
					continue
				}
				seen[key] = true
				out.Capabilities = append(out.Capabilities, g)
			}
		}
	}
	return out, nil
}

// expand walks the compiled resources and collects the capabilities a rule
// authorizes. A rule matches a resource when its path covers it and the rule
// admits the resource's verb — the verb comes from the resource's KIND, which
// is why a `call` rule and a `read` rule on the same segments never meet.
//
// A LITERAL resource that matches nothing compiled is a load error naming the
// resource (ADR 0060 decision 5: loud, not a silent no-op). A WILDCARD resource
// that expands to nothing is allowed — a fleet document's `navi/+/tools/*` is a
// legal pattern for a navi with no such tools.
func (c *policyCompiler) expand(rule Path, raw string, verb Verb, wildcard bool) ([]Grant, error) {
	// The rule's KIND determines the verb: a non-wildcard action must be one
	// the rule's kind admits (ADR 0060 decision 4 — the pairwise check). The
	// whole-navi wildcard `navi/<n>/*` admits every verb, because it names
	// every kind.
	if !wildcard && !admitsVerb(rule, verb) {
		return nil, fmt.Errorf("%w: action %q does not apply to resource %q (its kind is %s)",
			ErrInvalid, verb, raw, rule.Kind)
	}
	var out []Grant
	for _, cr := range c.resources {
		if !rule.Covers(cr.path) {
			continue
		}
		// The verb comes from the RESOURCE's kind. A wildcard action takes
		// whatever the resource offers; a literal action must name that verb,
		// which is what keeps a `read` rule and an `act` rule on the same
		// segments from meeting.
		if !wildcard && cr.cap.Verb != verb {
			continue
		}
		out = append(out, Grant{Capability: cr.cap})
	}
	if len(out) == 0 && !rule.HasWildcard() {
		return nil, fmt.Errorf("%w: resource %q names nothing the navi compiles", ErrInvalid, raw)
	}
	return out, nil
}

// checkNavi enforces the per-navi referential rule (ADR 0060 decision 4): a
// LITERAL navi-name naming a DIFFERENT navi is a load error, because nothing is
// compiled under it and the clamp is per-navi. The literal this-navi name, "+",
// and a trailing-"*" prefix are all fine — a fleet document addresses every
// navi with `navi/+/...` or `navi/*`.
func (c *policyCompiler) checkNavi(p Path, raw string) error {
	if p.Navi == "+" || strings.HasSuffix(p.Navi, Wildcard) {
		return nil
	}
	if p.Navi == c.surface.naviName {
		return nil
	}
	return fmt.Errorf("%w: resource %q names navi %q, not this navi (%q)",
		ErrInvalid, raw, p.Navi, c.surface.naviName)
}

// canonicaliseConnector rewrites the `connectors/<name>[/tools/<tool>]` alias
// to its `tools/…` form AT LOAD (ADR 0060 decision 4), so a deny written one
// way blocks the other and there is no second spelling to bypass:
//
//	connectors/huly            -> tools/huly_*
//	connectors/huly/*          -> tools/huly_*
//	connectors/huly/tools/<t>  -> tools/<t>   (t must be in namespace huly)
//
// The compiled tool set is the authority: a connector path naming a namespace
// with no compiled tools is a LOAD ERROR (a typo is loud), and so is a tool
// that is not in the namespace the path claims. This is the one place a
// wildcard may not expand to nothing.
func (c *policyCompiler) canonicaliseConnector(p Path, raw string) (Path, error) {
	if p.Kind != PathConnectors {
		return p, nil
	}
	if isWildcardSegment(p.Connector) {
		return p, fmt.Errorf("%w: resource %q: a connector name must be a literal namespace", ErrInvalid, raw)
	}
	namespace := p.Connector
	inNamespace := false
	for _, name := range c.surface.tools {
		if toolNamespace(name) == namespace {
			inNamespace = true
			break
		}
	}
	if !inNamespace {
		return p, fmt.Errorf("%w: resource %q: connector namespace %q has no compiled tools",
			ErrInvalid, raw, namespace)
	}
	// The whole namespace (connectors/<name> or connectors/<name>/*) is the
	// namespace's tool prefix.
	if p.Tool == "" || isWildcardSegment(p.Tool) {
		return Path{Navi: p.Navi, Kind: PathTools, Tool: namespace + "_*"}, nil
	}
	// connectors/<name>/tools/<tool>: the tool must be in the namespace the
	// path claims, or the alias would reach a tool it does not name.
	if toolNamespace(p.Tool) != namespace {
		return p, fmt.Errorf("%w: resource %q: tool %q is not in connector namespace %q",
			ErrInvalid, raw, p.Tool, namespace)
	}
	return Path{Navi: p.Navi, Kind: PathTools, Tool: p.Tool}, nil
}

// clamp is the defensive invariant: after expansion a statement's grants are
// inside the compiled ceiling by construction, so a failure here is a bug in
// the loader, not a document error. It is checked anyway, because the clamp is
// the property the whole loader exists to keep.
//
// The ceiling is unconditioned by construction (CeilingFromDeclarations), so a
// conditioned grant passes vacuously — conditions only narrow, and a narrowing
// of a capability inside the ceiling is inside the ceiling.
func (c *policyCompiler) clamp(stmts []CompiledStatement) error {
	for i, st := range stmts {
		set := CapabilitySet{Allow: st.Capabilities}
		if err := set.Exceeds(c.surface.ceiling); err != nil {
			return fmt.Errorf("statement %d: %w", i, err)
		}
	}
	return nil
}

// compileSubjects parses a statement's or attachment's subject expressions.
func compileSubjects(exprs []string) ([]Subject, error) {
	out := make([]Subject, 0, len(exprs))
	for i, e := range exprs {
		s, err := ParseSubject(e)
		if err != nil {
			return nil, fmt.Errorf("subject %d: %w", i, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// LoadPolicyDocument loads a policy document against the navi's compiled
// capability surface: it parses the bytes, derives the surface from what the
// navi declares, and clamps the document to it. It is the public seam; U4
// wires it into the runtime, and the loader itself stores nothing and
// evaluates nothing.
//
// ensureService runs first because the served declaration contributes
// `call:<svc>.<op>` to the ceiling and a malformed declaration must fail there
// (ADR 0064 decision 3) — the ceiling a document is clamped against is the
// same one Run compiles.
func (n *Navi) LoadPolicyDocument(data []byte) (*CompiledDocument, error) {
	if err := n.ensureService(); err != nil {
		return nil, err
	}
	doc, err := ParsePolicyDocument(data)
	if err != nil {
		return nil, err
	}
	return compilePolicyDocument(n.policySurface(), doc)
}

// policySurface derives the structured compiled surface from the navi's
// declarations. It mirrors capabilityCeiling exactly — the same tools
// (including the memory tools WithShortTermMemory adds, NAVI-656), the same
// types and peers — so every resource it offers is inside the ceiling by
// construction. Callers that care about the served declaration's operations
// should ensureService first, as LoadPolicyDocument does.
func (n *Navi) policySurface() policySurface {
	s := policySurface{naviName: n.name}

	for _, t := range n.Tools.All() {
		s.tools = append(s.tools, t.Def.Name)
	}
	if n.shortTermMemory {
		s.tools = append(s.tools, memoryToolNames...)
	}

	for _, reg := range n.Types.All() {
		// A pathless type (the presence gate) is marked here so resources()
		// offers no `types/<name>` for it (ADR 0060 decision 7).
		ty := typeSurface{name: reg.Type.Name, pathless: isPathlessType(reg.Type.Name)}
		for _, f := range reg.Type.Fields {
			ty.fields = append(ty.fields, fieldSurface{name: f.Name, sensitive: f.Sensitive})
		}
		for _, d := range reg.Type.Details {
			ty.details = append(ty.details, detailSurface{name: d.Name, target: d.Type})
		}
		for _, a := range reg.Type.Actions {
			ty.actions = append(ty.actions, a.Name)
		}
		s.types = append(s.types, ty)
	}

	for _, p := range n.Portals.All() {
		s.portals = append(s.portals, describe(p))
	}

	for _, p := range n.Peers() {
		if p == nil {
			continue
		}
		s.peers = append(s.peers, p.Ref())
		s.scopes = append(s.scopes, p.Scopes()...)
	}

	s.ceiling = n.capabilityCeiling()
	return s
}

// toolNamespace is a tool name's connector namespace: the segment before its
// first underscore (tool.Def.Namespace), which is what the connectors alias
// matches against. It reads the name alone, so the loader can ask about a tool
// the surface has not yet been filtered to.
func toolNamespace(name string) string {
	return (tool.Def{Name: name}).Namespace()
}
