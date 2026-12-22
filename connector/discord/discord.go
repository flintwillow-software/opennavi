// Package discord is the Discord connector: outbound egress tools over the
// Discord REST API (v10), the Ed25519 interactions webhook, the gateway loop,
// and the conversation wiring of ADR 0054 decisions 4 and 6 — a Discord thread
// maps to one conversation thought, later messages are delivered to it, and
// /end closes it through the queue's own CloseAwaiting. ConnectorHealth
// (decision 7) is the one clause still open, and it alone keeps NAVI-560 open.
//
// It is an ordinary connector, not a new binding: its tools are egress tools
// registered through connector.SendTool on the shared connector.Live handle
// (ADR 0010, ADR 0020 decision 5), their names are namespaced `discord_*` so
// the catalog can attribute them to this connector, and the credential is a
// REFERENCE into the environment rather than a token value (ADR 0008), so a
// checked-in config never carries a bot token. ADR 0054 records why the
// outbound websocket binding of ADR 0030 is withdrawn in favour of this shape.
//
// There is deliberately no retry loop anywhere in this package: a POST to
// /channels/{channel}/messages that times out may already have been accepted
// by Discord, and retrying it would double-post into a channel a human is
// reading. A failure is reported to the model, which can choose what to do.
package discord

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/tool"
)

// DefaultBaseURL is the Discord REST API root. Discord versions the API in
// the path (`/api/v10`), so the version travels with the base rather than
// being repeated in every request builder.
const DefaultBaseURL = "https://discord.com/api/v10"

// The tool names. Each is namespace_action, so connector.SendTool's
// validateEgress accepts it and the namespace identifies the connector.
const (
	ToolSend  = "discord_send"
	ToolReply = "discord_reply"
	ToolReact = "discord_react"
)

// maxErrorBody bounds how much of a failing response is read into the error
// message: enough to be diagnosable, not enough to be an amplification path.
const maxErrorBody = 8 << 10

// Config configures the connector. The zero value is usable — it declares no
// credential, and its tools then refuse rather than call Discord.
type Config struct {
	// Credential is the REFERENCE to the bot token, never the token itself
	// (ADR 0008): it names an environment variable. It is resolved at request
	// time, so a rotated token is picked up without restarting the navi.
	Credential string
	// Token overrides Credential with a token source, for a credential that is
	// not a static string. Nil means StaticToken{Credential, Env}.
	Token TokenSource
	// BaseURL overrides the REST root (tests, or a proxy). Empty =
	// DefaultBaseURL.
	BaseURL string
	// HTTPClient overrides the transport. Nil = an http.Client with a 20s
	// timeout — long enough for a slow reaction write, short enough that a
	// hung connection cannot hold a thought's turn open.
	HTTPClient *http.Client
	// Env resolves Credential when Token is nil. Nil = os.Getenv.
	Env func(string) string
	// Channel is the default channel a send targets; a call may name its own.
	Channel string
	// Webhooks declares the interactions endpoints this connector serves. It is
	// build-time configuration (ADR 0029 decision 1): each declaration names the
	// public key Discord signs with, inline or as an ADR 0008 reference.
	Webhooks []WebhookBinding
	// Clock overrides the navi clock. Nil = time.Now. It bounds the interaction
	// replay window and is injectable so that bound is deterministic in tests.
	Clock func() time.Time
	// InteractionReplayWindow is the default replay window for the declared
	// bindings (a binding may override it). Zero =
	// DefaultInteractionReplayWindow. Making it configurable is deliberate: the
	// window fails closed, so a navi whose clock has drifted needs a way to
	// widen it without a rebuild.
	InteractionReplayWindow time.Duration

	// Subscriptions declares the inbound bindings this connector serves
	// (ADR 0054 decision 5). Empty = the connector is egress and
	// interactions only; the gateway loop is not started.
	Subscriptions []Subscription

	// Gateway configures the gateway loop. Zero value = the defaults.
	Gateway GatewayConfig
}

// Connector is the Discord connector's lifecycle handle. It holds no
// credential: the client it publishes at Start resolves the reference on
// every request.
type Connector struct {
	cfg  Config
	live *connector.Live[*client]
	// stateDB is the navi state store the seen-set persists to. Nil = the
	// in-memory seen-set (a restart forgets, the deterministic thought id is
	// the backstop).
	stateDB *sql.DB
	// seen dedupes redelivered dispatches. Set at Start.
	seen *seenStore
	// threads maps a Discord thread to the thought carrying its conversation.
	// Set at Start. Nil before then; the store's methods are nil-safe.
	threads *threadStore
	// stopWebhooks unregisters the routes Start registered. Nil when no
	// binding was declared.
	stopWebhooks func()
	// gwCancel stops the gateway loop; nil when none was started.
	gwCancel context.CancelFunc
	// gwWG tracks the single gateway goroutine, so Stop waits for it.
	gwWG sync.WaitGroup
	// gatewayClient is the REST client the default channel resolver uses. Set
	// at Start, once the credential is known good; nil before then.
	gatewayClient *client
	// chanMu guards chanCache.
	chanMu sync.Mutex
	// chanCache memoises channel resolution by channel id, so a conversation
	// resolves its channel once per connector rather than once per message.
	// Only SUCCESSES are stored: a transient REST failure is retried by the
	// next message instead of being pinned for the connector's lifetime.
	chanCache map[string]ChannelInfo

	// healthMu guards healthReason, the connector's self-reported degraded
	// state for the navi's start-time health view (ADR 0054 decision 7).
	healthMu     sync.Mutex
	healthReason string
}

// setHealthReason records the connector's current degraded reason ("" = healthy).
// Called at Start and by the gateway loop; read by HealthReason for the navi's
// start-time health view (ADR 0054 decision 7).
func (c *Connector) setHealthReason(reason string) {
	c.healthMu.Lock()
	c.healthReason = reason
	c.healthMu.Unlock()
}

// HealthReason reports the connector's degraded state to the navi's connector
// health view (ADR 0054 decision 7, the SDK's optional healthSelfReporter
// capability): a non-empty string means the connector started but its runtime
// capability is not fully available, and the health view shows it as a failed
// door naming this reason. Empty means healthy. A refused credential is the
// motivating case — the loop is inert and the navi still runs (ADR 0020
// decision 7).
func (c *Connector) HealthReason() string {
	c.healthMu.Lock()
	defer c.healthMu.Unlock()
	return c.healthReason
}

// resolveChannelCached answers what a channel id is, memoising the answer by
// channel id. It prefers the configured ResolveChannel seam and falls back to
// the REST client Start built.
func (c *Connector) resolveChannelCached(ctx context.Context, id string) (ChannelInfo, error) {
	c.chanMu.Lock()
	if info, ok := c.chanCache[id]; ok {
		c.chanMu.Unlock()
		return info, nil
	}
	c.chanMu.Unlock()
	resolve := c.cfg.Gateway.ResolveChannel
	if resolve == nil {
		if c.gatewayClient == nil {
			// No seam and no REST client (Start did not run, or the
			// credential was missing): report the channel as a plain
			// non-thread channel rather than failing the message.
			return ChannelInfo{}, nil
		}
		resolve = c.gatewayClient.resolveChannel
	}
	info, err := resolve(ctx, id)
	if err != nil {
		return ChannelInfo{}, err
	}
	c.chanMu.Lock()
	if c.chanCache == nil {
		c.chanCache = make(map[string]ChannelInfo)
	}
	c.chanCache[id] = info
	c.chanMu.Unlock()
	return info, nil
}

// New builds the connector from its configuration. It does no I/O and
// registers nothing: the navi supplies its Deps at Start (ADR 0002, ADR 0004
// rule 1 — the composition root cannot supply them earlier).
// Option customises the connector at construction. The navi composes it,
// so an option is a build-time decision (ADR 0004 rule 1).
type Option func(*Connector)

// WithStateStore gives the connector the navi state store, which the
// seen-set persists to so a redelivered dispatch is suppressed across a
// restart (ADR 0023 decision 5). Without it the seen-set is in memory and a
// restart forgets — reported at Start, not fatal.
func WithStateStore(db *sql.DB) Option {
	return func(c *Connector) { c.stateDB = db }
}

// New builds the connector from its configuration. It does no I/O and
// registers nothing: the navi supplies its Deps at Start (ADR 0002, ADR 0004
// rule 1 — the composition root cannot supply them earlier).
func New(cfg Config, opts ...Option) *Connector {
	c := &Connector{cfg: cfg, live: connector.NewLive[*client]()}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Start publishes the live client, registers the declared interactions
// endpoints, and returns nil even when the credential or a public key is
// unusable. A missing credential must NOT fail Start: a connector that
// returned an error here would abort the whole navi, taking down every other
// connector and the queue with it. The misconfiguration is warned instead, and
// each call reports it to the model as itself — and an unresolvable public key
// refuses deliveries (fail closed, ADR 0020 decision 7) rather than failing the
// navi. The one composition error Start does report is a declared binding with
// no webhook router to serve it (connector.ErrNoWebhookRouter).
func (c *Connector) Start(ctx context.Context, deps connector.Deps) error {
	cl := newClient(c.cfg)
	if _, err := cl.token(ctx); err != nil && deps.Log != nil {
		deps.Log.Warn("discord connector has no usable credential; its egress tools will refuse", "err", err)
	}
	c.live.Set(cl)
	seen, err := newSeenStore(c.stateDB)
	if err != nil {
		c.live.Clear()
		return err
	}
	c.seen = seen
	// A typed-nil *sql.DB inside the interface would not compare == nil, so the
	// absence of a state store is spelled out rather than passed through.
	var tdb threadDB
	if c.stateDB != nil {
		tdb = c.stateDB
	}
	threads, err := newThreadStore(tdb)
	if err != nil {
		c.live.Clear()
		return err
	}
	c.threads = threads
	if c.stateDB == nil && deps.Log != nil {
		deps.Log.Warn("discord connector has no state store; its seen-set is in-memory only and a restart will forget what it has handled — wire WithStateStore")
	}
	stop, err := c.startWebhooks(ctx, deps)
	if err != nil {
		c.live.Clear()
		return err
	}
	c.stopWebhooks = stop
	if err := c.startGateway(ctx, deps, c.seen); err != nil {
		if stop != nil {
			stop()
		}
		c.stopWebhooks = nil
		c.live.Clear()
		return err
	}
	return nil
}

// Stop unpublishes the live client and unregisters the interactions endpoints,
// so the egress tools refuse again rather than using a client whose credential
// is no longer meant to be served.
func (c *Connector) Stop() error {
	// The gateway loop first: it is the only thing still writing (into the
	// seen-set, which may be the navi state store) while Stop runs.
	c.stopGateway()
	if c.stopWebhooks != nil {
		c.stopWebhooks()
		c.stopWebhooks = nil
	}
	c.live.Clear()
	return nil
}

// clock is the navi clock the replay window is measured against.
func (c *Connector) clock() time.Time {
	if c.cfg.Clock != nil {
		return c.cfg.Clock()
	}
	return time.Now()
}

// SendTools builds the connector's egress tools. Each is a connector.SendTool
// wrapper over the live client, which is what makes a call made while the
// connector is not serving fail with connector.ErrNotStarted rather than
// reaching the network.
func (c *Connector) SendTools() ([]tool.Tool, error) {
	send, err := connector.SendTool(sendDef(), c.live, func(ctx context.Context, cl *client, args map[string]any) (string, error) {
		return cl.send(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	reply, err := connector.SendTool(replyDef(), c.live, func(ctx context.Context, cl *client, args map[string]any) (string, error) {
		return cl.reply(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	react, err := connector.SendTool(reactDef(), c.live, func(ctx context.Context, cl *client, args map[string]any) (string, error) {
		return cl.react(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{send, reply, react}, nil
}

// newClient resolves the configuration into a request-time client: the base
// URL trimmed, the environment lookup defaulted, and the transport bounded.
func newClient(cfg Config) *client {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	cred := cfg.Token
	if cred == nil {
		cred = StaticToken{Ref: strings.TrimSpace(cfg.Credential), Env: cfg.Env}
	}
	return &client{
		base:    base,
		channel: strings.TrimSpace(cfg.Channel),
		cred:    cred,
		http:    httpClient,
	}
}
