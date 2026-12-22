package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// The thought context budget is derived from the model's context window
// (NAVI-721), not a hardcoded 16,000: a 1M-window model budgeted at 16K
// pivoted/deferred at ~1.5% of its window, and a queue deadlocked on it.
//
// Precedence pinned here:
//
//	explicit WithThoughtBudget (incl. 0 = disabled)
//	  > explicit model.WithContextWindow override
//	    > provider MaxContextWindow (known table / live fetch) at a usable fraction
//	      > DefaultThoughtBudget when the window is unknown (4096 fallback)
//
// The tests assemble a navi with a declared provider set and a single thought
// to read the resolved budget off navi_config — the same number assembly,
// planning, the runner, and the TUI meter see.

// budgetNavi builds a navi with one OpenRouter descriptor for modelName and a
// fake credential, so assembly does not fail closed. The descriptor serves
// modelName as its default model and any per-model options are declared the
// way a composition would.
func budgetNavi(t *testing.T, modelName string, extra ...model.Option) *Navi {
	t.Helper()
	clearProviderEnv(t)
	withFakeOpenRouterCredential(t)
	n := New("budget-test", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if err := n.Models.Add(model.OpenRouter(modelName, append([]model.Option{model.Default()}, extra...)...)); err != nil {
		t.Fatal(err)
	}
	return n
}

// resolvedBudget assembles the navi and returns the effective context budget
// reported on navi_config.
func resolvedBudget(t *testing.T, n *Navi) int {
	t.Helper()
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	objs, _, err := n.objects.List(TypeNaviConfig, object.Query{})
	if err != nil {
		t.Fatalf("List(navi_config): %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("navi_config rows = %d, want 1", len(objs))
	}
	got, ok := objs[0].Fields["context_budget"].(int)
	if !ok {
		t.Fatalf("context_budget = %v (%T), want int", objs[0].Fields["context_budget"], objs[0].Fields["context_budget"])
	}
	return got
}

// TestThoughtBudgetDerivesFromModelWindow is the core acceptance: with
// WithThoughtBudget unset, a 1M-window model's budget is proportional to its
// window (half of 1,040,000 = 520,000), not the 16,000 fallback.
func TestThoughtBudgetDerivesFromModelWindow(t *testing.T) {
	n := budgetNavi(t, "deepseek/deepseek-v4.1-flash")
	got := resolvedBudget(t, n)
	want := int(float64(1040000) * ThoughtBudgetFraction)
	if got != want {
		t.Fatalf("derived budget for the 1,040,000-token model = %d, want %d (half the window)", got, want)
	}
	if got == DefaultThoughtBudget {
		t.Fatal("a 1M-window model must not be budgeted at the 16,000 fallback")
	}
}

// TestThoughtBudgetExplicitWindowOverrideBeatsModelDefault pins the override
// requirement: model.WithContextWindow on the descriptor wins over the
// provider's known-table window (for a model the provider cannot resolve or
// whose reported value is wrong).
func TestThoughtBudgetExplicitWindowOverrideBeatsModelDefault(t *testing.T) {
	clearProviderEnv(t)
	withFakeOpenRouterCredential(t)
	n := New("budget-override", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if err := n.Models.Add(model.OpenRouter("deepseek/deepseek-v4.1-flash",
		model.Default(), model.WithContextWindow("deepseek/deepseek-v4.1-flash", 128000))); err != nil {
		t.Fatal(err)
	}
	got := resolvedBudget(t, n)
	if want := int(float64(128000) * ThoughtBudgetFraction); got != want {
		t.Fatalf("explicit WithContextWindow(128000) derived budget = %d, want %d", got, want)
	}
}

// TestThoughtBudgetExplicitBudgetBeatsEverything: WithThoughtBudget is final —
// it beats the model's window, the declared override, and the fallback. And an
// explicit 0 means "disabled", distinct from unset = derive.
func TestThoughtBudgetExplicitBudgetBeatsEverything(t *testing.T) {
	// A navi with BOTH a model whose window is known (1M) and a declared
	// window override on it (128K): an explicit budget must still win.
	clearProviderEnv(t)
	withFakeOpenRouterCredential(t)
	n := New("budget-explicit", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")),
		WithThoughtBudget(50000))
	if err := n.Models.Add(model.OpenRouter("deepseek/deepseek-v4.1-flash",
		model.Default(), model.WithContextWindow("deepseek/deepseek-v4.1-flash", 128000))); err != nil {
		t.Fatal(err)
	}
	if got := resolvedBudget(t, n); got != 50000 {
		t.Fatalf("explicit WithThoughtBudget(50000) = %d, want 50000 (over the 1M window and the 128K override)", got)
	}

	disabled := New("budget-disabled", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")),
		WithThoughtBudget(0))
	if err := disabled.Models.Add(model.OpenRouter("deepseek/deepseek-v4.1-flash", model.Default())); err != nil {
		t.Fatal(err)
	}
	if got := resolvedBudget(t, disabled); got != 0 {
		t.Fatalf("explicit WithThoughtBudget(0) = %d, want 0 (disabled, not derived)", got)
	}
}

// TestThoughtBudgetPerThoughtUnknownWindowFallsBackToDefault: a thought that
// overrides to a model whose window is unknown must get DefaultThoughtBudget
// (16,000), not the default model's derived budget (a 1M default must not
// lend its 520K to a thought on an unresolvable model).
func TestThoughtBudgetPerThoughtUnknownWindowFallsBackToDefault(t *testing.T) {
	clearProviderEnv(t)
	withFakeOpenRouterCredential(t)
	n := New("budget-perthought-unknown", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if err := n.Models.Add(model.OpenRouter("deepseek/deepseek-v4.1-flash", model.Default())); err != nil {
		t.Fatal(err)
	}
	// A second provider whose model has no known window and no declared
	// override: the Ollama adapter's table has no entry for it (4096).
	if err := n.Models.Add(model.Ollama("some/unknown-model")); err != nil {
		t.Fatal(err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}

	// The default thought derives the default model's window (1M → 520K).
	def, err := n.resolveFor(&thought.Thought{ID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.thoughtContextBudget(def); got != int(float64(1040000)*ThoughtBudgetFraction) {
		t.Fatalf("default thought budget = %d, want half the 1M window", got)
	}

	// A thought on the unknown-window model falls back to the 16,000 default,
	// not the default model's 520K.
	unknown, err := n.resolveFor(&thought.Thought{ID: "t2", Provider: "ollama", Model: "some/unknown-model"})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.thoughtContextBudget(unknown); got != DefaultThoughtBudget {
		t.Fatalf("unknown-window per-thought budget = %d, want the %d fallback", got, DefaultThoughtBudget)
	}
}

// TestThoughtBudgetUnresolvableWindowFallsBack: a provider whose window
// lookup fails (the 4096 fallback) is "unknown", not a 4K model — the budget
// stays at DefaultThoughtBudget rather than shrinking to 2048.
func TestThoughtBudgetUnresolvableWindowFallsBack(t *testing.T) {
	// A mock provider reports 4096 unless told otherwise: the failure
	// fallback. Unset budget keeps the 16,000 default.
	mock := llm.NewMockProvider()
	n := New("budget-fallback", WithProvider(mock), WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if got := resolvedBudget(t, n); got != DefaultThoughtBudget {
		t.Fatalf("unresolvable window budget = %d, want the %d fallback", got, DefaultThoughtBudget)
	}

	// The same mock with a real window derives from it (the injected-provider
	// seam is consulted when no descriptor declares a window).
	mock2 := llm.NewMockProvider().WithContextWindow(200000)
	n2 := New("budget-fallback-known", WithProvider(mock2), WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if got, want := resolvedBudget(t, n2), int(float64(200000)*ThoughtBudgetFraction); got != want {
		t.Fatalf("injected provider with a 200,000 window budget = %d, want %d", got, want)
	}
}

// TestThoughtBudgetPerThoughtModelOverride pins the runner path: a thought
// that names another provider/model than the default carries that model's
// window into its budget (the default model's budget is not imposed on it),
// while an explicit WithThoughtBudget is unaffected.
func TestThoughtBudgetPerThoughtModelOverride(t *testing.T) {
	clearProviderEnv(t)
	withFakeOpenRouterCredential(t)
	// OpenRouter (default, 1M-window deepseek from the known table) and
	// Ollama (fallback-capable, local) with a declared 128K window override.
	n := New("budget-perthought", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	if err := n.Models.Add(model.OpenRouter("deepseek/deepseek-v4.1-flash", model.Default())); err != nil {
		t.Fatal(err)
	}
	if err := n.Models.Add(model.Ollama("qwen3.8:27b",
		model.WithContextWindow("qwen3.8:27b", 128000))); err != nil {
		t.Fatal(err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}

	// Default thought: derives the default model's window (1M → 520K).
	def, err := n.resolveFor(&thought.Thought{ID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.thoughtContextBudget(def); got != int(float64(1040000)*ThoughtBudgetFraction) {
		t.Fatalf("default thought budget = %d, want half the 1M window", got)
	}

	// A thought that names the ollama provider gets its declared window
	// (128K → 64K), not the default model's.
	small, err := n.resolveFor(&thought.Thought{ID: "t2", Provider: "ollama", Model: "qwen3.8:27b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.thoughtContextBudget(small); got != int(float64(128000)*ThoughtBudgetFraction) {
		t.Fatalf("per-thought model budget = %d, want half the 128K declared window", got)
	}
}
