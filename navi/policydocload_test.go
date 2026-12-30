package navi

import (
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file pins the loader's clamp (ADR 0060 decisions 4, 5 and 6): the
// ceiling-clamped expansion of a document's rules over the compiled surface,
// the connector alias canonicalised with no bypass, and the fail-closed refusal
// of a malformed document. Every case here is written so it FAILS if the
// behaviour it names is broken — a test that passes with the clamp removed is
// not testing the clamp.

// testPolicySurface is a small compiled surface with the shapes the clamp
// turns on: a tool namespace (huly_*), a sensitive field, a detail reading
// another type, a declared action, a portal, a peer with a scope, and the two
// target-less verbs. Its ceiling is built BY HAND from the same declarations,
// so the clamp is checked against an independently-written ceiling rather than
// against the surface's own resource list.
func testPolicySurface() policySurface {
	peer := principal.MustParse("navi:code")
	s := policySurface{
		naviName: "bastilli",
		tools:    []string{"huly_issue_comment", "huly_issue_list", "shell_exec", "thoughts_list"},
		types: []typeSurface{
			{
				name: "thought",
				fields: []fieldSurface{
					{name: "id"},
					{name: "prompt"},
					{name: "secret", sensitive: true},
				},
				details: []detailSurface{{name: "transcript", target: "entry"}},
				actions: []string{"pause", "cancel"},
			},
			{
				name:   "entry",
				fields: []fieldSurface{{name: "id"}, {name: "thought_id"}},
			},
		},
		portals: []string{"portal"},
		peers:   []principal.Ref{peer},
		scopes:  []string{"team/alpha"},
	}
	s.ceiling = CapabilitySet{Allow: Allows(
		Call("huly_issue_comment"), Call("huly_issue_list"), Call("shell_exec"), Call("thoughts_list"),
		Read("thought"), ReadField("thought", "id"), ReadField("thought", "prompt"), ReadField("thought", "secret"),
		Act("thought", "pause"), Act("thought", "cancel"),
		Read("entry"), ReadField("entry", "id"), ReadField("entry", "thought_id"),
		Connect(), Send("navi:code"), Pub("team/alpha"), Sub("team/alpha"), Enqueue(),
	)}
	return s
}

// compile parses a document and compiles it against the test surface.
func compileTestDoc(t *testing.T, doc string) (*CompiledDocument, error) {
	t.Helper()
	parsed, err := ParsePolicyDocument([]byte(doc))
	if err != nil {
		return nil, err
	}
	return compilePolicyDocument(testPolicySurface(), parsed)
}

// capStrings renders a grant list's capabilities, sorted, for comparison.
func capStrings(grants []Grant) []string {
	out := make([]string, 0, len(grants))
	for _, g := range grants {
		out = append(out, g.Capability.String())
	}
	sort.Strings(out)
	return out
}

// flatStatements compiles a document with a single flat statement and returns
// its compiled statement.
func flatStatements(t *testing.T, actions, resources string) (*CompiledDocument, error) {
	t.Helper()
	doc := "statements:\n  - effect: allow\n    principals: [\"*\"]\n    actions: [" + actions + "]\n    resources: [" + resources + "]\n"
	return compileTestDoc(t, doc)
}

// ── expansion over the compiled set ─────────────────────────────────────

func TestPolicyDocLoadExpandsOverTheCompiledSet(t *testing.T) {
	cases := []struct {
		name      string
		actions   string
		resources string
		want      []string
	}{
		{
			name:    "exact tool",
			actions: "call", resources: `"navi/bastilli/tools/shell_exec"`,
			want: []string{"call:shell_exec"},
		},
		{
			name:    "tool prefix wildcard over the compiled set",
			actions: "call", resources: `"navi/bastilli/tools/*"`,
			want: []string{"call:huly_issue_comment", "call:huly_issue_list", "call:shell_exec", "call:thoughts_list"},
		},
		{
			name:    "tool name prefix",
			actions: "call", resources: `"navi/bastilli/tools/thoughts_*"`,
			want: []string{"call:thoughts_list"},
		},
		{
			name:    "whole navi wildcard covers every kind",
			actions: "read", resources: `"navi/bastilli/*"`,
			want: []string{
				"read:entry", "read:entry.id", "read:entry.thought_id",
				"read:thought", "read:thought.id", "read:thought.prompt",
			},
		},
		{
			name:    "type covers its non-sensitive fields",
			actions: "read", resources: `"navi/bastilli/types/thought"`,
			want: []string{"read:entry", "read:thought", "read:thought.id", "read:thought.prompt"},
		},
		{
			name:    "one segment wildcard over fields",
			actions: "read", resources: `"navi/bastilli/types/+/fields/id"`,
			want: []string{"read:entry.id", "read:thought.id"},
		},
		{
			name:    "declared action",
			actions: "act", resources: `"navi/bastilli/types/thought/actions/pause"`,
			want: []string{"act:thought.pause"},
		},
		{
			name:    "portal",
			actions: "connect", resources: `"navi/bastilli/portals/portal"`,
			want: []string{"connect"},
		},
		{
			name:    "queue",
			actions: "enqueue", resources: `"navi/bastilli/queue"`,
			want: []string{"enqueue"},
		},
		{
			name:    "peer",
			actions: "send", resources: `"navi/bastilli/peers/navi:code"`,
			want: []string{"send:navi:code"},
		},
		{
			name:    "topic scope is both pub and sub",
			actions: "pub", resources: `"navi/bastilli/topics/team/alpha"`,
			want: []string{"pub:team/alpha"},
		},
		{
			name:    "topic namespace prefix",
			actions: "sub", resources: `"navi/bastilli/topics/team"`,
			want: []string{"sub:team/alpha"},
		},
		{
			name:    "wildcard action takes the resource's verb",
			actions: `"*"`, resources: `"navi/bastilli/types/thought/actions/pause"`,
			want: []string{"act:thought.pause"},
		},
		{
			name:    "wildcard action on a tool takes its verb",
			actions: `"*"`, resources: `"navi/bastilli/tools/shell_exec"`,
			want: []string{"call:shell_exec"},
		},
		{
			name:    "fleet wildcard expanding to nothing is allowed",
			actions: "call", resources: `"navi/+/tools/nope_*"`,
			want: nil,
		},
		{
			name:    "fleet wildcard over every navi matches this one",
			actions: "call", resources: `"navi/+/tools/shell_exec"`,
			want: []string{"call:shell_exec"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := flatStatements(t, tc.actions, tc.resources)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			got := capStrings(doc.Statements[0].Capabilities)
			if len(got) != len(tc.want) || strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("capabilities = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPolicyDocLoadSensitiveFieldIsItsOwnGrant pins ADR 0022 decision 7 through
// the loader: prefix inheritance does NOT reach a sensitive field, and the
// field path itself does.
func TestPolicyDocLoadSensitiveFieldIsItsOwnGrant(t *testing.T) {
	// The type rule grants the type and its NON-sensitive fields only.
	doc, err := flatStatements(t, "read", `"navi/bastilli/types/thought"`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, g := range doc.Statements[0].Capabilities {
		if g.Capability == ReadField("thought", "secret") {
			t.Fatalf("a type rule must NOT grant the sensitive field: %v", capStrings(doc.Statements[0].Capabilities))
		}
	}

	// The field path grants exactly the sensitive field.
	doc, err = flatStatements(t, "read", `"navi/bastilli/types/thought/fields/secret"`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	got := capStrings(doc.Statements[0].Capabilities)
	if len(got) != 1 || got[0] != "read:thought.secret" {
		t.Fatalf("capabilities = %v, want [read:thought.secret]", got)
	}

	// A fields/* wildcard DOES reach it — it names the field position.
	doc, err = flatStatements(t, "read", `"navi/bastilli/types/thought/fields/*"`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	got = capStrings(doc.Statements[0].Capabilities)
	if !contains(got, "read:thought.secret") {
		t.Fatalf("fields/* must reach the sensitive field: %v", got)
	}
}

// ── the clamp: an unknown resource or action is a loud load error ───────

func TestPolicyDocLoadRejectsUnknownResource(t *testing.T) {
	cases := map[string]struct{ actions, resources string }{
		"unknown tool":             {"call", `"navi/bastilli/tools/no_such_tool"`},
		"unknown type":             {"read", `"navi/bastilli/types/no_such_type"`},
		"unknown field":            {"read", `"navi/bastilli/types/thought/fields/nope"`},
		"unknown action on a type": {"act", `"navi/bastilli/types/thought/actions/nope"`},
		"unknown detail":           {"read", `"navi/bastilli/types/thought/details/nope"`},
		"unknown portal":           {"connect", `"navi/bastilli/portals/nope"`},
		"unknown peer":             {"send", `"navi/bastilli/peers/navi:ghost"`},
		"unknown topic":            {"pub", `"navi/bastilli/topics/team/other"`},
		// This FIXTURE has no presence type, so the presence path names
		// nothing compiled here and is a loud error — the clamp is over what
		// the surface offers, and this hand-built surface offers no presence
		// (a REAL navi always does; NAVI-954).
		"presence not on this fixture": {"read", `"navi/bastilli/presence"`},
		// A literal naming a DIFFERENT navi: nothing is compiled under it.
		"another navi": {"call", `"navi/other/tools/shell_exec"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := flatStatements(t, tc.actions, tc.resources)
			if err == nil {
				t.Fatalf("compile succeeded, want a load error for %s", tc.resources)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), "names nothing the navi compiles") &&
				!strings.Contains(err.Error(), "not this navi") {
				t.Errorf("err = %v, want it to name the offending resource", err)
			}
		})
	}
}

func TestPolicyDocLoadRejectsUnknownAction(t *testing.T) {
	for _, action := range []string{"fly", "READ", "read:*", "calls", ""} {
		if _, err := flatStatements(t, `"`+action+`"`, `"navi/bastilli/tools/shell_exec"`); err == nil {
			t.Errorf("compile accepted action %q, want a load error", action)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("action %q: err = %v, want ErrInvalid", action, err)
		}
	}
}

// TestPolicyDocLoadRejectsVerbKindMismatch pins the pairwise check (ADR 0060
// decision 4): the resource's KIND determines the verb, and a mismatched pair
// is a load error rather than a no-op.
func TestPolicyDocLoadRejectsVerbKindMismatch(t *testing.T) {
	cases := map[string]struct{ actions, resources string }{
		"call on a type":     {"call", `"navi/bastilli/types/thought"`},
		"read on a tool":     {"read", `"navi/bastilli/tools/shell_exec"`},
		"act on a tool":      {"act", `"navi/bastilli/tools/shell_exec"`},
		"send on a portal":   {"send", `"navi/bastilli/portals/portal"`},
		"pub on a queue":     {"pub", `"navi/bastilli/queue"`},
		"enqueue on a peer":  {"enqueue", `"navi/bastilli/peers/navi:code"`},
		"connect on a topic": {"connect", `"navi/bastilli/topics/team/alpha"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := flatStatements(t, tc.actions, tc.resources); err == nil {
				t.Fatalf("compile accepted %s on %s, want a load error", tc.actions, tc.resources)
			} else if !strings.Contains(err.Error(), "does not apply to resource") {
				t.Errorf("err = %v, want a verb/kind mismatch", err)
			}
		})
	}
}

// ── the connector alias: canonicalised at load, no bypass ───────────────

func TestPolicyDocLoadCanonicalisesConnectorAlias(t *testing.T) {
	cases := []struct {
		name      string
		resources string
		want      []string
	}{
		{
			name:      "whole namespace",
			resources: `"navi/bastilli/connectors/huly"`,
			want:      []string{"call:huly_issue_comment", "call:huly_issue_list"},
		},
		{
			name:      "namespace wildcard",
			resources: `"navi/bastilli/connectors/huly/*"`,
			want:      []string{"call:huly_issue_comment", "call:huly_issue_list"},
		},
		{
			name:      "one tool in the namespace",
			resources: `"navi/bastilli/connectors/huly/tools/huly_issue_list"`,
			want:      []string{"call:huly_issue_list"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := flatStatements(t, "call", tc.resources)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			got := capStrings(doc.Statements[0].Capabilities)
			if len(got) != len(tc.want) || strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("capabilities = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPolicyDocLoadConnectorAliasHasNoBypass is the decision the alias exists
// for: a rule written `connectors/huly/*` and one written `tools/huly_*` name
// the SAME capabilities, so a deny through one spelling blocks the other.
func TestPolicyDocLoadConnectorAliasHasNoBypass(t *testing.T) {
	viaAlias, err := flatStatements(t, "call", `"navi/bastilli/connectors/huly/*"`)
	if err != nil {
		t.Fatalf("alias compile: %v", err)
	}
	viaCanonical, err := flatStatements(t, "call", `"navi/bastilli/tools/huly_*"`)
	if err != nil {
		t.Fatalf("canonical compile: %v", err)
	}
	a := strings.Join(capStrings(viaAlias.Statements[0].Capabilities), ",")
	b := strings.Join(capStrings(viaCanonical.Statements[0].Capabilities), ",")
	if a != b {
		t.Fatalf("alias and canonical spellings must expand identically:\n alias:     %s\n canonical: %s", a, b)
	}
	// And the alias must NOT reach a tool outside its namespace.
	for _, g := range viaAlias.Statements[0].Capabilities {
		if g.Capability == Call("shell_exec") {
			t.Fatal("the huly alias must not reach shell_exec")
		}
	}
}

func TestPolicyDocLoadRejectsBadConnectorPath(t *testing.T) {
	cases := map[string]string{
		"namespace with no compiled tools": `"navi/bastilli/connectors/nope"`,
		"namespace wildcard alias":         `"navi/bastilli/connectors/*"`,
		"tool outside the namespace":       `"navi/bastilli/connectors/huly/tools/shell_exec"`,
		"tool in another namespace":        `"navi/bastilli/connectors/huly/tools/thoughts_list"`,
	}
	for name, resource := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := flatStatements(t, "call", resource); err == nil {
				t.Fatalf("compile accepted %s, want a load error", resource)
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

// ── malformed documents are refused, fail closed ────────────────────────

func TestPolicyDocLoadRefusesMalformedDocument(t *testing.T) {
	cases := map[string]string{
		"unknown top key": "bundlez:\n  a: []\n",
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
		"malformed path": `
statements:
  - effect: allow
    principals: ["*"]
    actions: [read]
    resources: ["bastilli/types/thought"]
`,
		"attachment naming an undefined bundle": `
bundles:
  a: []
attachments:
  - bundle: b
    principals: [user:alice]
`,
		"malformed yaml": "statements: [\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := compileTestDoc(t, doc); err == nil {
				t.Fatal("compile accepted a malformed document, want an error")
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

// TestPolicyDocLoadEmptyIsZeroTrust confirms an empty document compiles to
// nothing granted (ADR 0060 decision 2) rather than being refused.
func TestPolicyDocLoadEmptyIsZeroTrust(t *testing.T) {
	for _, in := range []string{"", "{}\n", "statements: []\n"} {
		doc, err := compileTestDoc(t, in)
		if err != nil {
			t.Fatalf("compile(%q): %v", in, err)
		}
		if len(doc.Statements) != 0 || len(doc.Bundles) != 0 || len(doc.Attachments) != 0 {
			t.Errorf("compile(%q) = %+v, want an empty compiled document", in, doc)
		}
	}
}

// ── bundles and attachments ─────────────────────────────────────────────

func TestPolicyDocLoadCompilesBundlesAndAttachments(t *testing.T) {
	doc, err := compileTestDoc(t, `
bundles:
  operator:
    - effect: allow
      actions: [call]
      resources: ["navi/bastilli/tools/*"]
attachments:
  - bundle: operator
    principals: [group:operators, "claim.team=flintwillow"]
`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if len(doc.Bundles) != 1 || len(doc.Bundles["operator"].Statements) != 1 {
		t.Fatalf("bundles = %+v", doc.Bundles)
	}
	if len(doc.Attachments) != 1 {
		t.Fatalf("attachments = %+v", doc.Attachments)
	}
	a := doc.Attachments[0]
	if a.Bundle != "operator" || len(a.Subjects) != 2 {
		t.Fatalf("attachment = %+v", a)
	}
	if a.Subjects[0].Kind != SubjectRef || a.Subjects[1].Kind != SubjectClaim {
		t.Errorf("subjects = %+v", a.Subjects)
	}
	// A bundle statement carries no subjects of its own — the attachment names
	// the holders (ADR 0060 decision 2a).
	if len(doc.Bundles["operator"].Statements[0].Subjects) != 0 {
		t.Errorf("a bundle statement must carry no subjects: %+v", doc.Bundles["operator"].Statements[0])
	}
}

// TestPolicyDocLoadClampHoldsForEveryGrant is the invariant the loader exists
// to keep: no statement's expanded grants may exceed the compiled ceiling.
func TestPolicyDocLoadClampHoldsForEveryGrant(t *testing.T) {
	doc, err := compileTestDoc(t, `
statements:
  - effect: allow
    principals: ["*"]
    actions: ["*"]
    resources: ["navi/bastilli/*"]
bundles:
  wide:
    - effect: allow
      actions: ["*"]
      resources: ["navi/+/tools/*", "navi/bastilli/types/*", "navi/bastilli/portals/*", "navi/bastilli/peers/*", "navi/bastilli/topics/*", "navi/bastilli/queue"]
`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	surface := testPolicySurface()
	check := func(name string, stmts []CompiledStatement) {
		for i, st := range stmts {
			if err := (CapabilitySet{Allow: st.Capabilities}).Exceeds(surface.ceiling); err != nil {
				t.Errorf("%s statement %d exceeds the ceiling: %v", name, i, err)
			}
		}
	}
	check("flat", doc.Statements)
	check("bundle wide", doc.Bundles["wide"].Statements)
}

// ── conditions ──────────────────────────────────────────────────────────

func TestPolicyDocLoadCompilesConditions(t *testing.T) {
	doc, err := compileTestDoc(t, `
statements:
  - effect: allow
    principals: ["*"]
    actions: [call]
    resources: ["navi/bastilli/tools/shell_exec"]
    conditions:
      claim.team: flintwillow
      transport: lan
`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	when := doc.Statements[0].Capabilities[0].When
	names := make([]string, 0, len(when))
	for _, c := range when {
		names = append(names, c.Name())
	}
	if strings.Join(names, ",") != "claim:team,transport" {
		t.Fatalf("conditions = %v, want a claim and a transport conjunct", names)
	}
}

func TestPolicyDocLoadConditionOrGrouping(t *testing.T) {
	doc, err := compileTestDoc(t, `
statements:
  - effect: allow
    principals: ["*"]
    actions: [call]
    resources: ["navi/bastilli/tools/shell_exec"]
    conditions:
      channel: [console, api]
`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	when := doc.Statements[0].Capabilities[0].When
	if len(when) != 1 || when[0].Name() != "or" {
		t.Fatalf("a list value must compile to ONE or condition: %+v", when)
	}
	if !when[0].Match(RequestContext{Channel: "api"}) || !when[0].Match(RequestContext{Channel: "console"}) {
		t.Error("the or condition must match either channel")
	}
	if when[0].Match(RequestContext{Channel: "microphone"}) {
		t.Error("the or condition must not match an unlisted channel")
	}
}

func TestPolicyDocLoadConditionAnyAll(t *testing.T) {
	doc, err := compileTestDoc(t, `
statements:
  - effect: allow
    principals: ["*"]
    actions: [call]
    resources: ["navi/bastilli/tools/shell_exec"]
    conditions:
      all:
        - claim.team: flintwillow
      any:
        - channel: console
        - transport: tailnet
`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	when := doc.Statements[0].Capabilities[0].When
	if len(when) != 2 {
		t.Fatalf("all: must flatten into the conjunction, any: contribute one: %+v", when)
	}
	if when[0].Name() != "claim:team" || when[1].Name() != "or" {
		t.Fatalf("conditions = %s, %s", when[0].Name(), when[1].Name())
	}
}

func TestPolicyDocLoadRefusesBadConditions(t *testing.T) {
	cases := map[string]string{
		"unknown key": `
      tier: gold
`,
		"empty claim name": `
      claim.: x
`,
		"bad cidr": `
      network: not-a-cidr
`,
		"empty value": `
      channel: ""
`,
		"unordered time": `
      time: {from: "2026-01-02T00:00:00Z", to: "2026-01-01T00:00:00Z"}
`,
		"bad time": `
      time: {from: "yesterday"}
`,
		"unknown time key": `
      time: {since: "2026-01-01T00:00:00Z"}
`,
		"empty any": `
      any: []
`,
		"empty list value": `
      channel: []
`,
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			doc := "statements:\n  - effect: allow\n    principals: [\"*\"]\n    actions: [call]\n    resources: [\"navi/bastilli/tools/shell_exec\"]\n    conditions:" + block
			if _, err := compileTestDoc(t, doc); err == nil {
				t.Fatal("compile accepted bad conditions, want an error")
			} else if !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

// ── the navi-level seam ─────────────────────────────────────────────────

// TestPolicyDocLoadThroughTheNavi is the integration case: LoadPolicyDocument
// derives the surface from what a real navi declares and clamps a document
// against it.
func TestPolicyDocLoadThroughTheNavi(t *testing.T) {
	n := New("bastilli", WithPlanCloseCheck(false))
	for _, name := range []string{"huly_issue_list", "shell_exec"} {
		if err := n.Tools.Add(validTool(name)); err != nil {
			t.Fatalf("Tools.Add(%s): %v", name, err)
		}
	}

	doc, err := n.LoadPolicyDocument([]byte(`
statements:
  - effect: allow
    principals: [group:operators]
    actions: [call]
    resources: ["navi/bastilli/connectors/huly", "navi/bastilli/tools/shell_exec"]
`))
	if err != nil {
		t.Fatalf("LoadPolicyDocument: %v", err)
	}
	got := capStrings(doc.Statements[0].Capabilities)
	want := []string{"call:huly_issue_list", "call:shell_exec"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("capabilities = %v, want %v", got, want)
	}

	// A tool the navi does not declare is a loud error through the same seam.
	if _, err := n.LoadPolicyDocument([]byte(`
statements:
  - effect: allow
    principals: ["*"]
    actions: [call]
    resources: ["navi/bastilli/tools/not_declared"]
`)); err == nil {
		t.Fatal("LoadPolicyDocument accepted an undeclared tool")
	} else if !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
