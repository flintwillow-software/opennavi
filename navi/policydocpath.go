package navi

import (
	"fmt"
	"strings"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the RESOURCE PATH GRAMMAR of ADR 0060 decision 4: a
// navi-rooted, slash-separated, Vault-style path naming one thing the compiled
// capability surface offers. It is the grammar and the match predicate only —
// expanding a rule over the compiled set, canonicalising the connector alias,
// and the ceiling clamp are the loader's job (ADR 0060 decisions 5 and 6).
//
// The grammar is deliberately small: the two Vault wildcards, no regex, no
// `?`, no character classes.

// PathKind is the resource kind a path names — the segment after the navi
// name. The kind determines the verb (ADR 0060 decision 4); a statement whose
// action does not match its resource kind is a load error.
type PathKind string

const (
	// PathTools is `navi/<n>/tools/<tool>` — a declared tool (verb: call).
	PathTools PathKind = "tools"
	// PathTypes is `navi/<n>/types/<type>[/fields|details|actions/<member>]`
	// — a declared type, its fields, its details, or its actions.
	PathTypes PathKind = "types"
	// PathPortals is `navi/<n>/portals/<portal>` — a portal attachment
	// (verb: connect).
	PathPortals PathKind = "portals"
	// PathConnectors is `navi/<n>/connectors/<name>[/tools/<tool>]` — the
	// namespace alias for the tools whose name prefix is the connector
	// namespace (canonicalised to `tools/…` at load; verb: call).
	PathConnectors PathKind = "connectors"
	// PathPeers is `navi/<n>/peers/<principal-ref>` — a declared peer
	// (verb: send). The reference may contain a colon; it is ONE segment.
	PathPeers PathKind = "peers"
	// PathTopics is `navi/<n>/topics/<scope>[/<topic>]` — a declared topic
	// or namespace (verbs: pub and sub).
	PathTopics PathKind = "topics"
	// PathPresence is `navi/<n>/presence` — the presence gate (verb: read).
	PathPresence PathKind = "presence"
	// PathQueue is `navi/<n>/queue` — scheduling a thought (verb: enqueue).
	PathQueue PathKind = "queue"
)

// TypeForm distinguishes the four type sub-shapes: the type itself, one of its
// fields, one of its details, or one of its actions.
type TypeForm string

const (
	// FormType is `types/<type>` — the whole type.
	FormType TypeForm = ""
	// FormField is `types/<type>/fields/<field>` — one field. A SENSITIVE
	// field is its own grant (ADR 0022 decision 7); see Path.Covers.
	FormField TypeForm = "fields"
	// FormDetail is `types/<type>/details/<detail>` — one detail collection.
	FormDetail TypeForm = "details"
	// FormAction is `types/<type>/actions/<action>` — one declared action.
	FormAction TypeForm = "actions"
)

// Path is a parsed resource path (ADR 0060 decision 4). Only the fields a
// kind uses are set; the rest are empty. Wildcards are carried verbatim in the
// segment field they occupy ("+", "*", or a trailing-"*" prefix like
// "thoughts_*").
type Path struct {
	// Navi is the navi-name segment: a literal name, "+", or a trailing-"*"
	// prefix. A literal naming a DIFFERENT navi is a load error (nothing is
	// compiled under it) — that referential check is the loader's, so the
	// parser keeps the segment as written.
	Navi string
	// Kind is the resource kind (the segment after the navi name).
	Kind PathKind
	// Tool is the tool-name segment (PathTools, and the tool half of
	// PathConnectors).
	Tool string
	// Type is the type-name segment (PathTypes).
	Type string
	// Form distinguishes the type sub-shapes (PathTypes only).
	Form TypeForm
	// Member is the field, detail, or action name (PathTypes with a non-empty
	// Form).
	Member string
	// Portal is the portal-name segment (PathPortals).
	Portal string
	// Connector is the connector-namespace segment (PathConnectors).
	Connector string
	// Peer is the peer reference segment (PathPeers); one segment, possibly
	// containing a colon.
	Peer string
	// Scope is the topic scope/namespace segment (PathTopics).
	Scope string
	// Topic is the optional topic segment under a scope (PathTopics).
	Topic string
	// Sensitive marks a compiled FIELD path whose field is Sensitive
	// (ADR 0022 decision 7). It is NOT set by the parser — a path written in a
	// document does not know a field's sensitivity — but by the loader when it
	// expands a rule against the compiled surface. Covers honours it: a
	// sensitive field is its own grant and prefix inheritance does not reach
	// it.
	Sensitive bool
}

// ParsePath parses a resource path (ADR 0060 decision 4). Every documented
// shape is accepted; anything else — a missing "navi" root, an unknown kind,
// a `+`/`*` in a position the grammar forbids, an empty segment, a malformed
// peer reference — is an error (fail closed).
func ParsePath(s string) (Path, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return Path{}, fmt.Errorf("%w: empty resource path", ErrInvalid)
	}
	segs := strings.Split(raw, "/")
	for i := range segs {
		segs[i] = strings.TrimSpace(segs[i])
		if segs[i] == "" {
			return Path{}, fmt.Errorf("%w: resource path %q has an empty segment", ErrInvalid, s)
		}
	}
	// A `*` is permitted only as the final character of the FINAL segment
	// (ADR 0060 decision 4): it is a prefix match over the rest of the path.
	for i, seg := range segs {
		if strings.Contains(seg, "*") && i != len(segs)-1 {
			return Path{}, fmt.Errorf("%w: resource path %q: a %q may appear only in the final segment", ErrInvalid, s, Wildcard)
		}
	}
	if segs[0] != "navi" {
		return Path{}, fmt.Errorf("%w: resource path %q must start with %q", ErrInvalid, s, "navi")
	}
	if len(segs) < 2 {
		return Path{}, fmt.Errorf("%w: resource path %q names no navi", ErrInvalid, s)
	}
	navi := segs[1]
	if err := validatePathSegment(navi, s); err != nil {
		return Path{}, err
	}
	p := Path{Navi: navi}
	rest := segs[2:]
	if len(rest) == 0 {
		return Path{}, fmt.Errorf("%w: resource path %q names no kind", ErrInvalid, s)
	}
	kind := rest[0]
	switch PathKind(kind) {
	case PathTools:
		if len(rest) != 2 {
			return Path{}, fmt.Errorf("%w: resource path %q: tools needs exactly <tool>", ErrInvalid, s)
		}
		if err := validatePathSegment(rest[1], s); err != nil {
			return Path{}, err
		}
		p.Kind, p.Tool = PathTools, rest[1]
	case PathTypes:
		if len(rest) != 2 && len(rest) != 4 {
			return Path{}, fmt.Errorf("%w: resource path %q: types needs <type> or <type>/fields|details|actions/<member>", ErrInvalid, s)
		}
		if err := validatePathSegment(rest[1], s); err != nil {
			return Path{}, err
		}
		p.Kind, p.Type = PathTypes, rest[1]
		if len(rest) == 4 {
			switch TypeForm(rest[2]) {
			case FormField, FormDetail, FormAction:
				p.Form = TypeForm(rest[2])
			default:
				return Path{}, fmt.Errorf("%w: resource path %q: %q is not one of fields, details, actions", ErrInvalid, s, rest[2])
			}
			if err := validatePathSegment(rest[3], s); err != nil {
				return Path{}, err
			}
			p.Member = rest[3]
		}
	case PathPortals:
		if len(rest) != 2 {
			return Path{}, fmt.Errorf("%w: resource path %q: portals needs exactly <portal>", ErrInvalid, s)
		}
		if err := validatePathSegment(rest[1], s); err != nil {
			return Path{}, err
		}
		p.Kind, p.Portal = PathPortals, rest[1]
	case PathConnectors:
		if len(rest) < 2 || len(rest) > 4 {
			return Path{}, fmt.Errorf("%w: resource path %q: connectors needs <name>[/tools/<tool>]", ErrInvalid, s)
		}
		if err := validatePathSegment(rest[1], s); err != nil {
			return Path{}, err
		}
		p.Kind, p.Connector = PathConnectors, rest[1]
		switch len(rest) {
		case 2:
			// connectors/<name> — the whole namespace.
		case 3:
			// connectors/<name>/<tool-wildcard> — the explicit all-tools form
			// (connectors/huly/*). A bare tool name here would be ambiguous
			// with the tools/ keyword, so only a wildcard segment is accepted.
			if !isWildcardSegment(rest[2]) {
				return Path{}, fmt.Errorf("%w: resource path %q: %q must be a wildcard (use connectors/<name>/tools/<tool> for one tool)", ErrInvalid, s, rest[2])
			}
			p.Tool = rest[2]
		case 4:
			if rest[2] != string(PathTools) {
				return Path{}, fmt.Errorf("%w: resource path %q: expected %q after the connector name", ErrInvalid, s, PathTools)
			}
			if err := validatePathSegment(rest[3], s); err != nil {
				return Path{}, err
			}
			p.Tool = rest[3]
		}
	case PathPeers:
		if len(rest) != 2 {
			return Path{}, fmt.Errorf("%w: resource path %q: peers needs exactly <principal-ref>", ErrInvalid, s)
		}
		if !isWildcardSegment(rest[1]) {
			// A peer reference may contain a colon; it is one segment and is
			// never split on ':'. It must be a well-formed principal
			// reference (whether it RESOLVES is a runtime matter).
			if _, err := principal.Parse(rest[1]); err != nil {
				return Path{}, fmt.Errorf("%w: resource path %q: %w", ErrInvalid, s, err)
			}
		}
		p.Kind, p.Peer = PathPeers, rest[1]
	case PathTopics:
		if len(rest) != 2 && len(rest) != 3 {
			return Path{}, fmt.Errorf("%w: resource path %q: topics needs <scope>[/<topic>]", ErrInvalid, s)
		}
		if err := validatePathSegment(rest[1], s); err != nil {
			return Path{}, err
		}
		p.Kind, p.Scope = PathTopics, rest[1]
		if len(rest) == 3 {
			if err := validatePathSegment(rest[2], s); err != nil {
				return Path{}, err
			}
			p.Topic = rest[2]
		}
	case PathPresence:
		if len(rest) != 1 {
			return Path{}, fmt.Errorf("%w: resource path %q: presence takes no sub-segment", ErrInvalid, s)
		}
		p.Kind = PathPresence
	case PathQueue:
		if len(rest) != 1 {
			return Path{}, fmt.Errorf("%w: resource path %q: queue takes no sub-segment", ErrInvalid, s)
		}
		p.Kind = PathQueue
	case "*":
		// navi/<n>/* — a prefix match over every kind and every descendant.
		if len(rest) != 1 {
			return Path{}, fmt.Errorf("%w: resource path %q: %q must be the final segment", ErrInvalid, s, Wildcard)
		}
		p.Kind = PathKind(kind)
	default:
		return Path{}, fmt.Errorf("%w: resource path %q: unknown kind %q", ErrInvalid, s, kind)
	}
	return p, nil
}

// validatePathSegment checks a literal-or-wildcard segment: a `+` is only ever
// a whole segment, a `*` is only ever the final character of its segment, and
// no segment mixes the two.
func validatePathSegment(seg, whole string) error {
	if isWildcardSegment(seg) {
		return nil
	}
	if strings.ContainsAny(seg, "+*") {
		return fmt.Errorf("%w: resource path %q: segment %q is malformed (%q is a whole segment; %q ends a segment)", ErrInvalid, whole, seg, "+", "*")
	}
	return nil
}

// isWildcardSegment reports whether a segment is a legal wildcard: exactly
// "+", or a segment ending in a single trailing "*" (which may be just "*").
func isWildcardSegment(seg string) bool {
	if seg == "+" {
		return true
	}
	if strings.Contains(seg, "+") {
		return false
	}
	if !strings.HasSuffix(seg, "*") {
		return false
	}
	return !strings.Contains(seg[:len(seg)-1], "*")
}

// HasWildcard reports whether the path carries a `+` or a trailing `*`
// anywhere — the distinction the loader draws between a literal resource (which
// must match something compiled) and a pattern (which may expand to nothing).
func (p Path) HasWildcard() bool {
	for _, seg := range p.segments() {
		if isWildcardSegment(seg) {
			return true
		}
	}
	return false
}

// segments renders the path's segments, for matching and String.
func (p Path) segments() []string {
	out := []string{"navi", p.Navi}
	switch p.Kind {
	case PathTools:
		out = append(out, string(PathTools), p.Tool)
	case PathTypes:
		out = append(out, string(PathTypes), p.Type)
		if p.Form != FormType {
			out = append(out, string(p.Form), p.Member)
		}
	case PathPortals:
		out = append(out, string(PathPortals), p.Portal)
	case PathConnectors:
		out = append(out, string(PathConnectors), p.Connector)
		if p.Tool != "" {
			// connectors/<name>/tools/<tool> is the explicit form; a bare
			// wildcard (connectors/<name>/*) is the all-tools shorthand.
			if !isWildcardSegment(p.Tool) {
				out = append(out, string(PathTools))
			}
			out = append(out, p.Tool)
		}
	case PathPeers:
		out = append(out, string(PathPeers), p.Peer)
	case PathTopics:
		out = append(out, string(PathTopics), p.Scope)
		if p.Topic != "" {
			out = append(out, p.Topic)
		}
	case PathPresence:
		out = append(out, string(PathPresence))
	case PathQueue:
		out = append(out, string(PathQueue))
	default:
		// navi/<n>/* — the kind segment is the wildcard itself.
		out = append(out, string(p.Kind))
	}
	return out
}

// String renders the path back to its canonical document form.
func (p Path) String() string { return strings.Join(p.segments(), "/") }

// isSensitiveField reports whether the path names a type's sensitive field —
// the one place prefix inheritance does not apply (ADR 0022 decision 7).
func (p Path) isSensitiveField() bool {
	return p.Kind == PathTypes && p.Form == FormField && p.Sensitive
}

// Covers reports whether a rule path authorizes a target path (ADR 0060
// decision 4). A rule on a PREFIX covers every descendant — `navi/<n>/types/
// <t>` covers `<t>`'s non-sensitive fields, `navi/<n>/tools/*` covers every
// tool, `navi/<n>/*` covers every kind — and the two wildcards match as
// documented. The one exception is a SENSITIVE field: a rule must name the
// field position itself (`types/<t>/fields/<f>`, `types/<t>/fields/+`, or
// `types/<t>/fields/*`), never inherit it from an ancestor (`types/<t>`, or a
// `*` that stops short of the field).
//
// The rule's KIND is not compared here: a `read` rule and an `act` rule on the
// same segments never meet, because the statement's action must match the
// resource's kind (Path.AdmitsVerb) — so a type grant cannot inherit into an
// action path.
func (rule Path) Covers(target Path) bool {
	r := rule.segments()
	t := target.segments()
	if len(r) == 0 {
		return false
	}
	// A sensitive field is its own grant: inheritance does not reach it, so the
	// rule must be the same length and name the field position.
	inherit := !target.isSensitiveField()
	if !inherit && len(r) != len(t) {
		return false
	}
	last := r[len(r)-1]
	prefix, isPrefix := strings.CutSuffix(last, "*")
	if isPrefix {
		if len(t) < len(r) {
			return false
		}
		for i := 0; i < len(r)-1; i++ {
			if !segmentMatches(r[i], t[i]) {
				return false
			}
		}
		return strings.HasPrefix(t[len(r)-1], prefix)
	}
	if len(r) > len(t) {
		return false
	}
	for i := range r {
		if !segmentMatches(r[i], t[i]) {
			return false
		}
	}
	return true
}

// segmentMatches reports whether one rule segment matches one target segment:
// "+" matches any single segment, and a literal matches itself.
func segmentMatches(rule, target string) bool {
	if rule == "+" {
		return true
	}
	return rule == target
}

// Verbs returns the capability verbs the path's kind admits (ADR 0060
// decision 4): the kind determines the verb, and a statement's action must be
// one of them.
func (p Path) Verbs() []Verb {
	switch p.Kind {
	case PathTools, PathConnectors:
		return []Verb{VerbCall}
	case PathTypes:
		if p.Form == FormAction {
			return []Verb{VerbAct}
		}
		return []Verb{VerbRead}
	case PathPortals:
		return []Verb{VerbConnect}
	case PathPeers:
		return []Verb{VerbSend}
	case PathTopics:
		return []Verb{VerbPub, VerbSub}
	case PathPresence:
		return []Verb{VerbRead}
	case PathQueue:
		return []Verb{VerbEnqueue}
	}
	return nil
}

// AdmitsVerb reports whether the path's kind admits the verb — the pairwise
// (action, resource) check ADR 0060 decision 4 requires. An action of "*"
// admits every verb, and the loader passes the zero verb for it.
func (p Path) AdmitsVerb(v Verb) bool {
	for _, got := range p.Verbs() {
		if got == v {
			return true
		}
	}
	return false
}
