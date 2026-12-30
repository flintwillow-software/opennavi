package navi

import (
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file pins the policy engine (ADR 0060 decisions 3 and 8): the union of
// the bundles a principal holds from the trust store and from the document's
// attachments, and the decide shape — explicit deny wins over any allow, an
// allow is required, default deny. Every case is written so it FAILS if the
// behaviour it names is removed: an allow test with no allow statement would
// still pass under a broken engine, so each case pairs the grant with the
// refusal that must not happen.

// engineFromDoc compiles a document against the test surface and builds an
// engine over it. Compiling through the loader (rather than hand-building a
// CompiledDocument) is deliberate: it is the path a real navi takes, so a test
// that passes here passes with the clamp in place.
func engineFromDoc(t *testing.T, doc string) *PolicyEngine {
	t.Helper()
	compiled, err := compileTestDoc(t, doc)
	if err != nil {
		t.Fatalf("compile policy document: %v", err)
	}
	return NewPolicyEngine(compiled)
}

// enginePrincipal builds a resolved principal: the ref, the claims and groups
// a trust source would supply, and the bundle names it attached to the
// principal entry or to any group reaching it (ADR 0060 decision 2a).
func enginePrincipal(t *testing.T, ref string, claims map[string]string, groups []string, policies ...string) *Principal {
	t.Helper()
	refs := make([]principal.Ref, 0, len(groups))
	for _, g := range groups {
		refs = append(refs, principal.MustParse(g))
	}
	p, err := NewResolvedPrincipalWithPolicies(principal.MustParse(ref), claims, refs, policies)
	if err != nil {
		t.Fatalf("NewResolvedPrincipalWithPolicies(%s): %v", ref, err)
	}
	return p
}

// ── allow, and default deny ─────────────────────────────────────────────

// TestPolicyEngineAllowsWhatABundleGrants: a bundle attached to the
// principal's own reference grants the capability it names, and grants nothing
// else it does not name.
func TestPolicyEngineAllowsWhatABundleGrants(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: ops
    principals: [service:relay]
`)
	who := enginePrincipal(t, "service:relay", nil, nil)

	got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
	if !got.Allowed {
		t.Fatalf("call:shell_exec = %+v, want allowed", got)
	}
	if got.Matched != "bundle:ops" {
		t.Errorf("Matched = %q, want %q", got.Matched, "bundle:ops")
	}

	// The same bundle names one tool: another tool is not granted, and the
	// refusal is the default deny rather than a match.
	got = engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("huly_issue_list")})
	if got.Allowed {
		t.Fatalf("call:huly_issue_list = %+v, want denied", got)
	}
	if !strings.Contains(got.Reason, "no statement grants") {
		t.Errorf("Reason = %q, want a default-deny reason", got.Reason)
	}
}

// TestPolicyEngineDefaultsToDenyForAPrincipalNothingAttaches: a document that
// grants elsewhere grants nothing here (ADR 0060 decision 2: zero trust).
func TestPolicyEngineDefaultsToDenyForAPrincipalNothingAttaches(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/*]
attachments:
  - bundle: ops
    principals: [service:other]
`)
	who := enginePrincipal(t, "service:relay", nil, nil)
	got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
	if got.Allowed {
		t.Fatalf("call:shell_exec = %+v, want denied", got)
	}
	if !strings.Contains(got.Reason, "service:relay") {
		t.Errorf("Reason = %q, want it to name the principal", got.Reason)
	}
}

// TestPolicyEngineZeroTrustWithNoDocument: a navi that has loaded no policy
// denies everything rather than permitting it (ADR 0060 decision 2). Both a
// nil engine and a nil document are the same zero trust.
func TestPolicyEngineZeroTrustWithNoDocument(t *testing.T) {
	who := enginePrincipal(t, "service:relay", nil, nil, "ops")
	for name, engine := range map[string]*PolicyEngine{
		"nil engine":   nil,
		"nil document": NewPolicyEngine(nil),
	} {
		got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
		if got.Allowed {
			t.Errorf("%s: call:shell_exec = %+v, want denied", name, got)
		}
		if !strings.Contains(got.Reason, "zero trust") {
			t.Errorf("%s: Reason = %q, want a zero-trust reason", name, got.Reason)
		}
	}
}

// ── deny wins ───────────────────────────────────────────────────────────

// TestPolicyEngineDenyWinsAcrossTheUnion: two bundles the same principal holds
// disagree, and the deny wins — in EITHER bundle order, so the answer cannot
// depend on which name sorts first (ADR 0060 decision 3).
func TestPolicyEngineDenyWinsAcrossTheUnion(t *testing.T) {
	for _, order := range []struct {
		name          string
		allowFirst    bool
		wantMatched   string
		deniedBundle  string
		allowedBundle string
	}{
		{name: "allow attached first", allowFirst: true, wantMatched: "bundle:zzz-deny", deniedBundle: "zzz-deny", allowedBundle: "aaa-allow"},
		{name: "deny attached first", allowFirst: false, wantMatched: "bundle:aaa-deny", deniedBundle: "aaa-deny", allowedBundle: "zzz-allow"},
	} {
		t.Run(order.name, func(t *testing.T) {
			allow := "aaa-allow"
			deny := "zzz-deny"
			if !order.allowFirst {
				allow, deny = "zzz-allow", "aaa-deny"
			}
			doc := "bundles:\n" +
				"  " + allow + ":\n    - effect: allow\n      actions: [call]\n      resources: [navi/bastilli/tools/shell_exec]\n" +
				"  " + deny + ":\n    - effect: deny\n      actions: [call]\n      resources: [navi/bastilli/tools/shell_exec]\n" +
				"attachments:\n  - bundle: " + allow + "\n    principals: [service:relay]\n  - bundle: " + deny + "\n    principals: [service:relay]\n"
			engine := engineFromDoc(t, doc)
			who := enginePrincipal(t, "service:relay", nil, nil)

			got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
			if got.Allowed {
				t.Fatalf("call:shell_exec = %+v, want denied (deny wins over allow)", got)
			}
			if got.Matched != order.wantMatched {
				t.Errorf("Matched = %q, want %q", got.Matched, order.wantMatched)
			}
		})
	}
}

// TestPolicyEngineDenyFromTheTrustStoreBeatsAnAllowFromTheDocument: the two
// halves of the union are equal in authority (ADR 0060 decision 2a), so a deny
// carried by a trust-store bundle beats an allow carried by a document
// attachment, and vice versa.
func TestPolicyEngineDenyFromTheTrustStoreBeatsAnAllowFromTheDocument(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
  lockdown:
    - effect: deny
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: ops
    principals: [service:relay]
`)
	who := enginePrincipal(t, "service:relay", nil, nil, "lockdown")
	got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
	if got.Allowed {
		t.Fatalf("call:shell_exec = %+v, want denied by the trust-store bundle", got)
	}
	if got.Matched != "bundle:lockdown" {
		t.Errorf("Matched = %q, want %q", got.Matched, "bundle:lockdown")
	}
}

// TestPolicyEngineDenyDoesNotFireWhenItsConditionFails: a deny is a statement
// like any other — if its conditions do not hold, it denies nothing, and the
// allow stands.
func TestPolicyEngineDenyDoesNotFireWhenItsConditionFails(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
    - effect: deny
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
      conditions:
        claim.team: external
attachments:
  - bundle: ops
    principals: [service:relay]
`)

	internal := enginePrincipal(t, "service:relay", map[string]string{"team": "internal"}, nil)
	if got := engine.Evaluate(PolicyRequest{Principal: internal, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("team=internal: %+v, want allowed (the deny's condition fails)", got)
	}

	external := enginePrincipal(t, "service:relay", map[string]string{"team": "external"}, nil)
	if got := engine.Evaluate(PolicyRequest{Principal: external, Capability: Call("shell_exec")}); got.Allowed {
		t.Errorf("team=external: %+v, want denied (the deny's condition holds)", got)
	}
}

// ── principal matching ──────────────────────────────────────────────────

// TestPolicyEngineMatchesSubjects: a bundle attaches by principal reference, by
// group, by claim, or to everyone (ADR 0060 decision 3), and an attachment
// that matches none of those attaches nothing.
func TestPolicyEngineMatchesSubjects(t *testing.T) {
	doc := `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: ops
    principals: ["%s"]
`
	cases := []struct {
		name      string
		subject   string
		ref       string
		claims    map[string]string
		groups    []string
		wantAllow bool
	}{
		{name: "by ref", subject: "service:relay", ref: "service:relay", wantAllow: true},
		{name: "by ref, different principal", subject: "service:relay", ref: "service:other"},
		{name: "by group", subject: "group:operators", ref: "user:alice", groups: []string{"group:operators"}, wantAllow: true},
		{name: "by group, not a member", subject: "group:operators", ref: "user:alice", groups: []string{"group:readers"}},
		{name: "by claim", subject: "claim.team=flintwillow", ref: "user:alice", claims: map[string]string{"team": "flintwillow"}, wantAllow: true},
		{name: "by claim, different value", subject: "claim.team=flintwillow", ref: "user:alice", claims: map[string]string{"team": "external"}},
		{name: "by claim, absent", subject: "claim.team=flintwillow", ref: "user:alice"},
		{name: "everyone", subject: "*", ref: "user:alice", wantAllow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := engineFromDoc(t, strings.Replace(doc, "%s", tc.subject, 1))
			who := enginePrincipal(t, tc.ref, tc.claims, tc.groups)
			got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")})
			if got.Allowed != tc.wantAllow {
				t.Fatalf("call:shell_exec = %+v, want allowed=%t", got, tc.wantAllow)
			}
		})
	}
}

// TestPolicyEngineEveryoneReachesAnUnauthenticatedRequest: "*" is the one
// subject that matches with no principal at all — a statement addressed to
// everyone is addressed to a request nobody has authenticated (ADR 0060
// decision 3). A named subject, by contrast, matches nobody then.
func TestPolicyEngineEveryoneReachesAnUnauthenticatedRequest(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  public:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: public
    principals: ["*"]
`)
	if got := engine.Evaluate(PolicyRequest{Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("unauthenticated against \"*\" = %+v, want allowed", got)
	}

	named := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: ops
    principals: [service:relay]
`)
	if got := named.Evaluate(PolicyRequest{Capability: Call("shell_exec")}); got.Allowed {
		t.Errorf("unauthenticated against a named subject = %+v, want denied", got)
	}
}

// TestPolicyEngineFlatStatementMatchesItsOwnPrincipals: an unattached
// statement names its own principals, so it applies only to the ones it names
// (the bundle form takes its holders from the attachment instead).
func TestPolicyEngineFlatStatementMatchesItsOwnPrincipals(t *testing.T) {
	engine := engineFromDoc(t, `
statements:
  - effect: allow
    principals: [group:operators]
    actions: [call]
    resources: [navi/bastilli/tools/shell_exec]
`)
	member := enginePrincipal(t, "user:alice", nil, []string{"group:operators"})
	if got := engine.Evaluate(PolicyRequest{Principal: member, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("flat statement, member = %+v, want allowed", got)
	}
	if got := engine.Evaluate(PolicyRequest{Principal: member, Capability: Call("shell_exec")}); got.Matched != "statement" {
		t.Errorf("Matched = %q, want %q", got.Matched, "statement")
	}

	stranger := enginePrincipal(t, "user:bob", nil, []string{"group:readers"})
	got := engine.Evaluate(PolicyRequest{Principal: stranger, Capability: Call("shell_exec")})
	if got.Allowed {
		t.Errorf("flat statement, non-member = %+v, want denied", got)
	}
	if !strings.Contains(got.Reason, "no policy statement applies") {
		t.Errorf("Reason = %q, want it to say nothing applies", got.Reason)
	}
}

// ── action and resource matching ────────────────────────────────────────

// TestPolicyEngineActionAndResourceWildcards: a wildcard action and a trailing
// `*` resource each grant what they cover, and the sensitive field is the one
// place prefix inheritance does not reach (ADR 0060 decision 4, ADR 0022
// decision 7). The matching itself happens at load; this pins that the engine
// carries it through.
func TestPolicyEngineActionAndResourceWildcards(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  tools:
    - effect: allow
      actions: ["*"]
      resources: [navi/bastilli/tools/*]
attachments:
  - bundle: tools
    principals: [service:relay]
`)
	who := enginePrincipal(t, "service:relay", nil, nil)
	for _, cap := range []Capability{Call("shell_exec"), Call("huly_issue_comment"), Call("thoughts_list")} {
		if got := engine.Evaluate(PolicyRequest{Principal: who, Capability: cap}); !got.Allowed {
			t.Errorf("wildcard tool rule: %s = %+v, want allowed", cap, got)
		}
	}
	// The wildcard covers the tools kind only: a type read is not a tool.
	if got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Read("thought")}); got.Allowed {
		t.Errorf("wildcard tool rule granted read:thought: %+v", got)
	}

	// `types/thought` grants the type and its non-sensitive fields, and does
	// NOT reach the sensitive one.
	types := engineFromDoc(t, `
bundles:
  reader:
    - effect: allow
      actions: [read]
      resources: [navi/bastilli/types/thought]
attachments:
  - bundle: reader
    principals: [service:relay]
`)
	got := types.Evaluate(PolicyRequest{Principal: who, Capability: Read("thought")})
	if !got.Allowed {
		t.Errorf("types/thought rule: read:thought = %+v, want allowed", got)
	}
	got = types.Evaluate(PolicyRequest{Principal: who, Capability: ReadField("thought", "prompt")})
	if !got.Allowed {
		t.Errorf("types/thought rule: read:thought.prompt = %+v, want allowed", got)
	}
	got = types.Evaluate(PolicyRequest{Principal: who, Capability: ReadField("thought", "secret")})
	if got.Allowed {
		t.Errorf("types/thought rule: read:thought.secret = %+v, want denied (a sensitive field is its own grant)", got)
	}

	// Naming the field position grants it.
	secret := engineFromDoc(t, `
bundles:
  reader:
    - effect: allow
      actions: [read]
      resources: [navi/bastilli/types/thought/fields/secret]
attachments:
  - bundle: reader
    principals: [service:relay]
`)
	got = secret.Evaluate(PolicyRequest{Principal: who, Capability: ReadField("thought", "secret")})
	if !got.Allowed {
		t.Errorf("types/thought/fields/secret rule: read:thought.secret = %+v, want allowed", got)
	}
}

// ── conditions ──────────────────────────────────────────────────────────

// TestPolicyEngineConditionsEveryKind: all five condition kinds narrow a
// grant, each passing and failing (ADR 0060 decision 3).
func TestPolicyEngineConditionsEveryKind(t *testing.T) {
	doc := func(cond string) string {
		return `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
      conditions:
` + cond + `
attachments:
  - bundle: ops
    principals: [service:relay]
`
	}
	who := enginePrincipal(t, "service:relay", map[string]string{"team": "flintwillow", "env": "prod"}, nil)

	window := RequestContext{
		Channel:    "console",
		Transport:  "lan",
		RemoteAddr: "10.1.2.3:4242",
		Now:        time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}

	cases := []struct {
		name   string
		cond   string
		ctx    RequestContext
		wantOK bool
	}{
		{name: "claim passes", cond: "        claim.team: flintwillow", ctx: window, wantOK: true},
		{name: "claim fails", cond: "        claim.team: external", ctx: window},
		{name: "channel passes", cond: "        channel: console", ctx: window, wantOK: true},
		{name: "channel fails", cond: "        channel: microphone", ctx: window},
		{name: "transport passes", cond: "        transport: lan", ctx: window, wantOK: true},
		{name: "transport fails", cond: "        transport: lora", ctx: window},
		{name: "network passes", cond: "        network: 10.0.0.0/8", ctx: window, wantOK: true},
		{name: "network fails", cond: "        network: 192.168.0.0/16", ctx: window},
		{
			name:   "time passes",
			cond:   "        time:\n          from: \"2026-01-01T00:00:00Z\"\n          to: \"2026-12-31T00:00:00Z\"",
			ctx:    window,
			wantOK: true,
		},
		{
			name: "time fails",
			cond: "        time:\n          from: \"2027-01-01T00:00:00Z\"\n          to: \"2027-12-31T00:00:00Z\"",
			ctx:  window,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := engineFromDoc(t, doc(tc.cond))
			got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec"), Context: tc.ctx})
			if got.Allowed != tc.wantOK {
				t.Fatalf("call:shell_exec = %+v, want allowed=%t", got, tc.wantOK)
			}
		})
	}
}

// TestPolicyEngineConditionGrouping: a bare map is AND, a list value is OR
// within one key, and `all:`/`any:` group explicitly (ADR 0060 decision 3).
func TestPolicyEngineConditionGrouping(t *testing.T) {
	doc := func(cond string) string {
		return `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
      conditions:
` + cond + `
attachments:
  - bundle: ops
    principals: [service:relay]
`
	}
	who := enginePrincipal(t, "service:relay", map[string]string{"team": "flintwillow"}, nil)

	cases := []struct {
		name   string
		cond   string
		ctx    RequestContext
		wantOK bool
	}{
		{
			name:   "bare map is AND, both hold",
			cond:   "        channel: console\n        transport: lan",
			ctx:    RequestContext{Channel: "console", Transport: "lan"},
			wantOK: true,
		},
		{
			name: "bare map is AND, one fails",
			cond: "        channel: console\n        transport: lan",
			ctx:  RequestContext{Channel: "console", Transport: "lora"},
		},
		{
			name:   "a list value is OR within one key, second holds",
			cond:   "        channel: [console, api]",
			ctx:    RequestContext{Channel: "api"},
			wantOK: true,
		},
		{
			name: "a list value is OR within one key, none holds",
			cond: "        channel: [console, api]",
			ctx:  RequestContext{Channel: "microphone"},
		},
		{
			name:   "all: is AND, both hold",
			cond:   "        all:\n          - channel: console\n          - transport: lan",
			ctx:    RequestContext{Channel: "console", Transport: "lan"},
			wantOK: true,
		},
		{
			name: "all: is AND, one fails",
			cond: "        all:\n          - channel: console\n          - transport: lan",
			ctx:  RequestContext{Channel: "console", Transport: "lora"},
		},
		{
			name:   "any: is OR, second holds",
			cond:   "        any:\n          - channel: console\n          - transport: tailnet",
			ctx:    RequestContext{Transport: "tailnet"},
			wantOK: true,
		},
		{
			name: "any: is OR, none holds",
			cond: "        any:\n          - channel: console\n          - transport: tailnet",
			ctx:  RequestContext{Channel: "api", Transport: "lan"},
		},
		{
			name:   "any: composes with a bare map as AND",
			cond:   "        claim.team: flintwillow\n        any:\n          - channel: console\n          - channel: api",
			ctx:    RequestContext{Channel: "api"},
			wantOK: true,
		},
		{
			name: "any: composes with a bare map as AND, the map fails",
			cond: "        claim.team: external\n        any:\n          - channel: console\n          - channel: api",
			ctx:  RequestContext{Channel: "api"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := engineFromDoc(t, doc(tc.cond))
			got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec"), Context: tc.ctx})
			if got.Allowed != tc.wantOK {
				t.Fatalf("call:shell_exec = %+v, want allowed=%t", got, tc.wantOK)
			}
		})
	}
}

// TestPolicyEngineConditionReadsTheEnginePrincipalNotTheContext: Evaluate sets
// the context principal from the request, so a caller cannot smuggle a second,
// conflicting principal into a claim condition.
func TestPolicyEngineConditionReadsTheEnginePrincipalNotTheContext(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
      conditions:
        claim.team: flintwillow
attachments:
  - bundle: ops
    principals: [service:relay]
`)
	forger := enginePrincipal(t, "service:relay", map[string]string{"team": "flintwillow"}, nil)
	actual := enginePrincipal(t, "service:relay", map[string]string{"team": "external"}, nil)

	got := engine.Evaluate(PolicyRequest{
		Principal:  actual,
		Capability: Call("shell_exec"),
		Context:    RequestContext{Principal: forger},
	})
	if got.Allowed {
		t.Fatalf("call:shell_exec = %+v, want denied (the context principal must not win)", got)
	}
}

// ── bundle resolution, and recursion ────────────────────────────────────

// TestPolicyEngineResolvesBundlesFromTheTrustStore: the bundle NAMES a
// principal carries are opaque to the store, so the engine resolves them
// against the document, and a name the document does not define is ignored
// rather than treated as an error (fail closed).
func TestPolicyEngineResolvesBundlesFromTheTrustStore(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
`)
	held := enginePrincipal(t, "service:relay", nil, nil, "ops", "no-such-bundle")
	if got := engine.Evaluate(PolicyRequest{Principal: held, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("known bundle beside an unknown one = %+v, want allowed", got)
	}
	if got := engine.Evaluate(PolicyRequest{Principal: held, Capability: Call("shell_exec")}); got.Matched != "bundle:ops" {
		t.Errorf("Matched = %q, want %q", got.Matched, "bundle:ops")
	}

	only := enginePrincipal(t, "service:relay", nil, nil, "no-such-bundle")
	got := engine.Evaluate(PolicyRequest{Principal: only, Capability: Call("shell_exec")})
	if got.Allowed {
		t.Errorf("an undefined bundle name granted something: %+v", got)
	}
	if !strings.Contains(got.Reason, "no policy statement applies") {
		t.Errorf("Reason = %q, want it to say nothing applies", got.Reason)
	}
}

// TestPolicyEngineRecursiveGroupBundles: a bundle attached to a PARENT group
// reaches a principal placed in a nested CHILD group, because the trust store
// computes the transitive closure and the engine consumes it (ADR 0060
// decisions 1 and 2a). The document's own attachment on the parent group
// matches the same principal for the same reason.
func TestPolicyEngineRecursiveGroupBundles(t *testing.T) {
	store := writeTrustStore(t, `
principals:
  - ref: user:alice
    groups: [group:platform]
groups:
  group:eng:
    members: [group:platform]
    policies: [ops]
  group:platform:
    members: []
`)
	alice, err := store.Resolve(principal.MustParse("user:alice"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// The store's half: alice is in the child group, the bundle is on the
	// parent, and the closure carries it down.
	if !alice.InGroup(principal.MustParse("group:eng")) {
		t.Fatalf("Groups = %v, want the parent group in the closure", alice.Groups())
	}
	if got := alice.Policies(); len(got) != 1 || got[0] != "ops" {
		t.Fatalf("Policies = %v, want [ops] from the parent group", got)
	}

	engine := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
`)
	if got := engine.Evaluate(PolicyRequest{Principal: alice, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("trust-store bundle on the parent group = %+v, want allowed", got)
	}

	// The document's half: an attachment naming the parent group matches a
	// member of the nested child group, again through the closure.
	byGroup := engineFromDoc(t, `
bundles:
  ops:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: ops
    principals: [group:eng]
`)
	if got := byGroup.Evaluate(PolicyRequest{Principal: alice, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("document attachment on the parent group = %+v, want allowed", got)
	}

	// A bundle on a group reaches the group's members — never its ancestors:
	// the closure runs downward. A member of the child group holds the child's
	// bundle, and an attachment naming that child group matches it.
	downward := engineFromDoc(t, `
bundles:
  platform-only:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: platform-only
    principals: [group:platform]
`)
	if got := downward.Evaluate(PolicyRequest{Principal: alice, Capability: Call("shell_exec")}); !got.Allowed {
		t.Errorf("attachment on the principal's own child group = %+v, want allowed", got)
	}
	if !alice.InGroup(principal.MustParse("group:platform")) {
		t.Fatalf("Groups = %v, want the principal's own group", alice.Groups())
	}
}

// TestPolicyEngineEffectiveBundlesAreDedupedAndSorted: the union is
// deduplicated and ordered, so the applicable statements — and therefore the
// decision — do not depend on map iteration order.
func TestPolicyEngineEffectiveBundlesAreDedupedAndSorted(t *testing.T) {
	engine := engineFromDoc(t, `
bundles:
  aaa:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
  zzz:
    - effect: allow
      actions: [call]
      resources: [navi/bastilli/tools/shell_exec]
attachments:
  - bundle: zzz
    principals: [service:relay]
  - bundle: aaa
    principals: [service:relay]
  - bundle: aaa
    principals: ["*"]
`)
	who := enginePrincipal(t, "service:relay", nil, nil, "aaa")
	got := engine.effectiveBundles(who)
	if len(got) != 2 || got[0] != "aaa" || got[1] != "zzz" {
		t.Fatalf("effectiveBundles = %v, want [aaa zzz]", got)
	}
	if got := engine.Evaluate(PolicyRequest{Principal: who, Capability: Call("shell_exec")}); got.Matched != "bundle:aaa" {
		t.Errorf("Matched = %q, want the first bundle in sorted order", got.Matched)
	}
}
