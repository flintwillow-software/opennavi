// Package huly is the Huly connector (ADR 0014): the integration through which
// a navi acts in Huly, the workspace's canonical tracker. This slice is the
// **egress** half (ADR 0020) — the tools a navi calls to read and act — built
// natively over Huly's REST API, not through an MCP server, so the capability is
// an ordinary tool.Tool and the package stays contract-pure (ADR 0004).
//
// Egress tools are built with connector.SendTool and are added explicitly by
// the navi author; nothing auto-registers them (ADR 0006/0014).
//
// # Credentials (ADR 0008)
//
// Every credential is a REFERENCE — an environment variable name or a file path
// — never a value, and the value is read at connect time and never stored on the
// tool. A Huly connector authenticates with an **account token** (Config.Credential)
// or with email and password references (Config.Email / Config.Password); the
// token takes precedence. The workspace slug (Config.Workspace) is a compiled
// declaration, not a secret.
//
// # The Huly REST API
//
// A connection is three steps: read the instance's `config.json` for its
// accounts URL, authenticate against it (a token, or a login RPC), and select
// the workspace, which answers with the workspace's transactor endpoint and a
// workspace-scoped token. Reads are `GET /api/v1/find-all/{workspace}` and
// writes are `POST /api/v1/tx/{workspace}` with a single transaction object —
// Huly's own client library speaks exactly this.
package huly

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

// DefaultURL is the hosted Huly instance. A self-hosted deployment sets
// Config.URL; a compiled endpoint default is permitted (ADR 0008).
const DefaultURL = "https://huly.app"

// Config declares the connector at build time (ADR 0013: what a component can
// reach is a composition decision, not a runtime one).
type Config struct {
	// URL is the Huly instance root (e.g. https://huly.flintwillow.software).
	// Empty = DefaultURL.
	URL string
	// Workspace is the workspace slug — the segment in the workbench URL
	// (https://huly.app/workbench/<slug>). Required.
	Workspace string
	// Credential names where an ACCOUNT token lives: an environment variable
	// or a file path, never the value (ADR 0008). Preferred over Email/Password.
	Credential string
	// Email and Password name where login credentials live, used when no
	// Credential is declared. They are references too.
	Email string
	// Password names where the password lives (a reference).
	Password string
	// HTTPClient overrides the HTTP client (tests, a custom transport).
	HTTPClient *http.Client
	// Env resolves a credential reference. Nil = os.Getenv.
	Env func(string) string
	// Subscriptions are the build-time inbound declarations (ADR 0023). Empty
	// = the connector has no inbound half and Start launches no poll loop.
	Subscriptions []Subscription
	// PollInterval is how often the inbound loop polls. Zero =
	// DefaultPollInterval.
	PollInterval time.Duration
}

// Connector is the Huly connector component. It satisfies connector.Connector:
// Start connects (best-effort — a call retries) and publishes the live client,
// Stop clears it, so a call before Start or after Stop fails with
// connector.ErrNotStarted rather than dereferencing nothing.
type Connector struct {
	cfg  Config
	live *connector.Live[*Client]

	// stateDB persists the inbound seen-set and last-known issue statuses
	// (ADR 0023 decision 5). Nil = in-memory dedupe only.
	stateDB *sql.DB
	// now overrides the poll clock (tests). Nil = time.Now.
	now func() time.Time

	// pollCancel / pollWG control the inbound poll loop.
	pollCancel context.CancelFunc
	pollWG     sync.WaitGroup
}

// Option configures the connector.
func (c *Connector) apply(opts []Option) {
	for _, o := range opts {
		o(c)
	}
}

// Option configures the connector.
type Option func(*Connector)

// WithStateStore persists the inbound seen-set in the shared SQLite
// connection, so a redelivered event is suppressed across a restart (ADR 0023
// decision 5). Without it the seen-set is in memory only, and a restart may
// replay a redelivery.
func WithStateStore(db *sql.DB) Option {
	return func(c *Connector) { c.stateDB = db }
}

// New builds the connector. It performs no I/O: the workspace session is
// established at Start (or lazily at the first call).
func New(cfg Config, opts ...Option) *Connector {
	c := &Connector{cfg: cfg, live: connector.NewLive[*Client]()}
	c.apply(opts)
	return c
}

// clock is the poll clock, overridable in tests.
func (c *Connector) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Start connects to Huly and publishes the client. A connection failure is
// warned, not fatal: the client retries at the call, so a navi whose tracker is
// briefly unreachable still starts and its egress tools report the failure
// cleanly instead of the process refusing to serve.
func (c *Connector) Start(ctx context.Context, deps connector.Deps) error {
	client := newClient(c.cfg)
	if err := client.connect(ctx); err != nil && deps.Log != nil {
		deps.Log.Warn("huly connector could not connect; its egress tools will retry", "err", err)
	}
	// startWired is the wiring path Start itself runs, so a test can drive the
	// real wiring without launching the poll goroutine.
	seen, interval, err := c.startWired(deps, client)
	if err != nil {
		return err
	}
	return c.startInbound(ctx, deps, seen, interval)
}

// startWired builds the inbound seen store and wires it, and the self-write
// suppression window and clocks, onto the client, then publishes the client. It
// runs BEFORE the publish, so the published client is never mutated and a
// wiring failure publishes nothing. The inbound half is wired only when a
// subscription declares one (ADR 0023): an egress-only connector wires nothing
// — no state tables, no in-memory-dedupe warning, no failure on wiring — and
// leaves client.selfStatus nil, so recordSelfStatus/observedStatus/
// consumeSelfTransition are the documented no-ops and no self-write rows
// accumulate for a poll that does not exist (NAVI-692).
//
// Start calls this and then starts the poll loop; the split exists so a test
// can drive the real wiring (startWired) without launching the poll goroutine,
// which would race pollOnce.
func (c *Connector) startWired(deps connector.Deps, client *Client) (*seenStore, time.Duration, error) {
	var seen *seenStore
	var interval time.Duration
	if len(c.cfg.Subscriptions) > 0 {
		var err error
		seen, interval, err = c.wireInbound(client, deps)
		if err != nil {
			return nil, 0, err
		}
	}
	c.live.Set(client)
	return seen, interval, nil
}

// Stop releases the client, so a call after Stop fails the same way a call
// before Start does.
func (c *Connector) Stop() error {
	if c.pollCancel != nil {
		c.pollCancel()
		c.pollCancel = nil
		c.pollWG.Wait()
	}
	c.live.Clear()
	return nil
}

// SendTools returns the connector's egress tools for the author to add
// explicitly:
//
//	h := huly.New(huly.Config{Workspace: "flintwillowsoftware", Credential: "HULY_TOKEN"})
//	n.Connectors.Add(h)
//	for _, t := range mustTools(h.SendTools()) { n.Tools.Add(t) }
//
// It returns an error rather than panicking because the descriptor is validated
// when the tool is built — a misdeclared egress tool fails at composition time,
// not at the first model call.
func (c *Connector) SendTools() ([]tool.Tool, error) {
	list, err := connector.SendTool(issueListDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueList(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	comment, err := connector.SendTool(issueCommentDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueComment(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	update, err := connector.SendTool(issueUpdateDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueUpdate(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	search, err := connector.SendTool(issueSearchDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueSearch(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	create, err := connector.SendTool(issueCreateDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueCreate(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	label, err := connector.SendTool(issueLabelDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueLabel(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	relation, err := connector.SendTool(issueRelationDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueRelation(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	description, err := connector.SendTool(issueDescriptionDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueDescription(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	descriptionSet, err := connector.SendTool(issueDescriptionSetDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueDescriptionSet(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	// The milestone tools (NAVI-1030): the plan now lives in milestones
	// (NAVI-1036 deprecated epic issues), so a worker picking work reads which
	// milestone an issue is in, lists a project's milestones, and sets or
	// clears one.
	milestoneList, err := connector.SendTool(milestoneListDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.milestoneList(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	milestoneGet, err := connector.SendTool(milestoneGetDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.milestoneGet(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	issueMilestone, err := connector.SendTool(issueMilestoneDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueMilestone(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	issueMilestoneSet, err := connector.SendTool(issueMilestoneSetDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.issueMilestoneSet(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	// The chat tools (NAVI-1030): list channels and DMs, read a channel's
	// messages, post, reply in a thread, and react.
	channelList, err := connector.SendTool(channelListDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.channelList(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	channelRead, err := connector.SendTool(channelReadDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.channelRead(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	chatPost, err := connector.SendTool(chatPostDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.chatPost(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	chatReply, err := connector.SendTool(chatReplyDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.chatReply(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	chatReact, err := connector.SendTool(chatReactDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.chatReact(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	// The presence tools (NAVI-1030): who is online (user statuses) and who is
	// in the virtual office.
	presenceList, err := connector.SendTool(presenceListDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.presenceList(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	presenceGet, err := connector.SendTool(presenceGetDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.presenceGet(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	officeList, err := connector.SendTool(officeListDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.officeList(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	officeParticipants, err := connector.SendTool(officeParticipantsDef(), c.live, func(ctx context.Context, cl *Client, args map[string]any) (string, error) {
		return cl.officeParticipants(ctx, args)
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{list, comment, update, search, create, label, relation, description, descriptionSet,
		milestoneList, milestoneGet, issueMilestone, issueMilestoneSet,
		channelList, channelRead, chatPost, chatReply, chatReact,
		presenceList, presenceGet, officeList, officeParticipants}, nil
}

// resolveRef resolves a credential REFERENCE (ADR 0008): an environment
// variable, or a file path whose contents are the value. An empty reference is
// an empty value (the caller decides whether that is fatal).
func resolveRef(ref string, env func(string) string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if env == nil {
		env = defaultEnv
	}
	if v := strings.TrimSpace(env(ref)); v != "" {
		return v
	}
	// A reference may name a file; a missing or unreadable file is an empty
	// value, reported by the caller's own "credential is unset" error.
	if b, err := readFile(ref); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// defaultTimeout bounds a Huly API call.
const defaultTimeout = 20 * time.Second
