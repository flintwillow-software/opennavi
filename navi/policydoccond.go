package navi

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// This file compiles a statement's `conditions:` block into the compiled
// condition vocabulary (ADR 0060 decision 3): the five facts the engine
// already has — claim, channel, transport, network, time — with a bare map as
// AND, a list value as OR within one key, and `all:`/`any:` for explicit
// grouping. It is the document-format half of the loader; the conditions
// themselves are navi/condition.go's vocabulary, and evaluating them is the
// engine's job (U2), not this file's.
//
// Compilation is fail closed: an unknown condition key, a malformed value, a
// bad CIDR, an unordered time window, or a claim match with an empty name is a
// load error. Nothing here can widen a grant — a condition only ever narrows —
// so a malformed condition is refused rather than dropped.

// compileConditions compiles a statement's raw conditions node into the
// conjunctive []Condition a Grant carries (ADR 0022 decision 6: every
// condition must pass). A statement with no conditions compiles to nil, the
// widest form of itself.
func compileConditions(c Conditions) ([]Condition, error) {
	if c.IsZero() {
		return nil, nil
	}
	n := c.Node
	if isNullNode(&n) {
		return nil, nil
	}
	return compileConditionMap(&n)
}

// compileConditionMap compiles one mapping node as a conjunction: every key
// must hold. `all:` flattens its members into the same conjunction; `any:`
// contributes ONE composite condition whose members OR.
func compileConditionMap(n *yaml.Node) ([]Condition, error) {
	n = derefNode(n)
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: conditions must be a map (got %s)", ErrInvalid, yamlKindName(n.Kind))
	}
	var out []Condition
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := strings.TrimSpace(n.Content[i].Value)
		val := n.Content[i+1]
		conds, err := compileConditionEntry(key, val)
		if err != nil {
			return nil, err
		}
		out = append(out, conds...)
	}
	return out, nil
}

// compileConditionEntry compiles one `key: value` pair into zero or more
// conjunctive conditions.
func compileConditionEntry(key string, val *yaml.Node) ([]Condition, error) {
	switch key {
	case "all":
		members, err := sequenceMembers(val, "all")
		if err != nil {
			return nil, err
		}
		var out []Condition
		for _, m := range members {
			conds, err := compileConditionMap(m)
			if err != nil {
				return nil, fmt.Errorf("all: %w", err)
			}
			out = append(out, conds...)
		}
		return out, nil
	case "any":
		members, err := sequenceMembers(val, "any")
		if err != nil {
			return nil, err
		}
		or := orCondition{}
		for _, m := range members {
			conds, err := compileConditionMap(m)
			if err != nil {
				return nil, fmt.Errorf("any: %w", err)
			}
			if len(conds) == 0 {
				return nil, fmt.Errorf("%w: any: has an empty member", ErrInvalid)
			}
			or.members = append(or.members, conds)
		}
		return []Condition{or}, nil
	case "time":
		return compileTime(val)
	}

	if name, ok := strings.CutPrefix(key, "claim."); ok {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("%w: condition %q has an empty claim name", ErrInvalid, key)
		}
		values, err := scalarOrList(val)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", key, err)
		}
		if len(values) == 1 {
			return []Condition{OnClaim(name, values[0])}, nil
		}
		or := orCondition{}
		for _, v := range values {
			or.members = append(or.members, []Condition{OnClaim(name, v)})
		}
		return []Condition{or}, nil
	}

	switch key {
	case "channel", "transport", "network":
		values, err := scalarOrList(val)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", key, err)
		}
		build := func(v string) Condition {
			switch key {
			case "channel":
				return OnChannel(v)
			case "transport":
				return OnTransport(v)
			default:
				return OnNetwork(v)
			}
		}
		if len(values) == 1 {
			return []Condition{build(values[0])}, nil
		}
		or := orCondition{}
		for _, v := range values {
			or.members = append(or.members, []Condition{build(v)})
		}
		return []Condition{or}, nil
	}

	return nil, fmt.Errorf("%w: unknown condition %q (want claim.<name>, channel, transport, network, time, all, any)", ErrInvalid, key)
}

// compileTime compiles a `time: {from, to}` window. Either bound may be
// omitted (unbounded); an unordered window is a load error.
func compileTime(val *yaml.Node) ([]Condition, error) {
	val = derefNode(val)
	if val.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: time: needs a map with from/to (got %s)", ErrInvalid, yamlKindName(val.Kind))
	}
	var from, to time.Time
	for i := 0; i+1 < len(val.Content); i += 2 {
		key := strings.TrimSpace(val.Content[i].Value)
		raw := strings.TrimSpace(derefNode(val.Content[i+1]).Value)
		switch key {
		case "from", "to":
			if raw == "" {
				return nil, fmt.Errorf("%w: time.%s is empty", ErrInvalid, key)
			}
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, fmt.Errorf("%w: time.%s %q is not RFC3339", ErrInvalid, key, raw)
			}
			if key == "from" {
				from = t
			} else {
				to = t
			}
		default:
			return nil, fmt.Errorf("%w: time: unknown key %q (want from, to)", ErrInvalid, key)
		}
	}
	cond := Between(from, to)
	if err := cond.Validate(); err != nil {
		return nil, err
	}
	return []Condition{cond}, nil
}

// ── node helpers ────────────────────────────────────────────────────────

// derefNode follows a YAML alias to the node it names, and resolves a
// document node to its content, so the compiler only ever sees a mapping,
// sequence, or scalar.
func derefNode(n *yaml.Node) *yaml.Node {
	for n != nil {
		switch n.Kind {
		case yaml.AliasNode:
			n = n.Alias
		case yaml.DocumentNode:
			if len(n.Content) == 0 {
				return n
			}
			n = n.Content[0]
		default:
			return n
		}
	}
	return n
}

// isNullNode reports whether a node is an explicit or implicit YAML null — a
// `conditions:` key with nothing under it, which is no conditions rather than
// a malformed one.
func isNullNode(n *yaml.Node) bool {
	if n == nil || n.Kind == 0 {
		return true
	}
	m := derefNode(n)
	if m == nil {
		return true
	}
	return m.Kind == yaml.ScalarNode && (m.Tag == "!!null" || strings.TrimSpace(m.Value) == "")
}

// sequenceMembers reads a sequence node, naming the key in an error.
func sequenceMembers(val *yaml.Node, key string) ([]*yaml.Node, error) {
	val = derefNode(val)
	if val.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%w: %s: needs a list (got %s)", ErrInvalid, key, yamlKindName(val.Kind))
	}
	if len(val.Content) == 0 {
		return nil, fmt.Errorf("%w: %s: is empty", ErrInvalid, key)
	}
	return val.Content, nil
}

// scalarOrList reads a value that is either one scalar or a list of scalars —
// the shape that makes a list value an OR within one key (ADR 0060 d3).
func scalarOrList(val *yaml.Node) ([]string, error) {
	val = derefNode(val)
	switch val.Kind {
	case yaml.ScalarNode:
		v := strings.TrimSpace(val.Value)
		if v == "" || val.Tag == "!!null" {
			return nil, fmt.Errorf("%w: value is empty", ErrInvalid)
		}
		return []string{v}, nil
	case yaml.SequenceNode:
		if len(val.Content) == 0 {
			return nil, fmt.Errorf("%w: value is an empty list", ErrInvalid)
		}
		out := make([]string, 0, len(val.Content))
		for _, item := range val.Content {
			item = derefNode(item)
			if item.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("%w: list value must be a scalar", ErrInvalid)
			}
			v := strings.TrimSpace(item.Value)
			if v == "" || item.Tag == "!!null" {
				return nil, fmt.Errorf("%w: list value is empty", ErrInvalid)
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: value must be a scalar or a list (got %s)", ErrInvalid, yamlKindName(val.Kind))
}

// yamlKindName names a node kind for a diagnostic.
func yamlKindName(k yaml.Kind) string {
	switch k {
	case yaml.DocumentNode:
		return "a document"
	case yaml.SequenceNode:
		return "a list"
	case yaml.MappingNode:
		return "a map"
	case yaml.ScalarNode:
		return "a scalar"
	case yaml.AliasNode:
		return "an alias"
	}
	return "nothing"
}

// orCondition is the composite condition a list value or an `any:` block
// compiles to (ADR 0060 decision 3): it matches when EVERY condition of ANY
// one member passes. Each member is itself a conjunction, so `any:` groups a
// set of AND-blocks and a list value is a group of single-condition blocks.
//
// It is deliberately opaque to implication (conditionImplies does not know
// it), so a set carrying one is never shown narrower than a condition it
// cannot be proved to imply — the fail-closed direction. The ceiling is
// unconditioned by construction, so this never blocks the load-time clamp.
type orCondition struct {
	members [][]Condition
}

// Name implements Condition.
func (c orCondition) Name() string { return "or" }

// Match implements Condition: any member whose conditions all pass.
func (c orCondition) Match(ctx RequestContext) bool {
	for _, m := range c.members {
		if conditionsPass(m, ctx) {
			return true
		}
	}
	return false
}

// Validate implements Condition: every member must be a non-empty, well-formed
// conjunction.
func (c orCondition) Validate() error {
	if len(c.members) == 0 {
		return fmt.Errorf("%w: or condition has no members", ErrInvalid)
	}
	for _, m := range c.members {
		if len(m) == 0 {
			return fmt.Errorf("%w: or condition has an empty member", ErrInvalid)
		}
		if err := validateConditions(m); err != nil {
			return err
		}
	}
	return nil
}
