package navi

import (
	"errors"
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
)

// The document fixture from ADR 0060 decision 2a/3, exercising both shapes:
// named bundles with attachments, and a flat statements list.
const policyDocFixture = `
bundles:
  operator-full:
    - effect: allow
      actions: [read, call, act, connect, enqueue]
      resources: ["navi/bastilli/*"]
  reader:
    - effect: allow
      actions: [connect, read]
      resources: ["navi/bastilli/types/thought", "navi/bastilli/presence"]
attachments:
  - bundle: operator-full
    principals: [group:operators]
  - bundle: reader
    principals: [group:readers, user:alice]
statements:
  - effect: allow
    principals: [group:operators]
    actions: ["call", "read"]
    resources:
      - navi/bastilli/tools/thoughts_*
      - navi/bastilli/types/thought
  - effect: deny
    principals: ["*"]
    actions: ["call"]
    resources: ["navi/bastilli/tools/shell_exec"]
    conditions:
      all:
        - claim.team: external
        - channel: api
`

func TestPolicyDocParseFixture(t *testing.T) {
	doc, err := ParsePolicyDocument([]byte(policyDocFixture))
	if err != nil {
		t.Fatalf("ParsePolicyDocument: %v", err)
	}
	if len(doc.Bundles) != 2 {
		t.Fatalf("bundles = %d, want 2", len(doc.Bundles))
	}
	if got := doc.Bundles["operator-full"]; len(got) != 1 || got[0].Effect != EffectAllow {
		t.Errorf("operator-full = %+v", got)
	}
	if len(doc.Attachments) != 2 {
		t.Fatalf("attachments = %d, want 2", len(doc.Attachments))
	}
	if a := doc.Attachments[1]; a.Bundle != "reader" || len(a.Principals) != 2 {
		t.Errorf("attachment 1 = %+v", a)
	}
	if len(doc.Statements) != 2 {
		t.Fatalf("statements = %d, want 2", len(doc.Statements))
	}
	deny := doc.Statements[1]
	if deny.Effect != EffectDeny {
		t.Errorf("statement 1 effect = %q", deny.Effect)
	}
	if deny.Conditions.IsZero() {
		t.Error("the deny statement must carry its conditions node")
	}
	if !doc.Statements[0].Conditions.IsZero() {
		t.Error("statement 0 declares no conditions")
	}
}

func TestPolicyDocEmptyIsZeroTrust(t *testing.T) {
	for _, in := range []string{"", "   \n", "{}\n", "statements: []\n"} {
		doc, err := ParsePolicyDocument([]byte(in))
		if err != nil {
			t.Errorf("ParsePolicyDocument(%q): %v", in, err)
			continue
		}
		if len(doc.Bundles) != 0 || len(doc.Statements) != 0 || len(doc.Attachments) != 0 {
			t.Errorf("ParsePolicyDocument(%q) = %+v, want an empty document", in, doc)
		}
	}
}

func TestPolicyDocRejects(t *testing.T) {
	cases := map[string]string{
		"unknown top key": `
bundlez:
  a: []
`,
		"unknown statement key": `
statements:
  - effect: allow
    principals: ["*"]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
    when: {}
`,
		"unknown effect": `
statements:
  - effect: permit
    principals: ["*"]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"missing effect": `
statements:
  - principals: ["*"]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"missing principals": `
statements:
  - effect: allow
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"missing actions": `
statements:
  - effect: allow
    principals: ["*"]
    resources: ["navi/bastilli/types/thought"]
`,
		"missing resources": `
statements:
  - effect: allow
    principals: ["*"]
    actions: [read]
`,
		"unknown action": `
statements:
  - effect: allow
    principals: ["*"]
    actions: [fly]
    resources: ["navi/bastilli/types/thought"]
`,
		"bad resource path": `
statements:
  - effect: allow
    principals: ["*"]
    actions: [read]
    resources: ["bastilli/types/thought"]
`,
		"bad principal expression": `
statements:
  - effect: allow
    principals: [notaref]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"claim without a value": `
statements:
  - effect: allow
    principals: ["claim.team"]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"claim with an empty name": `
statements:
  - effect: allow
    principals: ["claim.=x"]
    actions: [read]
    resources: ["navi/bastilli/types/thought"]
`,
		"attachment without a bundle": `
attachments:
  - principals: [user:alice]
`,
		"attachment naming an undefined bundle": `
bundles:
  a: []
attachments:
  - bundle: b
    principals: [user:alice]
`,
		"attachment without a subject": `
bundles:
  a: []
attachments:
  - bundle: a
`,
		"malformed yaml": `
statements: [
`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePolicyDocument([]byte(in)); err == nil {
				t.Fatalf("ParsePolicyDocument succeeded, want an error")
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestPolicyDocActions(t *testing.T) {
	// The closed vocabulary plus "*"; anything else is an error.
	for _, a := range PolicyActions() {
		if _, _, err := ParseAction(a); err != nil {
			t.Errorf("ParseAction(%q): %v", a, err)
		}
	}
	if _, wild, err := ParseAction("*"); err != nil || !wild {
		t.Errorf("ParseAction(\"*\") = %v, wildcard=%v", err, wild)
	}
	for _, a := range []string{"", " ", "fly", "READ", "read:*", "calls"} {
		if _, _, err := ParseAction(a); err == nil {
			t.Errorf("ParseAction(%q) succeeded, want an error", a)
		}
	}
	// The vocabulary maps onto the capability verbs one-for-one.
	want := map[string]Verb{
		"connect": VerbConnect, "enqueue": VerbEnqueue, "read": VerbRead, "act": VerbAct,
		"call": VerbCall, "pub": VerbPub, "sub": VerbSub, "send": VerbSend,
	}
	for action, verb := range want {
		got, wild, err := ParseAction(action)
		if err != nil || wild || got != verb {
			t.Errorf("ParseAction(%q) = %v, %v, %v; want %v", action, got, wild, err, verb)
		}
	}
}

func TestPolicyDocSubject(t *testing.T) {
	cases := []struct {
		in   string
		kind SubjectKind
		str  string
	}{
		{"*", SubjectEveryone, "*"},
		{"user:alice", SubjectRef, "user:alice"},
		{"group:operators", SubjectRef, "group:operators"},
		{"navi:bastilli", SubjectRef, "navi:bastilli"},
		{"claim.team=flintwillow", SubjectClaim, "claim.team=flintwillow"},
		{" claim.team = flintwillow ", SubjectClaim, "claim.team=flintwillow"},
	}
	for _, tc := range cases {
		s, err := ParseSubject(tc.in)
		if err != nil {
			t.Errorf("ParseSubject(%q): %v", tc.in, err)
			continue
		}
		if s.Kind != tc.kind {
			t.Errorf("ParseSubject(%q).Kind = %q, want %q", tc.in, s.Kind, tc.kind)
		}
		if got := s.String(); got != tc.str {
			t.Errorf("ParseSubject(%q).String() = %q, want %q", tc.in, got, tc.str)
		}
	}
	for _, in := range []string{"", "  ", "notaref", "claim.team", "claim.=x", "user:", ":alice"} {
		if _, err := ParseSubject(in); err == nil {
			t.Errorf("ParseSubject(%q) succeeded, want an error", in)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseSubject(%q) = %v, want ErrInvalid", in, err)
		}
	}
}

// TestPolicyDocSchemaRoundTrip confirms the document types marshal back to
// YAML the same way they parse.
func TestPolicyDocSchemaRoundTrip(t *testing.T) {
	doc, err := ParsePolicyDocument([]byte(policyDocFixture))
	if err != nil {
		t.Fatalf("ParsePolicyDocument: %v", err)
	}
	// A statement's action list and resource list survive a re-parse.
	out := mustMarshalYAML(t, doc)
	again, err := ParsePolicyDocument(out)
	if err != nil {
		t.Fatalf("re-parse: %v\n%s", err, out)
	}
	if len(again.Statements) != len(doc.Statements) || len(again.Bundles) != len(doc.Bundles) {
		t.Errorf("round-trip changed the document shape:\n%s", out)
	}
	if !strings.Contains(string(out), "navi/bastilli/tools/thoughts_*") {
		t.Errorf("round-trip lost a resource path:\n%s", out)
	}
}

func mustMarshalYAML(t *testing.T, v any) []byte {
	t.Helper()
	out, err := yaml.Marshal(v)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	return out
}
