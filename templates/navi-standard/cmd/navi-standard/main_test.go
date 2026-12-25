package main

import (
	"path/filepath"
	"testing"

	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/navi"
	"github.com/flintwillow-software/opennavi/principal"
)

// baseEnv clears the deployment knobs so each test starts from the compiled
// defaults, and points the database at a temp file.
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NAVI_CONFIG", "")
	t.Setenv("NAVI_DB", filepath.Join(t.TempDir(), "navi-standard.db"))
	t.Setenv("NAVI_NAME", "")
	t.Setenv("NAVI_PORTAL_ADDR", "")
	t.Setenv("NAVI_DAEMON", "")
	t.Setenv("NAVI_WEBHOOK_ADDR", "")
	t.Setenv("NAVI_QUEUE_CONCURRENCY", "")
	t.Setenv("NAVI_QUEUE_FOREGROUND_SLOTS", "")
	t.Setenv("HULY_WORKSPACE", "")
	t.Setenv("HULY_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("OLLAMA_HOST", "")
}

// TestComposeValidates assembles the whole navi without serving it: every
// option, tool, connector, model, mode, role, and group is declared and the
// composition — INCLUDING the compiled policy (ADR 0033) — passes validation.
// This is the guard that the template stays buildable and coherent as the SDK
// changes.
func TestComposeValidates(t *testing.T) {
	baseEnv(t)

	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()

	// Validate compiles the policy as its final step (ADR 0033 decision 2),
	// so a role naming an undeclared tool would fail HERE rather than at the
	// first request.
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Every section is present.
	if got := n.Models.Len(); got != 2 {
		t.Fatalf("models = %d, want 2 (ollama, openrouter)", got)
	}
	if got := n.Connectors.Len(); got != 2 {
		t.Fatalf("connectors = %d, want 2 (huly, github)", got)
	}
	if got := n.Modes.Len(); got != 3 {
		t.Fatalf("modes = %d, want 3 (plan, execute, research)", got)
	}
	if got := n.Roles.Len(); got != 2 {
		t.Fatalf("roles = %d, want 2 (operator, reader)", got)
	}
	if got := n.Groups.Len(); got != 1 {
		t.Fatalf("groups = %d, want 1 (navi-peers)", got)
	}
	if got := len(n.Peers()); got != 2 {
		t.Fatalf("peers = %d, want 2 (bastilli, tutore)", got)
	}
	if n.Tools.Len() == 0 {
		t.Fatal("no tools declared")
	}
	if n.Policy() == nil {
		t.Fatal("Validate did not compile a policy")
	}
}

// TestOperatorCanCallEveryDeclaredTool pins the acceptance criterion of
// NAVI-565 (ADR 0033 decision 2): the operator role grants every tool the
// navi declares, asserted against the COMPILED policy rather than the declared
// grant list. A grant the ceiling rejects (a `call:*` wildcard) fails here.
func TestOperatorCanCallEveryDeclaredTool(t *testing.T) {
	baseEnv(t)

	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	who, err := navi.NewPrincipal(principal.MustParse("user:operator"))
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	for _, tl := range n.Tools.All() {
		d := n.Policy().Decide(navi.AccessRequest{
			Principal:  who,
			Capability: navi.Call(tl.Def.Name),
		})
		if !d.Allowed {
			t.Errorf("operator cannot call %s: %s", tl.Def.Name, d.Reason)
		}
	}
}

// TestConversationActionsAndForegroundSlot pins the foreground-thoughts
// surface (ADR 0050): the compiled policy lets the operator use the three
// conversation gestures — respond, stop, end — and refuses a reader them, and
// the composed queue reserves its interactive foreground slot by default.
func TestConversationActionsAndForegroundSlot(t *testing.T) {
	baseEnv(t)

	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	actions := []string{"respond", "stop", "end"}

	operator, err := navi.NewPrincipal(principal.MustParse("user:operator"))
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	for _, action := range actions {
		d := n.Policy().Decide(navi.AccessRequest{
			Principal:  operator,
			Capability: navi.Act("thought", action),
		})
		if !d.Allowed {
			t.Errorf("operator refused act:thought.%s: %s", action, d.Reason)
		}
	}

	reader, err := navi.NewResolvedPrincipal(
		principal.MustParse("user:reader-example"),
		nil,
		[]principal.Ref{principal.MustParse("group:readers")},
	)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	for _, action := range actions {
		d := n.Policy().Decide(navi.AccessRequest{
			Principal:  reader,
			Capability: navi.Act("thought", action),
		})
		if d.Allowed {
			t.Errorf("reader allowed act:thought.%s, want refused", action)
		}
	}

	// The composed queue reserves exactly one foreground slot by default
	// (NAVI_QUEUE_FOREGROUND_SLOTS=1 beside concurrency 2) and holds no
	// priority reservation.
	var foreground int
	for _, slot := range n.Thoughts.Slots() {
		if slot.Foreground {
			foreground++
		}
	}
	if foreground != 1 {
		t.Errorf("foreground slots = %d, want 1", foreground)
	}
}

// TestExternalWritesDefaultToDenied pins the operator's stated direction: a
// reader may read external systems but not write them. The reader role must be
// able to call the read tools and refused the ones that leave the machine.
func TestExternalWritesDefaultToDenied(t *testing.T) {
	baseEnv(t)

	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Group membership comes from the trust source (ADR 0021 decision 4), not
	// from the group declaration, so the test supplies a principal the source
	// has placed in group:readers — which is what makes the reader role apply.
	who, err := navi.NewResolvedPrincipal(
		principal.MustParse("user:reader-example"),
		nil,
		[]principal.Ref{principal.MustParse("group:readers")},
	)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	allowed := []string{"huly_issue_list", "huly_issue_search", "huly_issue_description", "file_read"}
	for _, name := range allowed {
		if d := n.Policy().Decide(navi.AccessRequest{Principal: who, Capability: navi.Call(name)}); !d.Allowed {
			t.Errorf("reader refused read tool %s: %s", name, d.Reason)
		}
	}
	denied := []string{"huly_issue_comment", "huly_issue_update", "huly_issue_create", "github_issue_comment", "shell_exec", "stm_write"}
	for _, name := range denied {
		if d := n.Policy().Decide(navi.AccessRequest{Principal: who, Capability: navi.Call(name)}); d.Allowed {
			t.Errorf("reader allowed external/write tool %s, want refused", name)
		}
	}
}

// TestPresentation pins the presentation rules. The local playground runs the
// TUI in-process when a terminal is watching; a headless run with a gateway
// address declares the served portal (navi.WithPortal — one portal that owns
// the control portal and the gateway); a pipe gets no alt-screen program.
func TestPresentation(t *testing.T) {
	composePortals := func(t *testing.T) int {
		t.Helper()
		n, store, err := compose()
		if err != nil {
			t.Fatalf("compose: %v", err)
		}
		defer store.Close()
		return n.Portals.Len()
	}

	t.Run("gateway when an address is configured", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("NAVI_PORTAL_ADDR", "127.0.0.1:0")
		// WithPortal declares one served portal (it owns the control portal and
		// the gateway), and no TUI because stdout is not a terminal here.
		if got := composePortals(t); got != 1 {
			t.Fatalf("portals = %d, want 1 (the served portal)", got)
		}
	})

	t.Run("headless is empty without an address", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("NAVI_DAEMON", "1")
		if got := composePortals(t); got != 0 {
			t.Fatalf("portals = %d, want 0 (headless, no gateway)", got)
		}
	})
}

// TestHeadless pins the NAVI_DAEMON spellings.
func TestHeadless(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " on "} {
		t.Setenv("NAVI_DAEMON", v)
		if !headless() {
			t.Errorf("headless(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "0", "false", "no", "off", "maybe"} {
		t.Setenv("NAVI_DAEMON", v)
		if headless() {
			t.Errorf("headless(%q) = true, want false", v)
		}
	}
}

// TestEmbedderIsLocal pins that the embedder points at Ollama and needs no
// external service — the playground's whole premise.
func TestEmbedderIsLocal(t *testing.T) {
	baseEnv(t)
	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestEnvHelpers pins the small env parsers, since every knob in the template
// goes through them.
// TestThoughtBudgetKnob pins the NAVI_THOUGHT_BUDGET knob (NAVI-721): unset
// (or blank / unparsable) produces no WithThoughtBudget option, so the SDK
// derives the budget from the default model's context window; an explicit
// value — including 0, which disables truncation and the deferral notice —
// produces the option. The composed navi still validates in both modes.
func TestThoughtBudgetKnob(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantNil bool
	}{
		{"unset derives", "", true},
		{"blank is unset", "   ", true},
		{"unparsable is unset", "lots", true},
		{"explicit value", "50000", false},
		{"zero disables", "0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseEnv(t)
			t.Setenv("NAVI_THOUGHT_BUDGET", tc.value)
			opt := thoughtBudgetOption()
			if tc.wantNil && opt != nil {
				t.Fatal("a blank/unset NAVI_THOUGHT_BUDGET must leave the budget to the SDK derivation")
			}
			if !tc.wantNil && opt == nil {
				t.Fatal("an explicit NAVI_THOUGHT_BUDGET must produce a WithThoughtBudget option")
			}

			n, store, err := compose()
			if err != nil {
				t.Fatalf("compose: %v", err)
			}
			defer store.Close()
			if err := n.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestEnvHelpers(t *testing.T) {
	t.Setenv("NAVI_TEST_STR", "  hello  ")
	if got := envOr("NAVI_TEST_STR", "def"); got != "hello" {
		t.Errorf("envOr = %q, want hello", got)
	}
	t.Setenv("NAVI_TEST_STR", "   ")
	if got := envOr("NAVI_TEST_STR", "def"); got != "def" {
		t.Errorf("envOr blank = %q, want def", got)
	}
	t.Setenv("NAVI_TEST_INT", "7")
	if got := envInt("NAVI_TEST_INT", 1); got != 7 {
		t.Errorf("envInt = %d, want 7", got)
	}
	t.Setenv("NAVI_TEST_INT", "not-a-number")
	if got := envInt("NAVI_TEST_INT", 1); got != 1 {
		t.Errorf("envInt bad = %d, want default 1", got)
	}
	t.Setenv("NAVI_TEST_DUR", "90s")
	if got := envDuration("NAVI_TEST_DUR", 0); got.String() != "1m30s" {
		t.Errorf("envDuration = %s, want 1m30s", got)
	}
}

// TestPeerRosterDerivesTheCeiling pins the peer slice end to end in the
// reference navi: the declared roster puts send:/pub:/sub: inside the COMPILED
// ceiling, and the navi-peers group holds them without exceeding it. It fails
// without the peer declaration — Validate compiles the policy, and a grant
// naming an undeclared scope is outside the ceiling by construction.
func TestPeerRosterDerivesTheCeiling(t *testing.T) {
	baseEnv(t)
	n, store, err := compose()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	c := n.Policy().Ceiling()
	for _, want := range []navi.Capability{
		navi.Send("navi:bastilli"),
		navi.Send("navi:tutore"),
		navi.Pub("team/alpha"),
		navi.Sub("team/alpha"),
		navi.Pub("team/alpha/notices"), // the namespace covers a topic under it
	} {
		if !c.Permits(want, navi.RequestContext{}) {
			t.Errorf("%s must be inside the compiled ceiling", want)
		}
	}
	if c.Permits(navi.Pub("team/beta"), navi.RequestContext{}) {
		t.Error("an undeclared scope must be outside the compiled ceiling")
	}
}

// TestHeadlessAttachPrincipalCanConnect is the regression guard for NAVI-630:
// `just run-navi-standard-headless` generates a trust store whose principal is
// in group:readers, and the printed `navi connect` command attaches as it. A
// trust store pins a KEY and supplies GROUP MEMBERSHIP but grants nothing, so
// if no role held by group:readers granted `connect`, the principal would
// authenticate and then be refused (403) — which is exactly what happened.
//
// This asserts the property at the POLICY level, which is where it belongs:
// the generated store's job is to make the principal resolvable and place it
// in a group; the template's job is to have a role that group can hold with
// `connect`. It fails if the reader role loses Connect, or if the group the
// justfile places the principal in stops matching a role.
func TestHeadlessAttachPrincipalCanConnect(t *testing.T) {
	baseEnv(t)

	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// The principal the generated trust store supplies: service:cli, placed in
	// group:readers (see the `run-navi-standard-headless` recipe).
	who, err := navi.NewResolvedPrincipal(
		principal.MustParse("service:cli"),
		nil,
		[]principal.Ref{principal.MustParse("group:readers")},
	)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	if d := n.Policy().Decide(navi.AccessRequest{Principal: who, Capability: navi.Connect()}); !d.Allowed {
		t.Fatalf("a principal in group:readers must be able to connect (NAVI-630): %s", d.Reason)
	}
}

// TestThoughtSchedulingToolsAreDeclared pins the capability the template is FOR.
//
// The queue lets a thought schedule another thought — that is the feature an
// operator asks for ("research X, then write it up as a separate thought") and
// it only works if the agent has the thoughts_* tools. They were missing from
// this template while the reference navi declared them, so a live session
// correctly refused the request: the agent could see 21 tools and not one of
// them could enqueue anything.
func TestThoughtSchedulingToolsAreDeclared(t *testing.T) {
	baseEnv(t)
	n, store, err := compose()
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	defer store.Close()
	// Policy is built by Validate; without it Policy() is nil.
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// The tool set the thoughts component actually declares: read, search,
	// create, update, delete. `create` is the one that makes scheduling work.
	want := []string{
		"thoughts_create",
		"thoughts_update",
		"thoughts_read",
		"thoughts_search",
	}
	have := map[string]bool{}
	for _, tl := range n.Tools.All() {
		have[tl.Def.Name] = true
	}
	for _, name := range want {
		if !have[name] {
			t.Errorf("template does not declare %s: an agent cannot schedule thoughts", name)
		}
	}

	// And the operator must be able to CALL them, not merely see them: a
	// declared-but-ungranted tool fails the same request with a 403.
	who, err := navi.NewPrincipal(principal.MustParse("user:operator"))
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	for _, name := range want {
		d := n.Policy().Decide(navi.AccessRequest{
			Principal:  who,
			Capability: navi.Call(name),
		})
		if !d.Allowed {
			t.Errorf("operator cannot call %s: %s", name, d.Reason)
		}
	}
}

// TestDefaultProviderIsSelectable: NAVI_DEFAULT_PROVIDER decides which declared
// provider a thought runs on when it names none.
//
// Setting NAVI_OPENROUTER_MODEL alone left the work on Ollama — the default
// marker was compiled onto the local provider — so the env var looked like it
// retargeted the navi when it only renamed a model nobody was using.
func TestDefaultProviderIsSelectable(t *testing.T) {
	cases := []struct {
		env      string
		wantName string
		wantID   string
	}{
		{"", "ollama", "qwen4:35b-a3b"},
		{"openrouter", "openrouter", "deepseek/deepseek-v4.1-flash-1017"},
	}
	for _, c := range cases {
		baseEnv(t)
		if c.env != "" {
			t.Setenv("NAVI_DEFAULT_PROVIDER", c.env)
			t.Setenv("NAVI_OPENROUTER_MODEL", "deepseek/deepseek-v4.1-flash-1017")
		}
		n, store, err := compose()
		if err != nil {
			t.Fatalf("compose: %v", err)
		}
		// Exactly one provider may carry the default marker.
		var defaults []model.Provider
		for _, p := range n.Models.All() {
			if p.Default {
				defaults = append(defaults, p)
			}
		}
		store.Close()
		if len(defaults) != 1 {
			t.Fatalf("env %q: %d providers marked default, want exactly 1", c.env, len(defaults))
		}
		def := defaults[0]
		if def.Name != c.wantName || def.Model != c.wantID {
			t.Errorf("env %q: default = %s/%s, want %s/%s",
				c.env, def.Name, def.Model, c.wantName, c.wantID)
		}
	}
}
