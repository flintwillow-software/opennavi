package navi

import (
	"fmt"
	"os"
	"strings"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/config"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/internal/memory"
	"github.com/flintwillow-software/opennavi/internal/provider"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// DefaultSource names the layer that decided the effective default, so a
// running navi can explain where its routing came from instead of leaving
// an operator to guess.
type DefaultSource string

const (
	// SourceEnv — NAVI_PROVIDER / NAVI_MODEL.
	SourceEnv DefaultSource = "env"
	// SourceConfig — the runtime config file's provider.primary/model.
	SourceConfig DefaultSource = "config"
	// SourceBuild — the compiled default (model.Default() or
	// WithDefaultModel).
	SourceBuild DefaultSource = "build-time"
)

// DefaultSelection is the provider/model used by thoughts that name
// neither, plus the layer that chose it.
type DefaultSelection struct {
	Provider string
	Model    string
	Source   DefaultSource
}

// WithRuntimeConfig points the navi at a runtime config file — the same
// YAML the reference runtime reads. A *path* rather than a parsed struct,
// so the public navi package does not leak the internal config type and
// an out-of-repo author can still supply one. Empty means no file layer.
func WithRuntimeConfig(path string) Option {
	return func(n *Navi) { n.runtimeFile = path }
}

// Default returns the resolved default provider/model and the layer that
// decided it. Zero before Run has assembled the navi.
func (n *Navi) Default() DefaultSelection { return n.selection }

// WithProvider replaces provider resolution with a single provider —
// the seam the retired daemon path exposed as RuntimeParams.OverrideProvider.
// It bypasses the declared set and credential resolution entirely, so it is
// for tests and embedding, not for production wiring; a production navi
// declares providers and lets the host resolve them.
func WithProvider(p llm.Provider) Option {
	return func(n *Navi) { n.override = p }
}

// assemble resolves the runtime layers into an effective default and
// builds the provider set. It runs after validation and before freezing,
// because resolution can fail — and a navi whose default provider cannot
// authenticate must fail before it accepts work it could never run.
func (n *Navi) assemble() error {
	// Load the FILE layer only. The baked defaults must not be treated
	// as an explicit config choice, or the compiled default could never
	// win — the same trap the merge chain documents for its flag layer.
	var file *config.RuntimeConfig
	if n.runtimeFile != "" {
		rc, err := config.LoadRuntimeFile(n.runtimeFile)
		if err != nil {
			return err
		}
		file = &rc
	}

	// The navi's own identity (ADR 0031 decision 2), when declared. Loaded
	// here so a malformed key fails the run before anything serves, and
	// generated on first run when the path does not exist.
	if err := n.assembleIdentity(); err != nil {
		return err
	}

	sel, err := n.resolveDefault(file)
	if err != nil {
		return err
	}
	n.selection = sel

	// Runtime endpoint override: the file's provider.endpoint, with
	// OLLAMA_HOST (Ollama-specific) winning for the ollama provider, is
	// applied to the selected descriptor before the provider set is
	// built. This is what lets WithRuntimeConfig retarget an endpoint
	// without the author baking it in.
	models := n.Models.All()
	endpoint := ""
	if file != nil {
		endpoint = strings.TrimSpace(file.Provider.Endpoint)
	}
	if ep := envValue(config.EnvOllamaHost); ep != "" && sel.Provider == "ollama" {
		endpoint = ep
	}
	models = withEndpoint(models, sel.Provider, endpoint)

	set := provider.New(models, nil)
	if n.override != nil {
		// An overridden provider needs no credential and no declared set;
		// the default is still resolved so the selection remains
		// reportable.
		n.providers = set
	} else {
		if sel.Provider != "" {
			if _, err := set.For(sel.Provider); err != nil {
				return fmt.Errorf("navi: default provider: %w", err)
			}
		}
		n.providers = set
	}

	// Fallback chain (ADR 0009): only for thoughts that name no provider,
	// matching the reference runtime's resolution. An unknown fallback fails
	// assembly rather than degrading silently.
	if n.override == nil {
		fbName := n.fallbackName
		if fbName == "" && file != nil {
			fbName = strings.TrimSpace(file.Provider.Fallback)
		}
		if fbName != "" {
			primary, perr := set.For(sel.Provider)
			if perr != nil {
				return fmt.Errorf("navi: fallback primary: %w", perr)
			}
			fb, ferr := set.For(fbName)
			if ferr != nil {
				return fmt.Errorf("navi: fallback provider %q: %w", fbName, ferr)
			}
			chain, cerr := llm.NewProviderFallback(primary, fb, retryFromConfig(file))
			if cerr != nil {
				return fmt.Errorf("navi: fallback chain: %w", cerr)
			}
			n.fallback = chain
		}
	}

	// The derived per-thought context budget (NAVI-721): unset WithThoughtBudget
	// resolves to a fraction of the default model's context window — an
	// explicit model.WithContextWindow override first, then the provider's own
	// MaxContextWindow, then DefaultThoughtBudget when the window is unknown.
	// It runs after the provider set and default selection are resolved and
	// before anything is queued, so assembly, planning, navi_config and the
	// TUI meter all report the same number.
	n.deriveThoughtBudget()

	// Resolve the datastore candidate set and bind the stable handle.
	// This is assembly-time binding validation (ADR 0011 decision 4):
	// registration checked the shape, this checks that a handle with a
	// consumer actually resolves.
	if err := n.assembleDatastore(file); err != nil {
		return err
	}

	// Apply the deployment's thought_queue override (NAVI-605). The queue
	// is constructed in New, before the runtime config file is read, so a
	// `thought_queue` block was previously a documented surface with no
	// effect: a navi built on this package silently ran the framework
	// default. Rebuild the queue with the file's values now that they are
	// known — after the datastore is bound so the new queue recovers the
	// same persisted work. An explicit WithQueueConfig is the build-time
	// layer and a non-zero file value overrides it, matching the
	// env > config > build precedence the rest of assembly uses; this
	// includes foreground_slots (ADR 0050 decision 4), so a file value
	// overrides a build-time reservation (the reference binary's
	// hardcoded ForegroundSlots = 1) and an absent field keeps it.
	if err := n.applyQueueConfig(file); err != nil {
		return err
	}

	// Short-term memory (when declared) needs the bound datastore, and adds
	// its write tool to the catalog before the registry is built.
	if err := n.assembleMemory(); err != nil {
		return err
	}

	// The compiled skill set: authored skills plus the generated core skills
	// and inventory (ADR 0013 decision 6). Built after the component
	// collections are known so the inventory cannot drift from main.go.
	n.assembleSkills()

	// Build the runtime tool registry from the declared collection and set
	// the compiled default active set under the permission ceiling.
	reg, err := n.buildRegistry()
	if err != nil {
		return err
	}
	n.registry = reg

	// The compiled authorization policy (ADR 0021 decisions 3 and 11): the
	// ceiling is derived from everything declared above — the catalog and the
	// exposed types — and the declared roles and groups are compiled against
	// it. Last, so a policy naming something undeclared fails the run.
	if err := n.compilePolicy(); err != nil {
		return err
	}

	// The runtime policy-document store (ADR 0060 decisions 2 and 6), when one
	// is declared: the ceiling is compiled by now, so the loader the runtime
	// compiles through has the surface it clamps against. A nil declaration is
	// a configuration error, reported the way every other assembly failure is.
	if err := n.assemblePolicyStore(); err != nil {
		return err
	}

	// The backward-half clock-plausibility check (NAVI-414, ADR 0076): now
	// that the queue has recovered the persisted thoughts, compare the wall
	// clock against the build time and the newest persisted timestamp. A
	// clock before either is implausible and deferred work will not run; the
	// check warns and records a health entry (D1/D4) and otherwise changes
	// nothing (D2: degraded serve, not a refusal; D5: testable via the clock
	// seam). It does not cover the forward half (D3).
	n.clockCheckResult = n.checkClock()
	if n.clockCheckResult.implausible() {
		h, bad := n.reportClockCheck()
		if bad {
			n.clockHealth = &h
		}
	}
	return nil
}

// assembleMemory builds the short-term memory service when the navi declares
// it (WithShortTermMemory). Memory requires a datastore (ADR 0011 decision
// 9): declaring it with no bound candidate fails here with a clear error
// rather than silently dropping what the navi believed it was keeping.
func (n *Navi) assembleMemory() error {
	if !n.shortTermMemory {
		return nil
	}
	if !n.Datastores.handle.Bound() {
		return fmt.Errorf("%w: short-term memory requires a datastore, but no candidate is bound", ErrInvalid)
	}

	// The navi's own service principal is the navi-wide common bucket (ADR 0053
	// decision 3): readable by every thought, writable only by navi-originated
	// ones. Each memory call supplies its own acting subject; this one is the
	// common partition both tiers fall back to.
	subject, err := principal.New(principal.KindNavi, n.name)
	if err != nil {
		return fmt.Errorf("navi: short-term memory subject: %w", err)
	}
	// The token counter the budget gate uses is the same one assembly
	// truncation and the deferral notice use, so the three agree on how full
	// a thought is (ADR 0039 decision 3).
	var counter memory.TokenCounter
	if n.tokenizer != nil {
		counter = n.tokenizer
	}

	// The cleanup scheduler (ADR 0039 decisions 4-8): the memory service
	// wakes it when a scope is over budget, and the runtime's completion
	// listener wakes it when a plan drains. It is built BEFORE the service so
	// the hydrate-time over-budget report has somewhere to land, and its event
	// listener is registered in New.
	n.cleanup = newCleanup(n)

	svc, err := memory.New(memory.Config{
		Memory:  n.Datastores.handle.Memory(),
		Submit:  n.Datastores.handle.Submit,
		Subject: subject,
		// Per-scope budgets (ADR 0039 decision 2), declared with
		// WithShortTermMemoryBudget; a scope with none gets the default.
		Budgets: n.stmBudget,
		Counter: counter,
		// Live view (ADR 0017 decision 6): a persisted memory mutation is a
		// create/update/delete delta on the object surface.
		OnChange: n.memoryChanged,
		// A scope found over budget — on a refused write or on hydrate —
		// schedules a cleanup (ADR 0039 decision 4).
		OnOverBudget: n.cleanup.signalOverBudget,
	})
	if err != nil {
		return fmt.Errorf("navi: short-term memory: %w", err)
	}
	n.shortMemory = svc

	// The long-term tier (ADR 0037 decision 2): the searched archive, reached
	// only through a tool call and never injected. It is built alongside the
	// short-term service so both tiers' tools are declared together, and it
	// holds no cache — a cached archive entry would risk leaking into the
	// always-loaded set, which is the context cost the tier boundary exists to
	// avoid.
	lt, err := memory.NewLongTerm(n.Datastores.handle.Memory(), subject, memory.LongTermConfig{
		// The declared embedder (ADR 0040 decision 1). Nil is keyword-only
		// search, which is a supported configuration, not a degraded one
		// (decision 2) — so this is passed through rather than required.
		Embedder: n.embedder,
		// The active backend's vector index, when it has one (decision 7).
		// Discovered from the handle rather than assumed, so a backend
		// without one is keyword-only rather than an assembly failure.
		Vectors: n.Datastores.handle.VectorStore(),
	})
	if err != nil {
		return fmt.Errorf("navi: long-term memory: %w", err)
	}
	n.longMemory = lt

	tools, err := memory.Tools(svc, lt)
	if err != nil {
		return fmt.Errorf("navi: memory tools: %w", err)
	}
	for _, t := range tools {
		if err := n.Tools.Add(t); err != nil {
			return err
		}
	}
	return nil
}

// assembleDatastore selects the active backend from the compiled candidates
// and the runtime config, opens it, and binds the stable handle. The navi
// runtime itself consumes the thought/transcript view, so declaring a
// candidate means history is persisted through it.
func (n *Navi) assembleDatastore(file *config.RuntimeConfig) error {
	// The run path is RAM-first: the ordered writer owns persistence,
	// configured before the handle binds the active backend.
	n.Datastores.handle.SetWriterConfig(datastore.WriterConfig{
		Interval: n.datastoreFlushInterval,
		OnError: func(w datastore.Write, err error) {
			n.log.Error("datastore write failed; will retry next drain",
				"aggregate", string(w.Aggregate), "key", w.Key, "err", err)
		},
	})

	cfg := datastore.Config{}
	if file != nil && file.Datastore != nil {
		cfg.Backend = file.Datastore.Backend
		cfg.Params = file.Datastore.Params
		if len(file.Datastore.Routing) > 0 {
			routing := make(map[datastore.Aggregate]string, len(file.Datastore.Routing))
			for agg, backend := range file.Datastore.Routing {
				routing[datastore.Aggregate(agg)] = backend
			}
			cfg.Routing = routing
		}
	}
	if err := n.Datastores.activate(cfg); err != nil {
		return err
	}
	if n.Datastores.handle.Bound() {
		n.transcripts = n.Datastores.handle.Thoughts()
		// The queue was built before the datastore resolved; adopt any
		// thoughts persisted in a previous process now that its store is
		// bound. Idempotent.
		n.Thoughts.Recover()
	}
	return nil
}

// applyQueueConfig rebuilds the thought queue with the runtime config
// file's thought_queue values, which New could not see because the file is
// read at assembly. It is a no-op when the file declares no thought_queue,
// so an unconfigured navi keeps the queue New built (framework defaults or
// an explicit WithQueueConfig).
//
// Precedence for every field (max_concurrent, priority_slots,
// foreground_slots, slot_exhaustion): the config file is the deployment
// layer and wins over the build-time WithQueueConfig; a partial block
// changes only the fields it names, and 0/absent means "not named" (so a
// build-time foreground reservation survives unless the file states one).
// ForegroundSlots joins the early return: a block naming only
// foreground_slots must not be ignored (ADR 0050 decision 4).
//
// The queue has no reconfigure seam, and rebuilding is safe here because
// assembly runs before serving: the queue is empty apart from recovery,
// and the store is a stable handle, so the replacement sees the same
// persisted thoughts. Recover is re-run so the rebuilt queue adopts them.
func (n *Navi) applyQueueConfig(file *config.RuntimeConfig) error {
	if file == nil || file.ThoughtQueue == nil {
		return nil
	}
	tq := file.ThoughtQueue
	if tq.MaxConcurrent == 0 && tq.PrioritySlots == 0 && tq.ForegroundSlots == 0 && tq.SlotExhaustion == "" {
		return nil
	}

	// Start from what New built (the framework default or the author's
	// WithQueueConfig) and apply only the fields the file names, so a
	// partial block changes only what it states.
	cfg := thought.Config{
		MaxConcurrent:     2,
		ReconcileInterval: -1,
		FlushInterval:     0,
		SlotExhaustion:    thought.PolicyQueue,
	}
	if n.queueConfig != nil {
		cfg = *n.queueConfig
	}
	if tq.MaxConcurrent > 0 {
		cfg.MaxConcurrent = tq.MaxConcurrent
	}
	if tq.PrioritySlots > 0 {
		cfg.PrioritySlots = tq.PrioritySlots
	}
	if tq.ForegroundSlots > 0 {
		cfg.ForegroundSlots = tq.ForegroundSlots
	}
	if tq.SlotExhaustion != "" {
		cfg.SlotExhaustion = thought.SlotExhaustionPolicy(tq.SlotExhaustion)
	}

	q, err := thought.NewQueue(cfg, n.queueStore)
	if err != nil {
		return fmt.Errorf("navi: thought queue (runtime config): %w", err)
	}
	q.SetAssembler(n.assembleThought)
	if n.inflight != nil {
		q.SetSteeringRouter(n.inflight.steer)
		q.SetTurnStopper(n.inflight.abort)
	}
	n.Thoughts = q

	// The datastore is bound by now, so adopt persisted work into the
	// rebuilt queue (idempotent, as in assembleDatastore).
	if n.Datastores.handle.Bound() {
		n.Thoughts.Recover()
	}
	return nil
}

// resolveDefault applies the override chain for thoughts that name no
// provider/model: env > config > build-time. The two halves resolve
// independently, so an operator can retarget the provider without also
// pinning a model — and retargeting the provider does NOT drag the old
// provider's model along, which is why the model's build-time fallback
// follows the *selected* provider rather than the compiled default.
func (n *Navi) resolveDefault(file *config.RuntimeConfig) (DefaultSelection, error) {
	buildProvider, buildSource, err := n.buildTimeDefault()
	if err != nil {
		return DefaultSelection{}, err
	}

	sel := DefaultSelection{Provider: buildProvider, Source: buildSource}
	switch {
	case envValue(config.EnvProvider) != "":
		sel.Provider, sel.Source = envValue(config.EnvProvider), SourceEnv
	case file != nil && strings.TrimSpace(file.Provider.Primary) != "":
		sel.Provider, sel.Source = strings.TrimSpace(file.Provider.Primary), SourceConfig
	}

	switch {
	case envValue(config.EnvModel) != "":
		sel.Model = envValue(config.EnvModel)
	case file != nil && strings.TrimSpace(file.Provider.Model) != "":
		sel.Model = strings.TrimSpace(file.Provider.Model)
	default:
		// The selected provider's own declared model.
		if p, ok := n.Models.Get(sel.Provider); ok {
			sel.Model = p.Model
		}
	}
	return sel, nil
}

// buildTimeDefault returns the compiled default: the explicit
// WithDefaultModel option if set, otherwise the descriptor marked
// model.Default(). Both are the build-time layer; the explicit option is
// the more specific statement and wins.
func (n *Navi) buildTimeDefault() (string, DefaultSource, error) {
	if n.defaultProvider != "" {
		p, ok := n.Models.Get(n.defaultProvider)
		if !ok {
			return "", "", fmt.Errorf("%w: default model %q is not a declared provider",
				ErrInvalid, n.defaultProvider)
		}
		return p.Name, SourceBuild, nil
	}
	for _, p := range n.Models.All() {
		if p.Default {
			return p.Name, SourceBuild, nil
		}
	}
	return "", SourceBuild, nil
}

// resolveFor picks the adapter and model for one thought. The thought's
// own overrides win over the navi default (ADR 0009), and an unknown name
// is an error rather than a silent fallback — routing work to a different
// model than the caller asked for is worse than failing.
func (n *Navi) resolveFor(pt *thought.Thought) (modelSelection, error) {
	if n.override != nil {
		modelName := pt.Model
		if modelName == "" {
			modelName = n.selection.Model
		}
		// No descriptor set to declare an override, but the injected provider
		// still reports its own window for the model it serves.
		return modelSelection{provider: n.override, model: modelName,
			window: n.override.MaxContextWindow(llm.Config{Provider: n.override.Name(), Model: modelName})}, nil
	}
	if n.providers == nil {
		return modelSelection{}, fmt.Errorf("navi: resolve provider before serving")
	}
	// A thought that names no provider uses the default selection, and the
	// configured fallback chain applies to exactly that path. The fallback
	// is a provider chain, not an upstream routing choice, so it carries no
	// per-model options (ADR 0034).
	if pt.Provider == "" && n.fallback != nil {
		modelName := pt.Model
		if modelName == "" {
			modelName = n.selection.Model
		}
		return modelSelection{provider: n.fallback, model: modelName,
			options: n.modelOptions(n.selection.Provider, modelName),
			window:  n.contextWindowFor(n.selection.Provider, modelName)}, nil
	}
	name := pt.Provider
	if name == "" {
		name = n.selection.Provider
	}
	if name == "" {
		return modelSelection{}, fmt.Errorf("navi: thought %s names no provider and no default is declared", pt.ID)
	}
	p, err := n.providers.For(name)
	if err != nil {
		return modelSelection{}, err
	}
	modelName := pt.Model
	if modelName == "" {
		modelName = n.selection.Model
	}
	return modelSelection{provider: p, model: modelName, options: n.modelOptions(name, modelName),
		window: n.contextWindowFor(name, modelName)}, nil
}

// modelSelection is one thought's provider selection (ADR 0009) together with the
// per-model request options that selection carries (ADR 0034). They travel
// together because the options belong to the model actually selected, and
// resolving them separately is how they would drift.
//
// window is the context window resolved for the selected model (NAVI-721):
// the budget derived for that model's thought, or the navi's explicit budget
// when one is set. The runner uses it when an explicit budget is unset so a
// thought that overrides the model gets a proportional budget, not the
// default model's.
type modelSelection struct {
	provider llm.Provider
	model    string
	options  model.ModelOptions
	window   int
}

// thoughtContextBudget is the context budget for one thought: the explicit
// WithThoughtBudget when set (0 = disabled stays disabled), else the window
// derived for the selected model at a usable fraction, else the
// DefaultThoughtBudget fallback. The fallback is DefaultThoughtBudget — not
// n.thoughtBudget, which holds the DEFAULT model's derived budget: a thought
// that overrides to a model whose window is unknown must not silently inherit
// the default model's 520K.
func (n *Navi) thoughtContextBudget(sel modelSelection) int {
	if n.thoughtBudgetSet {
		return n.thoughtBudget
	}
	if sel.window >= MinUsableContextWindow {
		return int(float64(sel.window) * ThoughtBudgetFraction)
	}
	return DefaultThoughtBudget
}

// modelOptions returns the declared request options for a provider/model
// pair, or the zero value when the provider declares none. A model override
// to a model with no declaration carries no options rather than another
// model's (ADR 0034 decision 1).
func (n *Navi) modelOptions(providerName, modelName string) model.ModelOptions {
	if n.providers == nil || modelName == "" {
		return model.ModelOptions{}
	}
	d, ok := n.providers.Find(providerName)
	if !ok {
		return model.ModelOptions{}
	}
	// A provider that does not declare the model itself may still be one of
	// several declaring options for the same model id (e.g. a second endpoint
	// for the same upstream model); fall back to a descriptor that does.
	if opts := d.OptionsFor(modelName); opts.Routing != nil || opts.Reasoning != nil {
		return opts
	}
	for _, other := range n.providers.Descriptors() {
		if opts := other.OptionsFor(modelName); opts.Routing != nil || opts.Reasoning != nil {
			return opts
		}
	}
	return model.ModelOptions{}
}

// withEndpoint returns a copy of the provider descriptors with the named
// provider's Endpoint replaced (empty endpoint leaves the set untouched).
func withEndpoint(models []model.Provider, providerName, endpoint string) []model.Provider {
	if endpoint == "" || providerName == "" {
		return models
	}
	out := make([]model.Provider, len(models))
	copy(out, models)
	for i := range out {
		if out[i].Name == providerName {
			out[i].Endpoint = endpoint
		}
	}
	return out
}

// envValue reads a runtime env var, trimmed. Missing and blank are the
// same thing: an empty override is not an override.
func envValue(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

// retryFromConfig maps the runtime provider retry knobs onto the llm retry
// config (nil = defaults).
func retryFromConfig(file *config.RuntimeConfig) *llm.RetryConfig {
	if file == nil {
		return nil
	}
	pc := file.Provider
	if pc.MaxRetries == 0 && pc.InitialDelay == 0 {
		return nil
	}
	return &llm.RetryConfig{
		MaxRetries:    pc.MaxRetries,
		InitialDelay:  pc.InitialDelay,
		MaxDelay:      pc.MaxDelay,
		BackoffFactor: pc.BackoffFactor,
		JitterEnabled: true,
	}
}
