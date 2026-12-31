// Package navi is the composition root (ADR 0002): the object a navi
// author constructs, appends to, and runs. It owns typed collections
// populated at build time, and it freezes them when serving begins.
//
//	n := navi.New("oncall-bot", navi.WithVersion("1.0.0"))
//	n.Skills.Add(skills.IncidentResponse)
//	n.Tools.Add(tools.TodoRead(store))
//	n.Models.Add(model.Provider{Name: "ollama", Model: "qwen3.8:27b"})
//	n.Connectors.Add(connectors.Cron())
//	n.Portals.Add(portals.TUI())
//	if err := n.Run(ctx); err != nil { log.Fatal(err) }
//
// Nothing registers through init() or a global: every component is an
// explicit value appended to a collection, so a navi's whole capability
// surface is visible in its main.go.
package navi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/internal/memory"
	"github.com/flintwillow-software/opennavi/internal/provider"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/skill"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
	"github.com/flintwillow-software/opennavi/tool/registry"
)

// ErrNoName is returned by Run for a navi declared without a name.
var ErrNoName = errors.New("navi requires a name")

// Navi is a composed navi: a name, its metadata, and its typed
// collections. Declare, then Run.
type Navi struct {
	name            string
	version         string
	personality     string
	defaultProvider string

	// Collections. Each is populated during declaration and frozen by
	// Run.
	Skills     *Collection[skill.Skill]
	Tools      *Collection[tool.Tool]
	Models     *Collection[model.Provider]
	Connectors *Collection[connector.Connector]
	Portals    *Collection[portal.Portal]
	Modes      *Collection[Mode]
	// Roles and Groups are the compiled authorization policy (ADR 0021
	// decisions 3 and 5): declared here like tools and models, compiled
	// against the derived ceiling at Run. A role is a trust policy plus a
	// permission policy; a group is the permission side of a collection whose
	// membership comes from the trust source.
	Roles  *Collection[Role]
	Groups *Collection[*Group]
	// peerList is the declared peer roster (NAVI-629, ADR 0031 decision 7;
	// ADR 0042 decisions 2-3): the navis this one knows how to reach, declared
	// at composition so the ceiling can derive send:/pub:/sub: from it. It is
	// private — peers are read through Peers() and the read-only `peer` object
	// type, not appended to by a component after declaration.
	peerList *Collection[*Peer]

	// Datastores is the compiled candidate set of persistence backends
	// (ADR 0011). The active one is selected from runtime config at
	// assembly; consumers take per-aggregate views from its handle.
	Datastores *DatastoreCollection

	// Permissions is the compiled permission ceiling (ADR 0006): what
	// this binary is capable of at all. Modes may narrow it and can
	// never widen it.
	Permissions PermissionPolicy

	// Thoughts is the thought system. It is core, not added (ADR 0003).
	Thoughts *thought.Queue

	// observation is the bounded observation fanout (NAVI-352): queue
	// lifecycle events and running-agent events merge here and reach
	// portals through portal.Deps.
	observation *portal.Broker

	// thoughtStore / queueConfig configure the thought system; the
	// defaults (memory store, off reconcile/flush) suit tests, while a
	// durable navi supplies a sqlite store and enables both. queueStore is
	// the resolved store the queue was built with, kept so assembly can
	// rebuild the queue against it for a runtime thought_queue override
	// (NAVI-605).
	thoughtStore thought.Store
	queueStore   thought.Store
	queueConfig  *thought.Config

	// datastoreFlushInterval tunes the datastore's RAM-first flush cadence
	// (WithDatastoreFlushInterval).
	datastoreFlushInterval time.Duration

	// thoughtBudget is the assembled-context budget in tokens
	// (WithThoughtBudget); <= 0 disables truncation and the deferral notice.
	thoughtBudget int
	// thoughtBudgetSet records that WithThoughtBudget was called. The zero
	// value is "unset — derive from the model's context window" (NAVI-721),
	// while an explicit zero (or negative) is "disabled"; the two must stay
	// distinct.
	thoughtBudgetSet bool

	// maxTurns caps provider round-trips per thought (WithMaxTurns); <= 0 means
	// the agent default. A running thought is told how many round trips are left
	// during its last quarter, so the cap is a handoff cue rather than a wall
	// (NAVI-662).
	maxTurns int

	// tokenizer is the declared token counter (WithTokenizer), shared by
	// memory budgets, assembly truncation, and the agent's deferral notice so
	// the three agree (ADR 0039 decision 3). Nil means the heuristic.
	tokenizer model.Tokenizer

	// stmBudget overrides the per-scope short-term memory budgets
	// (WithShortTermMemoryBudget), keyed by scope. A scope absent from the
	// map uses defaultShortTermMemoryBudget.
	stmBudget map[datastore.Scope]int

	// embedder is the declared embedding model (WithEmbedder). Nil means
	// keyword-only archive search, which is a supported configuration rather
	// than a degraded one (ADR 0040 decision 2).
	embedder model.Embedder

	// webhookAddr is the declared webhook listener address (WithWebhooks);
	// empty = the navi serves no webhook ingress. webhooks is the shared
	// router that listener serves and every connector registers its route
	// on (ADR 0029 decisions 2-3).
	webhookAddr string
	webhooks    *connector.Router

	// identityPath is where the navi's own Ed25519 keypair lives
	// (WithIdentity, ADR 0031 decision 2); empty = no identity, exactly as
	// before this existed. identity is resolved at assembly.
	identityPath string
	identity     *Identity

	// peerHostAddr is the declared peer host address (WithPeerHost, ADR 0044);
	// empty = no host, exactly as before this existed. peerHost is resolved at
	// serve (built from the identity and bound), and peerHostErr records a
	// declared host that could not be built (a host without an identity), so
	// the failure surfaces through the health path.
	peerHostAddr string
	peerHost     *peerHost
	peerHostErr  error

	// peerRelays / peerScopeList are the peer-link declarations (NAVI-412,
	// ADR 0059): the relays to register presence with and pull mail from,
	// and the scopes THIS navi publishes to. Empty = no peer protocol runs.
	peerRelays    []string
	peerScopeList []string
	// peerTopics / peerKeys are the group-addressing declarations (NAVI-761,
	// ADR 0070): the pubsub topics THIS navi joins and the group keys it holds,
	// each a reference to an environment variable. Empty = no topic channel,
	// exactly as before this existed.
	peerTopics []string
	peerKeys   []topicKeyRef
	peerLink   *peerLink
	// peerSendLive is the egress gate navi_send was built through
	// (PeerSendTool); the peer link flips it at Start/Stop.
	peerSendLive *connector.Live[*peerLink]

	// serviceName / serviceOps / serviceDecl are the navi-as-provider
	// declaration (WithService, ADR 0064 decision 2): the service this navi
	// SERVES, composed from a subset of its already-declared tools. An empty
	// serviceName serves nothing — the fail-closed default — and serviceDecl is
	// the composed declaration, resolved at Validate and assembly so the derived
	// ceiling can include its `call:<svc>.<op>` capabilities. serviceProvider is
	// the running door, resolved at serve from the peer host.
	serviceName     string
	serviceOps      []ServiceOp
	serviceDecl     *service.Declaration
	serviceProvider *serviceProvider

	// serviceRegistrationOn / serviceRegistrationRelays / serviceRegistration
	// are the navi-as-publisher declaration (WithServiceRegistration, ADR 0064
	// decision 4): the rendezvous relays this navi PUBLISHES its served service
	// to. Absent the option nothing registers — the provider stays direct-only,
	// byte-for-byte unchanged, the fail-closed default — and
	// serviceRegistration is the running door, resolved at serve. The TTL and
	// the pusher are seams a test shortens/replaces.
	serviceRegistrationOn      bool
	serviceRegistrationRelays  []string
	serviceRegistration        *serviceRegistration
	serviceRegistrationTTL     time.Duration
	serviceRegistrationRefresh time.Duration
	serviceRegistrationPusher  registrationPusher

	// shortTermMemory records the WithShortTermMemory declaration.
	shortTermMemory bool
	// longMemory is the searched long-term memory tier (ADR 0037 decision 2),
	// built at assembly alongside shortMemory when the navi declares memory.
	longMemory *memory.LongTerm
	// shortMemory is the always-loaded short-term memory tier, built at
	// assembly when declared.
	shortMemory *memory.Service

	// skillIndex is the compiled skill set (authored + generated core),
	// built at assembly; skillOrder preserves declaration order.
	skillIndex map[string]skill.Skill
	skillOrder []string

	// inflight is the steering bridge's lookup: maps a running
	// thought to its agent so RouteMessage can inject at the turn boundary.
	inflight *inFlightAgents

	// fallback is the provider fallback chain for thoughts that name no
	// provider (ADR 0009: fallback stays at the provider-config layer).
	fallback     llm.Provider
	fallbackName string

	log *slog.Logger

	// runtimeFile is the runtime config path (WithRuntimeConfig).
	runtimeFile string

	// Resolved by assemble, before serving starts.
	selection DefaultSelection
	providers *provider.Set
	// registry is the runtime tool registry built from the declared Tools
	// collection (built once, at assemble).
	registry *registry.Registry
	// transcripts is the thought/transcript view the runner persists
	// through. It is resolved from the active datastore at assembly and is
	// nil when no datastore is declared (history is then not persisted).
	transcripts datastore.Thoughts
	// Types is the exposed-object registry (ADR 0017): the navi's own
	// aggregates, exposed by default, plus any component types the author
	// registers. A portal renders whatever is exposed here.
	Types *TypeCollection
	// objects is the object.Surface over Types handed to portals: the read
	// path plus the action dispatch and live-delta paths (ADR 0017 decisions
	// 4 and 6).
	objects *objectSurface
	// objectAuth and objectWho are the declared authorization for actions
	// through the object surface (WithObjectAuthorizer). A nil authorizer
	// refuses every action — fail closed.
	objectAuth portal.Authorizer
	objectWho  principal.Ref
	// policy is the compiled authorization policy (ADR 0021 decisions 3-5,
	// 11), built at assembly from the declared roles and groups against the
	// derived ceiling. Nil before assembly.
	policy *Policy
	// policyDocs is the runtime policy-document source declared with
	// WithPolicyStore, and policyRuntime is the last-valid-document runtime
	// built over it at assembly (ADR 0060 decisions 2 and 8). When a store is
	// declared the document REPLACES the compiled roles and groups as the
	// authority for "who may do what" — the compiled ceiling still bounds it —
	// and every authorization path decides per request against the document.
	// Nil means no store was declared, and the compiled roles and groups decide
	// exactly as they always have.
	policyDocs    PolicyStore
	policyRuntime *policyRuntime
	// policyClock overrides the runtime's clock (tests). Nil is
	// time.Now. It is the SAME clock the store must be given, so a
	// test can advance one instant and see both the store's TTL and
	// the runtime's re-read agree.
	policyClock func() time.Time
	// trustSources are the declared trust sources (WithTrustSource) and trust
	// is the compiled set built from them at New (ADR 0021 decision 6). An
	// empty set means the navi cannot authenticate a network portal, which
	// refuses every connection rather than defaulting open.
	trustSources []TrustSource
	trust        *TrustSources
	// portalAuth overrides how a portal connection is authenticated
	// (WithPortalAuthenticator). Nil means the compiled trust sources decide.
	portalAuth portal.Authenticator
	// override replaces provider resolution entirely (test/embedding seam).
	override llm.Provider

	// healthRecorder receives the start-time connector-health view, and
	// health is that view (NAVI-329). Set at serve; read through Health().
	healthRecorder HealthRecorder
	// clockHealth is the backward-half clock-plausibility entry the startup
	// check produced (NAVI-414, ADR 0076), if any. Recorded at assembly and
	// folded into the health view at serve.
	clockHealth *ConnectorHealth
	// clockCheckResult is the outcome of the same check (floor + now), kept
	// so the thought object surface can derive `defer_overdue` from it (D4).
	clockCheckResult clockCheck
	// webhookLog is the webhook events log (NAVI-433): a bounded ring of the
	// deliveries the webhook router's choke point recorded, read through the
	// read-only `webhook_event` type. Lazily created, so it is never nil.
	webhookLog *WebhookEventLog
	health     []ConnectorHealth

	// Execution.
	runner   Runner
	workers  int
	dispatch *dispatch
	// planClose is the closing-check listener (ADR 0016), started with the
	// workers. Nil when WithPlanCloseCheck(false) turned it off.
	planClose      *planClose
	planCloseCheck bool

	// cleanup is the short-term memory cleanup scheduler (ADR 0039 decisions
	// 4-8), started with the workers. Nil when the navi declares no
	// short-term memory.
	cleanup *cleanup

	mu      sync.Mutex
	serving bool
	initErr error
}

// Option adjusts a navi during New. Options are applied before any
// collection is populated, so they configure defaults rather than items.
type Option func(*Navi)

// WithThoughtStore overrides where the queue persists thoughts. The
// default adapts the datastore's ordered writer (NAVI-374), so thoughts
// persist through the active backend; an explicit store bypasses that.
func WithThoughtStore(s thought.Store) Option {
	return func(n *Navi) {
		if s != nil {
			n.thoughtStore = s
		}
	}
}

// WithQueueConfig overrides the queue's scheduling configuration
// (concurrency, priority slots, foreground slots, reconcile/flush
// cadence). The default keeps reconciliation and flushing off, which is
// correct for the in-memory store; a durable navi enables both.
func WithQueueConfig(cfg thought.Config) Option {
	return func(n *Navi) { n.queueConfig = &cfg }
}

// WithDatastoreFlushInterval sets the datastore's RAM-first flush cadence
// (0 selects the default, negative is synchronous write-through). The
// pattern mirrors thought.Config's FlushInterval.
func WithDatastoreFlushInterval(d time.Duration) Option {
	return func(n *Navi) { n.datastoreFlushInterval = d }
}

// WithPlanCloseCheck controls the runtime's closing check (ADR 0016):
// when a multi-stage plan drains with no verification thought behind it,
// the navi queues one that depends on the plan's last stage. It defaults
// on; pass false for a navi that must not spend thoughts on checks (the
// guidance in core_thoughts then carries the closing step alone).
func WithPlanCloseCheck(enabled bool) Option {
	return func(n *Navi) { n.planCloseCheck = enabled }
}

// WithShortTermMemory declares that the navi keeps short-term memory: the
// always-loaded tier of user and session notes (ADR 0013), injected into
// every thought's system prompt and updated through the built-in
// memory_write tool. It requires a configured datastore — Run fails at
// assembly without one rather than silently keeping memory volatile.
func WithShortTermMemory() Option {
	return func(n *Navi) { n.shortTermMemory = true }
}

// WithThoughtBudget sets the per-thought context budget in tokens. Assembly
// truncates past it with a reported marker, and a running thought is told as
// it approaches it so it can defer (ADR 0013). Zero or negative disables
// both; an explicit budget is final and wins over everything else (NAVI-721).
//
// Unset, the budget is derived from the model the thought runs on: the
// provider's MaxContextWindow (or an explicit per-model override declared
// with model.WithContextWindow) scaled by a usable fraction, falling back to
// DefaultThoughtBudget when the window cannot be resolved.
func WithThoughtBudget(tokens int) Option {
	return func(n *Navi) {
		n.thoughtBudget = tokens
		n.thoughtBudgetSet = true
	}
}

// WithMaxTurns caps the provider round trips one thought may spend
// (NAVI-662). A turn is a model response, not a tool call: one response may
// carry several calls that run concurrently, so batching independent work buys
// turns directly. Zero or negative selects the agent's own default (32).
//
// The cap guards against a model issuing tool calls forever, and on its own it
// fails badly — the run stops mid-step with no signal that it was coming. A
// thought inside the last quarter of its budget is therefore told how many
// round trips remain and asked to finish its unit and hand off, which is the
// same vocabulary core_thoughts uses for a steer. The notice is advisory: a
// model that ignores it still hits the cap, and the resulting error names the
// tool it kept reaching for.
func WithMaxTurns(turns int) Option {
	return func(n *Navi) { n.maxTurns = turns }
}

// WithTokenizer declares the token counter the runtime uses everywhere it
// sizes context: the short-term memory budgets, assembly truncation, and the
// deferral notice (ADR 0039 decision 3). All three must agree on how full a
// thought is, which is why there is one counter rather than three estimates.
// A navi that declares none gets the heuristic fallback.
//
// The parameter is model.Tokenizer — the public contract — rather than the
// runtime's internal counter, so an out-of-repo navi can declare one
// (model/tokenizer.TiktokenTokenizer, or its own).
func WithTokenizer(tok model.Tokenizer) Option {
	return func(n *Navi) {
		if tok != nil {
			n.tokenizer = tok
		}
	}
}

// WithEmbedder declares the embedding model the archive uses for semantic
// search (ADR 0040 decision 1). The embedder is a contract the navi author
// supplies — model.Embedder, implemented by model/ollama for a local Ollama —
// because the alternative (the runtime picking one) would make the archive's
// search quality a property of the deployment rather than a declared choice.
//
// A navi that declares no embedder still has an archive: search is by keyword,
// which is what NAVI-578 shipped and is a supported configuration rather than a
// degraded one (ADR 0040 decision 2). Declaring one adds semantic recall on top.
func WithEmbedder(e model.Embedder) Option {
	return func(n *Navi) {
		if e != nil {
			n.embedder = e
		}
	}
}

// WithShortTermMemoryBudget sets the token budget for one short-term memory
// scope (ADR 0039 decision 2). Budgets are per-scope so a burst of working
// state cannot consume the room reserved for notes about the human. A scope
// with no declared budget uses DefaultShortTermMemoryBudget. A write that
// would push a scope over its budget is refused; removals and long-term
// transitions are never gated (decision 1).
func WithShortTermMemoryBudget(scope datastore.Scope, tokens int) Option {
	return func(n *Navi) {
		if tokens <= 0 {
			return
		}
		if n.stmBudget == nil {
			n.stmBudget = map[datastore.Scope]int{}
		}
		n.stmBudget[scope] = tokens
	}
}

// WithProviderFallback declares a fallback provider for thoughts that name
// no provider (ADR 0009). The runtime config file's provider.fallback is
// used when this option is absent; an unknown fallback fails assembly.
func WithProviderFallback(providerName string) Option {
	return func(n *Navi) {
		if providerName != "" {
			n.fallbackName = providerName
		}
	}
}

// WithTrustSource declares where identity comes from (ADR 0021 decision 6):
// principals inline in the navi definition, an OIDC identity provider, or a
// keyed trust store. It is repeatable, and sources resolve in declaration
// order, so a compiled inline principal survives an unreachable identity
// provider (the accepted break-glass). Declaring none leaves the navi with no
// way to authenticate a network portal — every connection is then refused
// rather than defaulted open.
func WithTrustSource(source TrustSource) Option {
	return func(n *Navi) { n.trustSources = append(n.trustSources, source) }
}

// Trust returns the compiled trust-source set, or nil before New's assembly
// ran. Portals never see it: the navi resolves trust for them (ADR 0022
// decision 8).
func (n *Navi) Trust() *TrustSources { return n.trust }

// WithPolicyStore declares where the runtime policy DOCUMENT comes from
// (ADR 0060 decisions 2 and 6): a policy store whose contents are read and
// compiled at runtime, the same source shape as WithTrustSource. Declaring
// one makes the document the AUTHORITY for "who may do what" — the compiled
// roles and groups stop deciding and the document does — while the compiled
// ceiling still bounds every decision (decision 5).
//
// A navi that declares NO policy store is unchanged: its compiled roles and
// groups decide exactly as they always have. That is the reading of decision
// 2's "a navi that declares no policy store has an empty policy" that does
// not silently disable every running navi the moment the SDK lands: the
// sentence describes the DOCUMENT's semantics (a document grants nothing
// until it grants something), not a retrofit of the compiled path.
//
// A store that IS declared but has never loaded, an empty document, and a
// reload that fails validation all mean ZERO TRUST: the principal holds
// nothing until a statement grants it. Fail closed, never allow-all.
//
// Passing nil declares no store (indistinguishable from not calling this),
// so it is the compiled path. Trust and policy mutation is never a tool
// (ADR 0060 decision 6): this declares a READER.
func WithPolicyStore(source PolicyStore) Option {
	return func(n *Navi) { n.policyDocs = source }
}

// WithPortalAuthenticator overrides how the navi authenticates a portal
// connection (ADR 0022 decision 8). The default resolves the credential a
// portal presents through the compiled trust sources (WithTrustSource). A
// DEVELOPMENT navi may override it with portal.AllowAllAuthenticator so a
// local run needs no key material; a shipped navi should not — it would
// authenticate nobody.
func WithPortalAuthenticator(a portal.Authenticator) Option {
	return func(n *Navi) { n.portalAuth = a }
}

// WithObjectAuthorizer declares an explicit authorizer for the typed object
// surface, overriding the compiled policy (ADR 0017 decision 4). who is the
// principal the in-process surface acts as — a validated principal reference,
// not a free string; absent, the surface acts as the navi's own service
// principal, which holds the compiled ceiling by construction. This is the
// dev/test override (portal.AllowAll for a trusted console); a shipped navi
// should leave it unset so reads and actions go through the compiled policy.
// A network binding re-scopes the surface to the connection's verified actor
// before every read and action (ADR 0022 decision 1).
func WithObjectAuthorizer(auth portal.Authorizer, who principal.Ref) Option {
	return func(n *Navi) {
		n.objectAuth = auth
		n.objectWho = who
	}
}

// WithVersion sets the navi's version string.
func WithVersion(v string) Option { return func(n *Navi) { n.version = v } }

// WithPersonality sets the personality/system-prompt seed.
func WithPersonality(p string) Option { return func(n *Navi) { n.personality = p } }

// WithLogger sets the shared structured logger handed to connectors and
// portals through Deps. Defaults to slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(n *Navi) {
		if l != nil {
			n.log = l
		}
	}
}

// WithPermissions sets the compiled permission ceiling.
func WithPermissions(p PermissionPolicy) Option {
	return func(n *Navi) { n.Permissions = p }
}

// WithDefaultModel marks which declared provider is the default
// (ADR 0009: the navi declares a set, one is default). Run validates
// that the name refers to a declared provider.
func WithDefaultModel(providerName string) Option {
	return func(n *Navi) { n.defaultProvider = providerName }
}

// New builds a navi. It does not validate: declaration is expected to
// follow, and Run is where the whole thing is checked. New is
// deliberately infallible so the authoring path reads as plain
// construction; anything that cannot be built is reported by Run.
func New(name string, opts ...Option) *Navi {
	n := &Navi{
		name: name,
		log:  slog.Default(),
		Skills: newCollection("skill",
			func(s skill.Skill) string { return s.Name }, validateSkill),
		Tools: newCollection("tool",
			func(t tool.Tool) string { return t.Def.Name }, validateTool),
		Models: newCollection("model",
			func(p model.Provider) string { return p.Name }, validateProvider),
		Connectors: newCollection[connector.Connector](
			"connector", nil, validateConnector),
		Portals: newCollection[portal.Portal](
			"portal", nil, validatePortal),
		Modes: newCollection("mode",
			func(m Mode) string { return m.Name }, validateMode),
		Roles: newCollection("role",
			func(r Role) string { return r.Name }, validateRole),
		Groups: newCollection("group",
			func(g *Group) string { return g.Ref().String() }, validateGroup),
		peerList: newCollection("peer",
			func(p *Peer) string { return p.Ref().String() }, validatePeer),
		Datastores: newDatastoreCollection(),
		// The assembled-context budget is derived from the model's context
		// window at assembly (NAVI-721); WithThoughtBudget overrides or
		// disables it. The fallback is installed here so a navi that never
		// assembles still reports DefaultThoughtBudget, not 0 ("disabled").
		thoughtBudget: DefaultThoughtBudget,
		// A plan closes with a verification thought unless the author turns
		// it off (ADR 0016; WithPlanCloseCheck).
		planCloseCheck: true,
	}
	for _, o := range opts {
		if o != nil {
			o(n)
		}
	}

	// The thought system is constructed here, not added.
	//
	// FlushInterval defaults to the async dirty-set flusher (0 → 250ms):
	// the default store is the datastore's ordered writer, so mutations
	// must not write through synchronously under q.mu — a slow backend
	// would then block a lifecycle transition. Reconcile stays off unless
	// configured (the reference navi enables it), because a navi with no
	// external writers needs no adoption loop.
	cfg := thought.Config{
		MaxConcurrent:     2,
		ReconcileInterval: -1,
		FlushInterval:     0,
		SlotExhaustion:    thought.PolicyQueue,
	}
	if n.queueConfig != nil {
		cfg = *n.queueConfig
	}
	queueStore := n.thoughtStore
	if queueStore == nil {
		// Default: persist through the datastore's ordered writer (NAVI-374).
		// Before assembly binds a backend the adapter keeps thoughts in
		// memory; assembly re-runs recovery once the datastore resolves.
		queueStore = newDatastoreThoughtStore(n.Datastores.handle)
	}
	// Remember the store so assembly can rebuild the queue against it when
	// the runtime config file names a thought_queue block (NAVI-605).
	n.queueStore = queueStore
	q, err := thought.NewQueue(cfg, queueStore)
	if err != nil {
		n.initErr = fmt.Errorf("navi: thought queue: %w", err)
	} else {
		n.Thoughts = q
		// Context assembly is part of the navi's core thought system (ADR
		// 0013 decision 2): the navi installs its assembler on its own
		// queue, so every enqueue path assembles once, at the door.
		n.Thoughts.SetAssembler(n.assembleThought)
	}

	// Execution defaults. The runner is built after options so it logs
	// through the logger the author chose.
	if n.workers == 0 {
		n.workers = 2
	}
	n.dispatch = newDispatch()
	if n.runner == nil {
		n.runner = &AgentRunner{navi: n, log: n.log}
	}
	// The steering bridge: a running thought's RouteMessage is
	// injected into its agent at the turn boundary. The runner registers
	// each agent on run start.
	n.inflight = newInFlightAgents()
	if n.Thoughts != nil {
		n.Thoughts.SetSteeringRouter(n.inflight.steer)
		// The active-cancel/stop bridge (ADR 0050 decision 10): the queue
		// validates the running state and this aborts the in-flight agent.
		n.Thoughts.SetTurnStopper(n.inflight.abort)
		n.watchForWork()
	}
	// The observation fanout merges queue lifecycle and running-agent
	// events; portals subscribe to it through portal.Deps (NAVI-352).
	n.observation = portal.NewBroker()
	if n.Thoughts != nil {
		n.Thoughts.OnEvent(func(ev thought.Event) {
			n.observation.Publish(portal.QueueEvent(ev))
		})
	}
	// The closing check (ADR 0016) listens for completions and graph changes
	// (ADR 0051 decision 9) and sweeps on its own goroutine — never here:
	// the queue emits some events under its own lock, so a listener that
	// enqueued synchronously would deadlock.
	if n.Thoughts != nil && n.planCloseCheck {
		n.planClose = newPlanClose(n)
		n.Thoughts.OnEvent(func(ev thought.Event) {
			switch ev.Kind {
			case thought.EventCompleted:
				n.planClose.signal(ev.ThoughtID)
			case thought.EventGraphChanged:
				n.planClose.signalGraphChange()
			}
		})
	}
	// The memory cleanup scheduler (ADR 0039 decisions 4-8) listens for
	// completions (the plan-closed trigger) and is woken by the memory
	// service when a scope is over budget (the over-budget trigger). It
	// sweeps on its own goroutine for the same reason planClose does. It is
	// built by assembleMemory — AFTER New — so the listener is registered
	// whenever the navi declares short-term memory and reads n.cleanup at
	// event time.
	if n.Thoughts != nil && n.shortTermMemory {
		n.Thoughts.OnEvent(func(ev thought.Event) {
			if ev.Kind == thought.EventCompleted && n.cleanup != nil {
				n.cleanup.signalCompleted(ev.ThoughtID)
			}
		})
	}
	// The typed-object surface (ADR 0017): the navi's own aggregates are
	// exposed by default, so a portal renders them without the author
	// declaring anything. A component's type is registered by the navi that
	// wires it, with the provider reading the view the component was bound to.
	n.Types = newTypeCollection()
	for _, reg := range n.builtinTypes() {
		if err := n.Types.Add(reg); err != nil {
			n.initErr = fmt.Errorf("navi: object types: %w", err)
			break
		}
	}
	// The object surface serves the registered types: reads are projected
	// against the descriptor and authorized as the acting principal, actions
	// are authorized and dispatched, and the live path translates the
	// observation fanout into deltas (ADR 0017; ADR 0022 decision 1). The
	// in-process surface acts as the console (the declared principal, else the
	// navi's service principal); a network binding re-scopes it per
	// connection.
	n.objects = newObjectSurface(n.Types, n.objectGate(), n.objectActor())

	// Trust sources are compiled declarations (ADR 0021 decision 6): the set is
	// built here and its contents resolved at runtime. A nil declaration is a
	// configuration error, reported by Run like every other assembly failure.
	trust, err := NewTrustSources(n.trustSources...)
	if err != nil {
		n.initErr = fmt.Errorf("navi: trust sources: %w", err)
	} else {
		n.trust = trust
	}
	if n.Thoughts != nil {
		n.Thoughts.OnEvent(func(ev thought.Event) { n.objects.observeQueue(ev) })
	}
	return n
}

// Name returns the navi's name.
func (n *Navi) Name() string { return n.name }

// Version returns the navi's version string.
func (n *Navi) Version() string { return n.version }

// Personality returns the navi's personality seed.
func (n *Navi) Personality() string { return n.personality }

// Register implements model.Registry. It fails once the navi is serving:
// the collection is frozen, and a component registering a provider at
// runtime would be widening the compiled surface (ADR 0006).
func (n *Navi) Register(p model.Provider) error {
	return n.Models.Add(p)
}

// Find implements model.Registry: components resolve providers by name
// through the navi, without importing it (ADR 0004 rule 1). The returned
// descriptor is a copy, so a caller cannot mutate the frozen collection.
func (n *Navi) Find(name string) (*model.Provider, bool) {
	p, ok := n.Models.Get(name)
	if !ok {
		return nil, false
	}
	return &p, true
}

// Run validates the navi, freezes its collections, assembles it, and
// serves until ctx is cancelled. It returns when every started
// component has stopped, or with the first error that prevented or
// interrupted serving.
func (n *Navi) Run(ctx context.Context) error {
	if err := n.validate(); err != nil {
		return err
	}
	if err := n.assemble(); err != nil {
		return err
	}
	n.freeze()
	return n.serve(ctx)
}

// Validate is the cross-cutting check Run performs: duplicate names that
// slipped past Add, mode references to unknown tools, portal address
// conflicts, mode/ceiling permission consistency, and the default-model
// declaration. It is exported for authors who want to check a navi
// without running it.
//
// It also compiles the policy (ADR 0033), so a validated navi has a usable
// Policy: `n.Validate()` then `n.Policy().Decide(...)` is the composition-time
// authorization check, and it covers the derived ceiling, the role and group
// layers, and any conditions on the grants. A compile failure is fatal here
// exactly as it is at Run, so an author who validates cannot ship a policy the
// run would reject.
func (n *Navi) Validate() error { return n.validate() }

func (n *Navi) validate() error {
	if strings.TrimSpace(n.name) == "" {
		return ErrNoName
	}
	if n.initErr != nil {
		return n.initErr
	}
	if n.Thoughts == nil {
		return fmt.Errorf("navi: thought system missing")
	}

	// Shape re-validation: an Add error the author ignored must not slip
	// a malformed component into a serving navi.
	for _, c := range []interface{ revalidate() error }{
		n.Skills, n.Tools, n.Models, n.Connectors, n.Portals, n.Modes, n.Datastores, n.Roles, n.Groups,
		n.peerList,
	} {
		if err := c.revalidate(); err != nil {
			return err
		}
	}
	// Duplicate names, likewise: Add catches them eagerly, this catches
	// them whether or not Add's error was read.
	for _, d := range []interface{ duplicates() (string, bool) }{
		n.Skills, n.Tools, n.Models, n.Modes, n.Datastores, n.Roles, n.Groups, n.peerList,
	} {
		if name, dup := d.duplicates(); dup {
			return fmt.Errorf("%w: %q", ErrDuplicate, name)
		}
	}

	if err := n.validateModes(); err != nil {
		return err
	}
	if err := n.validatePorts(); err != nil {
		return err
	}
	if err := n.validateDefaultModel(); err != nil {
		return err
	}
	// The declared registration, when there is one (ADR 0064 decision 4): it
	// must name a relay, have a service to register, and declare a scope. A
	// no-op when nothing is declared, so a direct-only navi is unchanged.
	if err := n.validateServiceRegistration(); err != nil {
		return err
	}
	// The group-addressing declarations (NAVI-761, ADR 0070): a declared topic
	// must fall under a declared scope and carry a group key, and a declared key
	// must name a declared topic. Fail-closed in both directions, so a topic
	// never becomes a plaintext channel by omission.
	if err := n.validateTopics(); err != nil {
		return err
	}
	// Compile the policy last, after every declaration has been checked
	// (ADR 0033): a validated navi has a usable Policy, so an out-of-repo navi
	// can evaluate a real decision without serving. Run compiles again at
	// assembly; the step is idempotent, so the second call is harmless.
	return n.compilePolicy()
}

// validateModes checks every mode against the declared tools, the
// declared models, and the compiled ceiling.
func (n *Navi) validateModes() error {
	for _, m := range n.Modes.All() {
		for _, name := range m.Tools {
			if _, ok := n.Tools.Get(name); !ok {
				return fmt.Errorf("%w: mode %q activates unknown tool %q",
					ErrInvalid, m.Name, name)
			}
		}
		if m.Model != "" && n.Models.Len() > 0 {
			if !n.hasModel(m.Model) {
				return fmt.Errorf("%w: mode %q selects unknown model %q",
					ErrInvalid, m.Name, m.Model)
			}
		}
		if err := m.Permissions.Exceeds(n.Permissions); err != nil {
			return fmt.Errorf("%w: mode %q: %v", ErrInvalid, m.Name, err)
		}
	}
	return nil
}

// validatePorts rejects two portals claiming the same listen address.
// Only portals implementing portal.Addressed participate; a portal that
// serves no address is simply not part of the check.
func (n *Navi) validatePorts() error {
	seen := map[string]string{}
	for _, p := range n.Portals.All() {
		ap, ok := p.(portal.Addressed)
		if !ok {
			continue
		}
		addr := strings.TrimSpace(ap.Addr())
		if addr == "" {
			continue
		}
		if other, dup := seen[addr]; dup {
			return fmt.Errorf("%w: portals %s and %s both bind %s",
				ErrInvalid, other, describe(p), addr)
		}
		seen[addr] = describe(p)
	}
	return nil
}

// validateDefaultModel enforces ADR 0009 at build time: a declared set
// has exactly one designated default, so the binary is self-describing.
// Runtime layers may later *override* which provider is used (env >
// config, see resolveDefault) — but the compiled artifact must always
// say what it does by default.
func (n *Navi) validateDefaultModel() error {
	if n.Models.Len() == 0 {
		if n.defaultProvider != "" {
			return fmt.Errorf("%w: default model %q declared but no models are declared",
				ErrInvalid, n.defaultProvider)
		}
		return nil
	}

	marked := 0
	for _, p := range n.Models.All() {
		if p.Default {
			marked++
		}
	}
	if marked > 1 {
		return fmt.Errorf("%w: %d providers marked default; exactly one is allowed",
			ErrInvalid, marked)
	}

	// An explicit WithDefaultModel is the more specific statement, but
	// disagreeing with a descriptor marker is an ambiguity, not a
	// precedence puzzle — refuse to guess.
	if n.defaultProvider != "" {
		if !n.hasModel(n.defaultProvider) {
			return fmt.Errorf("%w: default model %q is not a declared provider",
				ErrInvalid, n.defaultProvider)
		}
		for _, p := range n.Models.All() {
			if p.Default && !strings.EqualFold(p.Name, n.defaultProvider) {
				return fmt.Errorf(
					"%w: WithDefaultModel(%q) conflicts with the provider marked default (%q); declare one",
					ErrInvalid, n.defaultProvider, p.Name)
			}
		}
		return nil
	}

	if marked == 0 {
		return fmt.Errorf(
			"%w: %d models declared but none marked default (use model.Default() or WithDefaultModel)",
			ErrInvalid, n.Models.Len())
	}
	return nil
}

// hasModel reports whether any declared provider serves the model name.
func (n *Navi) hasModel(name string) bool {
	for _, p := range n.Models.All() {
		if p.Name == name || p.Model == name {
			return true
		}
	}
	return false
}

// freeze makes every collection read-only for the life of the navi.
func (n *Navi) freeze() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.serving = true
	n.Skills.freeze()
	n.Tools.freeze()
	n.Models.freeze()
	n.Connectors.freeze()
	n.Portals.freeze()
	n.Modes.freeze()
	n.Datastores.freeze()
}

// Serving reports whether Run has started.
func (n *Navi) Serving() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.serving
}

// serve starts every connector and portal with the Deps they need, waits
// for ctx cancellation, then stops them in reverse order. A component
// that fails to start aborts the run and everything already started is
// stopped — a half-serving navi is not a state worth having.
func (n *Navi) serve(ctx context.Context) error {
	// The navi resolves trust for its portals (ADR 0022 decision 8): the
	// authenticator is the seam — the compiled trust sources, unless an author
	// overrode them. A portal that serves a transport presents a credential
	// and acts on the answer. The in-process console does not come through
	// this seam at all: it drives the thought system directly and is trusted
	// by construction, because it is the terminal the operator is sitting at
	// (ADR 0021 decision 9). That is a statement about its INPUT CHANNEL, not
	// about being in-process — a portal whose input is a room microphone is
	// not the console and must authenticate like any other.
	auth := n.portalAuth
	if auth == nil {
		auth = NewPortalAuthenticator(n.trust)
	}
	// The webhook router is the navi's, not a connector's (ADR 0029 decision
	// 2): every connector registering a route receives THIS router, so one
	// listener serves them all and the routes cannot drift apart.
	cdeps := connector.Deps{
		ThoughtSystem: n.Thoughts,
		Model:         n,
		Log:           n.log,
		Webhooks:      n.webhooks,
		// WebhookEvents is the persisted webhook events log's sink (NAVI-433,
		// ADR 0029 decision 3): the connector records each delivery's metadata
		// and outcome here; the navi keeps it in a bounded ring behind the
		// read-only `webhook_event` type.
		WebhookEvents: n.recordWebhookDelivery,
		// Identity is the navi's resolution seam (ADR 0068 decision 3): a
		// connector hands up the EVIDENCE it observed and the navi answers from
		// its own trust directory, so a connector never holds the link table and
		// cannot become a second policy engine. It is nil when no declared
		// source can answer a link, which is what keeps CheckRequireKnownAuthor's
		// composition-time refusal honest (ADR 0068 decision 4).
		Identity: n.connectorIdentityResolver(),
	}
	pdeps := portal.Deps{
		ThoughtSystem: n.Thoughts,
		Model:         n,
		Log:           n.log,
		Observation:   n.observation,
		Authenticator: auth,
		// The navi names itself; a portal shows it rather than guessing.
		Name: n.name,
	}
	if n.objects != nil {
		pdeps.Objects = n.objects
	}

	var started []func()
	stopAll := func() {
		for i := len(started) - 1; i >= 0; i-- {
			started[i]()
		}
	}
	// health accumulates each door's start-time state for the health view
	// (NAVI-329). A failed Start is recorded and the run continues.
	var health []ConnectorHealth

	// The peer host (NAVI-629 piece 3, ADR 0044) starts BEFORE the connectors,
	// like the webhook listener: it is a door the navi owns, not a component
	// the author adds, so it is built and started here and stopped with
	// everything else. A declared host that cannot be built (no identity) is a
	// start-time failure recorded in the health view, not a silent no-op.
	if ph, err := n.peerHostFor(); err != nil {
		n.log.Error("peer host not started; continuing", "err", err)
		n.peerHostErr = err
		health = append(health, ConnectorHealth{Name: "peers", State: ConnectorFailed,
			Addr: strings.TrimSpace(n.peerHostAddr), Reason: err.Error()})
	} else if ph != nil {
		name, addr := describeHealth(ph)
		if err := ph.Start(ctx, cdeps); err != nil {
			n.log.Error("peer host start failed; continuing", "host", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
		} else {
			n.setPeerHost(ph)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: ph.PeerID()})
			started = append(started, func() {
				if err := ph.Stop(); err != nil {
					n.log.Error("peer host stop", "host", name, "err", err)
				}
			})
		}
	}

	// The service provider (NAVI-563 U6, ADR 0064) starts AFTER the peer host:
	// it registers the service protocol's stream handler on the host the navi
	// owns, so a peer can call the navi's declared capabilities. It runs only
	// when the navi declared a service (WithService); a declaration without a
	// host or a trust source is a start-time failure recorded in the health
	// view, because there is nothing to speak the protocol on and no pinned key
	// to verify a caller against.
	if sp, err := n.serviceProviderFor(); err != nil {
		n.log.Error("service provider not started; continuing", "err", err)
		health = append(health, ConnectorHealth{Name: "service", State: ConnectorFailed,
			Reason: err.Error()})
	} else if sp != nil {
		name, addr := describeHealth(sp)
		if err := sp.Start(ctx, cdeps); err != nil {
			n.log.Error("service provider start failed; continuing", "service", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
		} else {
			n.setServiceProvider(sp)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: addr})
			started = append(started, func() {
				if err := sp.Stop(); err != nil {
					n.log.Error("service provider stop", "service", name, "err", err)
				}
			})
		}
	}

	// The service registration (NAVI-945, ADR 0064 decision 4) starts AFTER
	// the service provider: it publishes the composed declaration as a signed
	// rendezvous record to each DECLARED relay, so a consumer that pins this
	// navi's key can find it. It runs only when the navi declared a
	// registration (WithServiceRegistration); a declaration without a service,
	// a scope, a host, an identity, or a relay is a start-time failure recorded
	// in the health view, because there is nothing to register, no one to list
	// it to, or no key to sign with.
	if reg, err := n.serviceRegistrationFor(); err != nil {
		n.log.Error("service registration not started; continuing", "err", err)
		health = append(health, ConnectorHealth{Name: "service-registration", State: ConnectorFailed,
			Reason: err.Error()})
	} else if reg != nil {
		name, addr := describeHealth(reg)
		if err := reg.Start(ctx, cdeps); err != nil {
			n.log.Error("service registration start failed; continuing", "registration", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
		} else {
			n.setServiceRegistration(reg)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: addr})
			started = append(started, func() {
				if err := reg.Stop(); err != nil {
					n.log.Error("service registration stop", "registration", name, "err", err)
				}
			})
		}
	}

	// The peer link (NAVI-412, ADR 0059) starts AFTER the peer host: it is
	// the protocol half of the same peer transport, speaking on the host's
	// connections. It runs when the navi declared relays or a roster; a
	// declaration without a host is recorded as a start failure (there is
	// nothing to speak the protocol on).
	if link, err := n.peerLinkFor(); err != nil {
		n.log.Error("peer link not started; continuing", "err", err)
		health = append(health, ConnectorHealth{Name: "peer-link", State: ConnectorFailed,
			Reason: err.Error()})
	} else if link != nil {
		if err := link.Start(ctx, cdeps); err != nil {
			n.log.Error("peer link start failed; continuing", "err", err)
			health = append(health, ConnectorHealth{Name: "peer-link", State: ConnectorFailed,
				Reason: err.Error()})
		} else {
			n.setPeerLink(link)
			health = append(health, ConnectorHealth{Name: "peer-link", State: ConnectorOK,
				Addr: fmt.Sprintf("%d relays, %d peers", len(n.peerRelays), n.peerList.Len())})
			started = append(started, func() {
				if err := link.Stop(); err != nil {
					n.log.Error("peer link stop", "err", err)
				}
			})
		}
	}

	// The webhook listener starts BEFORE the connectors, so a connector that
	// registers its route during Start registers on a bound listener rather
	// than a router nothing is serving yet (ADR 0029 decision 2). It is not in
	// n.Connectors — the author does not declare it — so it is started here
	// and stopped with everything else.
	if ln := n.webhookListenerFor(); ln != nil {
		name, addr := describeHealth(ln)
		if err := ln.Start(ctx, cdeps); err != nil {
			n.log.Error("webhook listener start failed; continuing", "listener", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
			// No listener means no reachable webhook route: hand connectors a
			// nil router so a webhook binding fails Start naming the reason
			// rather than registering on a dead router.
			cdeps.Webhooks = nil
		} else {
			health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: addr})
			ln := ln
			started = append(started, func() {
				if err := ln.Stop(); err != nil {
					n.log.Error("webhook listener stop", "listener", name, "err", err)
				}
			})
		}
	}

	for _, c := range n.Connectors.All() {
		name, addr := describeHealth(c)
		if err := c.Start(ctx, cdeps); err != nil {
			// Non-fatal by design (NAVI-329): connectors are auxiliary in a
			// one-assembly navi, so a door that cannot open must not take the
			// run down. Record the degradation for the health view and carry
			// on; Stop is not called for a component whose Start failed.
			n.log.Error("connector start failed; continuing", "connector", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
			continue
		}
		if reason := selfReportedReason(c); reason != "" {
			// Start succeeded but the component reports itself degraded (ADR 0054
			// decision 7; ADR 0020 decision 7): the connector is running, and its
			// health view names why the capability is not fully available. It is
			// still started and still stops on shutdown.
			n.log.Warn("connector reports degraded; continuing", "connector", name, "reason", reason)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: reason})
		} else {
			health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: addr})
		}
		c := c
		started = append(started, func() {
			if err := c.Stop(); err != nil {
				n.log.Error("connector stop", "connector", describe(c), "err", err)
			}
		})
	}
	for _, p := range n.Portals.All() {
		name, addr := describeHealth(p)
		if err := p.Start(ctx, pdeps); err != nil {
			n.log.Error("portal start failed; continuing", "portal", name, "err", err)
			health = append(health, ConnectorHealth{Name: name, State: ConnectorFailed, Addr: addr, Reason: err.Error()})
			continue
		}
		health = append(health, ConnectorHealth{Name: name, State: ConnectorOK, Addr: addr})
		p := p
		started = append(started, func() {
			if err := p.Stop(); err != nil {
				n.log.Error("portal stop", "portal", describe(p), "err", err)
			}
		})
	}

	// The clock-plausibility check's entry (NAVI-414, ADR 0076) is folded in
	// first: it is a startup diagnostic, not a door, and it must be visible
	// in the health view the recorder persists.
	if n.clockHealth != nil {
		health = append([]ConnectorHealth{*n.clockHealth}, health...)
	}

	// Record the start-time connector health before blocking (NAVI-329).
	n.mu.Lock()
	n.health = append([]ConnectorHealth(nil), health...)
	n.mu.Unlock()
	if n.healthRecorder != nil {
		n.healthRecorder(append([]ConnectorHealth(nil), health...))
	}

	// Background persistence loops (memory-first flusher + external-writer
	// reconcile). Both are no-ops when their interval is disabled; a
	// durable navi sets intervals and needs them to persist at all.
	stopReconcile := n.Thoughts.StartReconcile()
	stopFlusher := n.Thoughts.StartFlusher()
	// The datastore's ordered writer (no-op when no datastore is bound or
	// it is in synchronous mode).
	stopWriter := n.Datastores.StartWriter()

	workers := n.startWorkers(ctx)

	// The closing-check listener (ADR 0016) batches completed thoughts and
	// queues a verification for any drained plan that lacks one.
	var planCloseDone chan struct{}
	if n.planClose != nil {
		planCloseDone = make(chan struct{})
		go func() {
			defer close(planCloseDone)
			n.planClose.run(ctx)
		}()
	}

	// The memory cleanup scheduler (ADR 0039 decisions 4-8): the over-budget
	// trigger is already registered with the memory service; this is its
	// plan-closed trigger and its sweep loop.
	var cleanupDone chan struct{}
	if n.cleanup != nil {
		cleanupDone = make(chan struct{})
		go func() {
			defer close(cleanupDone)
			n.cleanup.run(ctx)
		}()
	}

	<-ctx.Done()

	// Stop the doors first, then let in-flight executions finish: a
	// worker whose runner returns on cancellation parks its thought
	// rather than failing it.
	stopAll()
	workers.Wait()
	if planCloseDone != nil {
		<-planCloseDone
	}
	if cleanupDone != nil {
		<-cleanupDone
	}

	// Final drain after the pool stops: the flushers persist whatever the
	// run left dirty (the park checkpoints are already synchronous).
	stopReconcile()
	stopFlusher()
	stopWriter()
	return nil
}

// --- shape validators (eager, at Add; re-applied at Run) ---------------

func validateSkill(s skill.Skill) error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("%w: skill requires a name", ErrInvalid)
	}
	if strings.HasPrefix(s.Name, "core_") {
		return fmt.Errorf("%w: skill %q uses the reserved core_ namespace (SDK core skills)", ErrInvalid, s.Name)
	}
	return nil
}

func validateTool(t tool.Tool) error {
	switch {
	case strings.TrimSpace(t.Def.Name) == "":
		return fmt.Errorf("%w: tool requires a name", ErrInvalid)
	case strings.TrimSpace(t.Def.Description) == "":
		return fmt.Errorf("%w: tool %q requires a description", ErrInvalid, t.Def.Name)
	case t.Def.Access == tool.AccessAny:
		return fmt.Errorf("%w: tool %q must declare an access level", ErrInvalid, t.Def.Name)
	case t.Def.Mode == tool.ModeAny:
		return fmt.Errorf("%w: tool %q must declare an execution mode", ErrInvalid, t.Def.Name)
	case t.Def.SourceInfo.Origin == tool.OriginAny:
		return fmt.Errorf("%w: tool %q must declare its provenance", ErrInvalid, t.Def.Name)
	case len(t.Def.InputSchema.Raw()) == 0:
		return fmt.Errorf("%w: tool %q requires an input schema", ErrInvalid, t.Def.Name)
	case t.Handler == nil:
		return fmt.Errorf("%w: tool %q requires a handler", ErrInvalid, t.Def.Name)
	}
	if _, err := tool.ParseSchema(t.Def.InputSchema.Raw()); err != nil {
		return fmt.Errorf("%w: tool %q: %v", ErrInvalid, t.Def.Name, err)
	}
	return nil
}

func validateProvider(p model.Provider) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("%w: provider requires a name", ErrInvalid)
	}
	// Per-model request options (ADR 0034) must name a model this provider
	// serves, and only a provider that understands them may carry them. A
	// typo in a model id would otherwise route nothing, silently — the
	// failure mode ADR 0034 exists to prevent.
	for modelName := range p.Options {
		if strings.TrimSpace(modelName) == "" {
			return fmt.Errorf("%w: provider %q: request options require a model id",
				ErrInvalid, p.Name)
		}
		if !providerServesModel(p, modelName) {
			return fmt.Errorf("%w: provider %q: request options name model %q, which it does not serve",
				ErrInvalid, p.Name, modelName)
		}
		if !supportsModelOptions(p.Name) {
			return fmt.Errorf("%w: provider %q: does not support per-model request options (model %q)",
				ErrInvalid, p.Name, modelName)
		}
	}
	// Declared context windows (NAVI-721) are keyed by model id the same way:
	// a window for a model the provider does not serve is a typo that would
	// silently never apply.
	for modelName, window := range p.ContextWindows {
		if strings.TrimSpace(modelName) == "" {
			return fmt.Errorf("%w: provider %q: context window override requires a model id",
				ErrInvalid, p.Name)
		}
		if window <= 0 {
			return fmt.Errorf("%w: provider %q: context window override for model %q must be positive",
				ErrInvalid, p.Name, modelName)
		}
		if !providerServesModel(p, modelName) {
			return fmt.Errorf("%w: provider %q: context window override names model %q, which it does not serve",
				ErrInvalid, p.Name, modelName)
		}
	}
	return nil
}

// providerServesModel reports whether the descriptor serves a model id. A
// provider serves its declared default model, and any model named by its
// own options (the latter is how a provider declaring several models
// declares them).
func providerServesModel(p model.Provider, modelName string) bool {
	return modelName == p.Model
}

// supportsModelOptions reports whether a provider understands per-model
// request options (ADR 0034 decision 7). OpenRouter is the one that does;
// another provider carrying them is a declaration error rather than a value
// dropped at request time.
func supportsModelOptions(name string) bool {
	return strings.EqualFold(name, "openrouter")
}

func validateConnector(c connector.Connector) error {
	if c == nil {
		return fmt.Errorf("%w: nil connector", ErrInvalid)
	}
	return nil
}

func validatePortal(p portal.Portal) error {
	if p == nil {
		return fmt.Errorf("%w: nil portal", ErrInvalid)
	}
	return nil
}

func validateMode(m Mode) error {
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("%w: mode requires a name", ErrInvalid)
	}
	return nil
}
