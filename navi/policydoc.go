package navi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the DOCUMENT half of ADR 0060: the IAM-shaped policy document
// an operator writes (decision 2a and 3) and the vocabulary a statement is
// checked against at parse time. It is the schema only — loading the document
// against the compiled capability surface (the ceiling clamp), canonicalising
// the connector alias, and expanding a resource over the compiled set are the
// loader's job (ADR 0060 decisions 5 and 6), not the parser's.
//
// The document is a read-only input (ADR 0060 decision 6): the navi reads it,
// never writes it, and a document that does not parse is refused loudly — the
// caller keeps the last valid document (or stays zero-trust if none ever
// loaded). Fail closed: an invalid document is never "allow all".

// Effect is a statement's effect: an explicit allow or an explicit deny
// (ADR 0060 decision 3). Deny wins over any allow.
type Effect string

const (
	// EffectAllow permits the statement's capabilities.
	EffectAllow Effect = "allow"
	// EffectDeny refuses them, and wins over any allow.
	EffectDeny Effect = "deny"
)

// Validate checks the effect is one of the two the vocabulary names.
func (e Effect) Validate() error {
	switch e {
	case EffectAllow, EffectDeny:
		return nil
	}
	return fmt.Errorf("%w: unknown effect %q (want %q or %q)", ErrInvalid, string(e), EffectAllow, EffectDeny)
}

// PolicyDocument is the runtime policy document (ADR 0060 decision 2): the
// bundles (named statement lists) and attachments that say who holds them, and
// a flat unnamed statements list. Both shapes are valid; a document may use
// either or both.
type PolicyDocument struct {
	// Bundles are named, reusable statement lists — IAM's managed policy. A
	// bundle is FLAT: it holds statements, not other bundles (ADR 0060 open
	// question 1). The map makes a duplicate bundle name impossible.
	Bundles map[string][]Statement `yaml:"bundles"`
	// Attachments say which subjects hold a bundle (principal, group, or
	// claim). An attachment may also live in the trust store entry
	// (ADR 0060 decision 2a); this is the policy document's half.
	Attachments []Attachment `yaml:"attachments"`
	// Statements is the flat, unnamed statement list. Its statements are held
	// by everyone the document is scoped to (a fleet document) — the
	// unattached form.
	Statements []Statement `yaml:"statements"`
}

// Attachment binds a named bundle to the subjects that hold it.
type Attachment struct {
	// Bundle names a bundle in Bundles. An attachment naming a bundle that is
	// not defined is a load error.
	Bundle string `yaml:"bundle"`
	// Principals are subject expressions: a principal reference, a group
	// reference, a claim match, or "*" (everyone). See ParseSubject.
	Principals []string `yaml:"principals"`
}

// Statement is one IAM-shaped rule: effect, principals, actions, resources,
// conditions (ADR 0060 decision 3).
type Statement struct {
	// Effect is allow or deny.
	Effect Effect `yaml:"effect"`
	// Principals are subject expressions the statement applies to.
	Principals []string `yaml:"principals"`
	// Actions are the closed verb vocabulary (PolicyActions) plus "*".
	Actions []string `yaml:"actions"`
	// Resources are path-named (ADR 0060 decision 4); see ParsePath.
	Resources []string `yaml:"resources"`
	// Conditions narrow the statement. They are held as the raw node here and
	// compiled to []Condition by the loader (ADR 0060 decision 3).
	Conditions Conditions `yaml:"conditions"`
}

// Conditions holds a statement's raw `conditions:` node. The document format
// (a bare AND map, OR list values, `all:`/`any:` grouping) is compiled to the
// navi's condition vocabulary by the loader; the parser only carries the node
// so an unknown key or malformed value is caught there, fail closed.
type Conditions struct {
	// Node is the decoded YAML node. The zero Node means no conditions.
	Node yaml.Node
}

// UnmarshalYAML captures the conditions node verbatim. It is deliberately not
// validated here: the document shape is the loader's concern.
func (c *Conditions) UnmarshalYAML(n *yaml.Node) error {
	c.Node = *n
	return nil
}

// IsZero reports whether the statement declares no conditions.
func (c Conditions) IsZero() bool { return c.Node.Kind == 0 }

// ParsePolicyDocument decodes a policy document from YAML. An unknown key is
// an error (KnownFields, the internal/relay precedent), as is a malformed
// effect, action, subject, resource, or attachment. An empty document is
// VALID: it is zero trust (ADR 0060 decision 2), not a mistake.
func ParsePolicyDocument(data []byte) (*PolicyDocument, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var doc PolicyDocument
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			// A blank document is zero trust, not a failure.
			return &PolicyDocument{}, nil
		}
		return nil, fmt.Errorf("%w: policy document: %w", ErrInvalid, err)
	}
	if err := doc.validate(); err != nil {
		return nil, err
	}
	return &doc, nil
}

// validate checks the document's shape, fail closed. It does NOT resolve
// references against the compiled surface (the ceiling clamp) — that is the
func (d *PolicyDocument) validate() error {
	for name, stmts := range d.Bundles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: bundle with an empty name", ErrInvalid)
		}
		for i, st := range stmts {
			// A bundle's statements need no principals: the ATTACHMENT names
			// the subjects that hold the bundle (ADR 0060 decision 2a).
			if err := st.validate(false); err != nil {
				return fmt.Errorf("bundle %q statement %d: %w", name, i, err)
			}
		}
	}
	for i, st := range d.Statements {
		// A flat statement names its own principals.
		if err := st.validate(true); err != nil {
			return fmt.Errorf("statement %d: %w", i, err)
		}
	}
	for i, a := range d.Attachments {
		if strings.TrimSpace(a.Bundle) == "" {
			return fmt.Errorf("%w: attachment %d names no bundle", ErrInvalid, i)
		}
		if _, ok := d.Bundles[a.Bundle]; !ok {
			return fmt.Errorf("%w: attachment %d names undefined bundle %q", ErrInvalid, i, a.Bundle)
		}
		if len(a.Principals) == 0 {
			return fmt.Errorf("%w: attachment %d (%s) names no subject", ErrInvalid, i, a.Bundle)
		}
		for j, p := range a.Principals {
			if _, err := ParseSubject(p); err != nil {
				return fmt.Errorf("attachment %d subject %d: %w", i, j, err)
			}
		}
	}
	return nil
}

// validate checks one statement's shape. A bundle statement's principals are
// optional (the attachment names them); a flat statement's are required.
func (s Statement) validate(requirePrincipals bool) error {
	if err := s.Effect.Validate(); err != nil {
		return err
	}
	if requirePrincipals && len(s.Principals) == 0 {
		return fmt.Errorf("%w: statement names no principal", ErrInvalid)
	}
	for i, p := range s.Principals {
		if _, err := ParseSubject(p); err != nil {
			return fmt.Errorf("principal %d: %w", i, err)
		}
	}
	if len(s.Actions) == 0 {
		return fmt.Errorf("%w: statement names no action", ErrInvalid)
	}
	for i, a := range s.Actions {
		if _, _, err := ParseAction(a); err != nil {
			return fmt.Errorf("action %d: %w", i, err)
		}
	}
	if len(s.Resources) == 0 {
		return fmt.Errorf("%w: statement names no resource", ErrInvalid)
	}
	for i, r := range s.Resources {
		if _, err := ParsePath(r); err != nil {
			return fmt.Errorf("resource %d: %w", i, err)
		}
	}
	return nil
}

// ── the closed action verb vocabulary ───────────────────────────────────

// policyActionVerbs maps a policy action to the capability verb it names
// (ADR 0021 decision 11). It is the closed vocabulary: anything else is an
// error, and "*" is the only wildcard action ("any verb").
var policyActionVerbs = map[string]Verb{
	"connect": VerbConnect,
	"enqueue": VerbEnqueue,
	"read":    VerbRead,
	"act":     VerbAct,
	"call":    VerbCall,
	"pub":     VerbPub,
	"sub":     VerbSub,
	"send":    VerbSend,
}

// PolicyActions returns the closed action vocabulary, for diagnostics and
// tests.
func PolicyActions() []string {
	return []string{"connect", "enqueue", "read", "act", "call", "pub", "sub", "send", "*"}
}

// ParseAction maps a statement action to its capability verb. A "*" action is
// the wildcard: it authorizes any verb, and wildcard is then true with the
// zero Verb. Any other string outside the closed vocabulary is an error.
func ParseAction(action string) (verb Verb, wildcard bool, err error) {
	a := strings.TrimSpace(action)
	if a == Wildcard {
		return "", true, nil
	}
	v, ok := policyActionVerbs[a]
	if !ok {
		return "", false, fmt.Errorf("%w: unknown action %q (want one of %s, or %q)", ErrInvalid, action, strings.Join(PolicyActions()[:len(PolicyActions())-1], ", "), Wildcard)
	}
	return v, false, nil
}

// ── subject expressions ─────────────────────────────────────────────────

// SubjectKind is the shape a subject expression takes.
type SubjectKind string

const (
	// SubjectEveryone is "*": the statement applies to every principal.
	SubjectEveryone SubjectKind = "everyone"
	// SubjectRef is a principal or group reference resolved against the trust
	// store ("user:alice", "group:operators", "navi:bastilli").
	SubjectRef SubjectKind = "ref"
	// SubjectClaim is a claim match ("claim.team=flintwillow"), resolved
	// against the acting principal's claims.
	SubjectClaim SubjectKind = "claim"
)

// claimPrefix introduces a claim-match subject expression.
const claimPrefix = "claim."

// Subject is a parsed subject expression (ADR 0060 decision 3): who a
// statement applies to. Whether a reference RESOLVES is a runtime matter
// (ADR 0060 decision 1): an undefined ref matches nobody (fail closed), which
// is not a parse error.
type Subject struct {
	// Kind is the expression's shape.
	Kind SubjectKind
	// Ref is the parsed reference when Kind is SubjectRef.
	Ref principal.Ref
	// ClaimName and ClaimValue are the claim match when Kind is SubjectClaim.
	ClaimName  string
	ClaimValue string
}

// String renders the subject back to its document form.
func (s Subject) String() string {
	switch s.Kind {
	case SubjectEveryone:
		return Wildcard
	case SubjectClaim:
		return claimPrefix + s.ClaimName + "=" + s.ClaimValue
	case SubjectRef:
		return s.Ref.String()
	}
	return ""
}

// ParseSubject parses a subject expression: "*" (everyone), a principal/group
// reference ("user:alice"), or a claim match ("claim.team=flintwillow"). A
// malformed expression — an invalid reference, or a claim with an empty name —
// is an error (fail closed).
func ParseSubject(expr string) (Subject, error) {
	t := strings.TrimSpace(expr)
	if t == "" {
		return Subject{}, fmt.Errorf("%w: empty principal expression", ErrInvalid)
	}
	if t == Wildcard {
		return Subject{Kind: SubjectEveryone}, nil
	}
	if strings.HasPrefix(t, claimPrefix) {
		rest := t[len(claimPrefix):]
		name, value, ok := strings.Cut(rest, "=")
		if !ok {
			return Subject{}, fmt.Errorf("%w: claim expression %q (want %s<name>=<value>)", ErrInvalid, expr, claimPrefix)
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return Subject{}, fmt.Errorf("%w: claim expression %q has an empty claim name", ErrInvalid, expr)
		}
		return Subject{Kind: SubjectClaim, ClaimName: name, ClaimValue: strings.TrimSpace(value)}, nil
	}
	ref, err := principal.Parse(t)
	if err != nil {
		return Subject{}, fmt.Errorf("%w: principal expression %q: %w", ErrInvalid, expr, err)
	}
	return Subject{Kind: SubjectRef, Ref: ref}, nil
}
