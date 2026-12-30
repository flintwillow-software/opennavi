package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the Discord gateway loop: the inbound transport that carries
// MESSAGE_CREATE dispatches to the subscriptions declared in inbound.go.
//
// It is an INTERNAL of the connector's Start, not a new contract (ADR 0054
// d1): the connector dials, identifies, heartbeats and reconnects by itself,
// the navi supplies no listener and no option, and Stop closes the socket.
// What the bot listens to is the build-time declaration (d5) — the loop routes
// nothing a subscription does not already cover.
//
// Reconnect shape (ADR 0054 open question 1, decided conservatively here):
// after a dropped connection the loop dials FRESH and IDENTIFIES again. It does
// NOT implement RESUME. RESUME would need the session id and the last sequence
// number persisted per shard and replayed, which is a second durable state
// machine the first cut does not need — and the seen-set cannot stand in for
// it. The uncovered gap is explicit: DISPATCHES THAT ARRIVE WHILE THE LOOP IS
// DISCONNECTED ARE LOST. The persisted seen-set (ADR 0023 decision 5) makes a
// REDELIVERED message idempotent; it never recovers a message that was never
// delivered. A deployment that cannot accept that gap needs RESUME, which is a
// later decision, not a silent assumption here.
//
// Health: ADR 0054 d7 says the loop's health surfaces through the connector
// health path (ConnectorHealth, NAVI-329). This connector has no handle to it —
// connector.Deps carries no health sink, and inventing one would be a new
// contract in connector/ (exactly what d1 forbids). Degraded state is therefore
// reported through deps.Log (one warn per failed session, naming the backoff),
// which is the dialect the rest of this connector already uses.

// DefaultGatewayURL is the Discord gateway endpoint, encoding JSON and
// speaking API v10. Discord hands a per-session resume URL to a client that
// wants RESUME; the first cut does not use it.
const DefaultGatewayURL = "wss://gateway.discord.gg/?v=10&encoding=json"

// Gateway opcodes (the ones this loop acts on).
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

// Gateway intents. MESSAGE_CONTENT is privileged: Discord only delivers
// message text to a bot that declares it AND has it enabled for the
// application, so it is DECLARED here rather than assumed — a loop that
// silently read empty content would look like a bot with nothing to say.
const (
	IntentGuilds         = 1 << 0
	IntentGuildMessages  = 1 << 9
	IntentDirectMessages = 1 << 12
	IntentMessageContent = 1 << 15

	// DefaultGatewayIntents is what the loop asks for unless configured
	// otherwise: guild and direct messages, with their content.
	DefaultGatewayIntents = IntentGuilds | IntentGuildMessages | IntentDirectMessages | IntentMessageContent
)

// gatewayReadPoll is the fallback read deadline: it bounds a single read before
// the heartbeat interval is known (the HELLO handshake) and is the floor for an
// established session's liveness (gatewayLiveness). It is NOT itself a liveness
// deadline — a real gateway is silent between heartbeats, so treating it as one
// tore down every healthy idle connection every five seconds and burned the
// IDENTIFY budget on redials. A timeout still ends the session and the redial
// path reconnects, because gorilla marks a connection corrupt after any read
// error — a timeout cannot simply be retried.
const gatewayReadPoll = 5 * time.Second

// gatewayLiveness sizes the read deadline of an ESTABLISHED session from the
// heartbeat interval HELLO negotiated: Discord answers op 1 with an op 11 ACK
// inside that interval, so a healthy gateway is never silent for two of them and
// a read that does time out has genuinely missed a beat — a dead session. The
// gatewayReadPoll floor keeps a small scripted interval (tests) from turning one
// scheduling hiccup into a teardown.
func gatewayLiveness(interval time.Duration) time.Duration {
	if d := 2 * interval; d > gatewayReadPoll {
		return d
	}
	return gatewayReadPoll
}

// gatewayWriteTimeout bounds how long a single write blocks. The heartbeat
// writer and the read loop share the socket, and a peer that has stopped
// reading would otherwise block the writer forever; the deadline turns that
// into an error the session can act on (and bounds the teardown wait).
const gatewayWriteTimeout = 10 * time.Second

// DefaultGatewayBackoffMin/Max bound the reconnect backoff. The first redial
// is quick (a transient blip should not cost a second of silence); the ceiling
// keeps a Discord outage from turning into a hot dial loop.
const (
	DefaultGatewayBackoffMin = 1 * time.Second
	DefaultGatewayBackoffMax = 60 * time.Second
)

// GatewayConfig configures the gateway loop. The zero value is usable and
// means the documented defaults.
type GatewayConfig struct {
	// URL overrides the gateway endpoint (tests, or a proxy). Empty =
	// DefaultGatewayURL.
	URL string
	// Intents is the intent bit set IDENTIFY declares. Zero =
	// DefaultGatewayIntents.
	Intents int
	// Dial opens the socket. Nil = the gorilla/websocket implementation. It is
	// the seam that lets the loop be tested without a socket at all.
	Dial gatewayDialer
	// ResolveChannel answers what a channel id actually is. The gateway
	// frames say nothing about it: MESSAGE_CREATE carries no thread_id and no
	// parent_id, so thread identity has to be ASKED FOR. Nil = the REST-backed
	// default (GET /channels/{id}), built by startGateway.
	ResolveChannel func(ctx context.Context, channelID string) (ChannelInfo, error)
	// BackoffMin/BackoffMax bound the reconnect backoff. Zero = the defaults.
	BackoffMin time.Duration
	BackoffMax time.Duration
	// Now overrides the clock (tests). Nil = time.Now.
	Now func() time.Time
}

// gatewayConn is the socket seam. A real connection is a gorilla websocket;
// a test supplies a fake that yields frames from a script and unblocks on
// Close, so the loop's protocol handling is exercised with no listener.
//
// ReadMessage must return when the context is done OR when Close is called —
// that is what lets stopGateway() interrupt a blocked read.
type gatewayConn interface {
	ReadMessage(ctx context.Context) ([]byte, error)
	WriteMessage(ctx context.Context, data []byte) error
	// SetReadDeadline sizes the deadline a subsequent ReadMessage blocks for. The
	// session sets it once HELLO has named the heartbeat interval, so liveness
	// follows the negotiated protocol rather than the poll fallback. A scripted
	// fake transport may record it and ignore it.
	SetReadDeadline(d time.Duration) error
	Close() error
}

// gatewayDialer opens a gatewayConn.
type gatewayDialer func(ctx context.Context, url string) (gatewayConn, error)

// gorillaConn is the default gatewayConn, over gorilla/websocket.
type gorillaConn struct {
	conn *websocket.Conn

	// readPoll overrides gatewayReadPoll; zero means the package default. It
	// exists so a test can exercise the timeout path in milliseconds rather
	// than waiting out the production five seconds.
	readPoll time.Duration

	// liveness is the deadline an established session blocks for, sized from the
	// negotiated heartbeat interval by SetReadDeadline; zero means the fallback
	// poll.
	liveness time.Duration
}

// ReadMessage reads one text frame, setting a read deadline so a silent
// connection still notices a cancelled context.
//
// The deadline is the session's negotiated liveness once SetReadDeadline has set
// one — two heartbeat intervals (gatewayLiveness) — and the readPoll fallback
// before that, which is what bounds the HELLO handshake. It is a single read and
// deliberately not a retry loop: gorilla/websocket marks the connection corrupt
// after ANY read error, so re-reading after a deadline timeout would spin with no
// wait and panic ("repeated read on failed websocket connection"). A deadline
// timeout is therefore returned as a session error, which the redial path
// re-observes as a reconnect; a cancelled context returns ctx.Err() instead, so a
// clean shutdown is not a fault.
func (g *gorillaConn) ReadMessage(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := g.deadline()
	if err := g.conn.SetReadDeadline(time.Now().Add(deadline)); err != nil {
		return nil, err
	}
	_, data, err := g.conn.ReadMessage()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, fmt.Errorf("discord gateway: read timeout after %s: %w", deadline, err)
		}
		return nil, err
	}
	return data, nil
}

// SetReadDeadline records the liveness deadline that subsequent reads block for.
// The session calls it once HELLO has named the heartbeat interval.
func (g *gorillaConn) SetReadDeadline(d time.Duration) error {
	g.liveness = d
	return nil
}

// deadline is the read deadline for a single read: the negotiated liveness once
// the session has set one, else the fallback poll.
func (g *gorillaConn) deadline() time.Duration {
	if g.liveness > 0 {
		return g.liveness
	}
	return g.poll()
}

// poll is the fallback read deadline for a single read. It bounds the handshake
// (before an interval is known) and is the floor for an established session's
// liveness (gatewayLiveness); it is not itself a liveness deadline.
func (g *gorillaConn) poll() time.Duration {
	if g.readPoll > 0 {
		return g.readPoll
	}
	return gatewayReadPoll
}

func (g *gorillaConn) WriteMessage(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.conn.SetWriteDeadline(time.Now().Add(gatewayWriteTimeout)); err != nil {
		return err
	}
	return g.conn.WriteMessage(websocket.TextMessage, data)
}

func (g *gorillaConn) Close() error { return g.conn.Close() }

// defaultGatewayDialer dials with gorilla/websocket.
func defaultGatewayDialer(ctx context.Context, url string) (gatewayConn, error) {
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := d.DialContext(ctx, url, nil)
	if err != nil {
		return nil, fmt.Errorf("discord gateway: dial %s: %w", url, err)
	}
	// Discord frames are small; this bounds a hostile or oversized frame.
	conn.SetReadLimit(1 << 20)
	return &gorillaConn{conn: conn}, nil
}

// gatewayPayload is the envelope every frame shares. D is kept raw so a
// dispatch can be decoded by the handler that knows its type.
type gatewayPayload struct {
	Op int             `json:"op"`
	T  string          `json:"t,omitempty"`
	S  int64           `json:"s,omitempty"`
	D  json.RawMessage `json:"d,omitempty"`
}

// gatewayMessage is the subset of a MESSAGE_CREATE dispatch this connector
// reads. Discord sends far more; unknown fields are ignored deliberately, so
// a new field Discord adds never breaks routing.
type gatewayMessage struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id"`
	Content   string `json:"content"`
	Author    struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Bot      bool   `json:"bot"`
	} `json:"author"`
	Mentions []struct {
		ID string `json:"id"`
	} `json:"mentions"`
	MentionEveryone bool `json:"mention_everyone"`
}

// ChannelInfo is the part of Discord's channel object that decides whether a
// message arrived in a thread. It is the answer to ResolveChannel.
type ChannelInfo struct {
	// Type is the channel type. Discord sends 10, 11 and 12 for
	// GUILD_NEWS_THREAD, GUILD_PUBLIC_THREAD and GUILD_PRIVATE_THREAD.
	Type int `json:"type"`
	// ParentID is the channel a thread hangs off; empty outside a thread.
	ParentID string `json:"parent_id"`
}

// isThread reports whether the channel is a Discord thread, the only shape
// whose conversation is carried under a parent channel.
func (ci ChannelInfo) isThread() bool {
	return ci.Type == 10 || ci.Type == 11 || ci.Type == 12
}

// startGateway validates the declarations and starts the single loop
// goroutine. It fails Start for the two composition errors that are the
// navi's to fix (an invalid declaration, and declared subscriptions with no
// thought system to enqueue into) and is otherwise capability-inert: a
// missing or unusable credential warns and returns nil, because a connector
// that failed Start over a deployment gap would take the whole navi down with
// it (ADR 0020 decision 7).
func (c *Connector) startGateway(ctx context.Context, deps connector.Deps, seen *seenStore) error {
	if len(c.cfg.Subscriptions) == 0 {
		return nil
	}
	if err := validateSubscriptions(c.cfg.Subscriptions, deps.Identity != nil); err != nil {
		return err
	}
	if deps.ThoughtSystem == nil {
		return errNoThoughtSystem
	}
	cl := newClient(c.cfg)
	if _, err := cl.token(ctx); err != nil {
		// Refused credential: the loop is inert but the connector started
		// (ADR 0020 decision 7). Report degraded so the navi's health view
		// names why (ADR 0054 decision 7).
		c.setHealthReason("discord gateway loop inert: no usable credential")
		if deps.Log != nil {
			deps.Log.Warn("discord connector has no usable credential; its gateway loop is inert until one is set", "err", err)
		}
		return nil
	}
	c.setHealthReason("")
	// The default channel resolver is the REST client just proven to have a
	// usable credential.
	c.gatewayClient = cl
	gwCtx, cancel := context.WithCancel(ctx)
	c.gwCancel = cancel
	c.gwWG.Add(1)
	go func() {
		defer c.gwWG.Done()
		c.gatewayLoop(gwCtx, deps, seen)
	}()
	return nil
}

// stopGateway cancels the loop and waits for it to return. Waiting matters:
// Stop is called during shutdown, and a goroutine still writing into the
// seen-set after the state store closes would be a race with the navi's own
// teardown. Cancelling the context is what unblocks a read (see gatewayConn).
func (c *Connector) stopGateway() {
	if c.gwCancel == nil {
		return
	}
	c.gwCancel()
	c.gwCancel = nil
	c.gwWG.Wait()
}

// gatewayLoop redials until the context is done, backing off between attempts.
func (c *Connector) gatewayLoop(ctx context.Context, deps connector.Deps, seen *seenStore) {
	min, max := c.gatewayBackoff()
	backoff := min
	for {
		if ctx.Err() != nil {
			return
		}
		healthy, err := c.gatewaySession(ctx, deps, seen)
		if ctx.Err() != nil {
			return
		}
		if healthy {
			// The session reached READY, so the connection was good and the
			// failure (if any) was not a bad credential or a dead endpoint:
			// start the redial from the minimum again rather than from an
			// accumulated backoff. A session that never reached READY does NOT
			// reset — that is the case the backoff exists for.
			backoff = min
		}
		if deps.Log != nil {
			c.setHealthReason("discord gateway disconnected; reconnecting")
			deps.Log.Warn("discord gateway session ended; reconnecting (dispatches sent while disconnected are lost — no RESUME in this cut)", "err", err, "backoff", backoff)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < max {
			backoff *= 2
			if backoff > max {
				backoff = max
			}
		}
	}
}

// gatewaySession runs one connection to completion: HELLO, heartbeat,
// IDENTIFY, then dispatch until the socket fails or the context is done. It
// reports whether the session reached READY — the only point at which the
// credential and the endpoint are both known good — so the caller can tell a
// healthy reconnect apart from a persistent failure.
func (c *Connector) gatewaySession(ctx context.Context, deps connector.Deps, seen *seenStore) (healthy bool, err error) {
	dial := c.cfg.Gateway.Dial
	if dial == nil {
		dial = defaultGatewayDialer
	}
	conn, err := dial(ctx, c.gatewayURL())
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()

	// One writer at a time: gorilla permits a single concurrent writer, and
	// the heartbeat goroutine and the read loop both write.
	var writeMu sync.Mutex
	write := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(ctx, data)
	}

	hello, err := readPayload(ctx, conn)
	if err != nil {
		return false, err
	}
	if hello.Op != opHello {
		return false, fmt.Errorf("discord gateway: first frame op %d, want HELLO (%d)", hello.Op, opHello)
	}
	var helloData struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(hello.D, &helloData); err != nil {
		return false, fmt.Errorf("discord gateway: HELLO payload: %w", err)
	}
	interval := time.Duration(helloData.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 45 * time.Second
	}

	// The heartbeat interval is the protocol's own liveness signal, so it — not
	// the read poll — sizes how long a read may block once the handshake is
	// done. A real gateway is silent between beats, so the deadline must span
	// intervals; sizing it from the negotiated interval is the whole point.
	_ = conn.SetReadDeadline(gatewayLiveness(interval))

	// Close the socket when the context is done. Liveness is now tens of seconds
	// rather than gatewayReadPoll, so a blocked read would otherwise hold Stop
	// for up to two heartbeat intervals; closing unblocks it immediately, and
	// gorillaConn.ReadMessage maps that to ctx.Err(), so a clean shutdown is not
	// reported as a fault.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()

	hbCtx, hbCancel := context.WithCancel(ctx)
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		c.gatewayHeartbeat(hbCtx, write, interval)
	}()
	// Cancel the heartbeat and WAIT for it to return before the socket closes:
	// a beat still writing into a closed connection would race the teardown,
	// and the caller's Wait must cover the beat as well as the read loop.
	// Registered AFTER the conn.Close defer above, so it runs FIRST (defers run
	// last-in-first-out) and the socket outlives its writer; the write deadline
	// in gorillaConn bounds the wait.
	defer func() {
		hbCancel()
		hbWG.Wait()
	}()

	token, err := newClient(c.cfg).token(ctx)
	if err != nil {
		return false, err
	}
	identify, err := json.Marshal(map[string]any{
		// The RAW bot token: IDENTIFY's token field is not the REST
		// Authorization header, which is the only place "Bot " belongs.
		"token":   token,
		"intents": c.gatewayIntents(),
		"properties": map[string]string{
			"os":      "linux",
			"browser": "opennavi",
			"device":  "opennavi",
		},
	})
	if err != nil {
		return false, err
	}
	if err := write(gatewayPayload{Op: opIdentify, D: identify}); err != nil {
		return false, err
	}

	botID := ""
	for {
		p, err := readPayload(ctx, conn)
		if err != nil {
			return healthy, err
		}
		switch p.Op {
		case opDispatch:
			switch p.T {
			case "READY":
				// The bot's own id is only known from READY, and it is what
				// makes MentionOnly a check against THIS bot rather than
				// against any mention in the message.
				var ready struct {
					User struct {
						ID string `json:"id"`
					} `json:"user"`
				}
				if err := json.Unmarshal(p.D, &ready); err == nil {
					botID = ready.User.ID
				}
				// From here the credential and the endpoint are both known
				// good; the session is HEALTHY even if it later drops.
				healthy = true
				c.setHealthReason("")
			case "MESSAGE_CREATE":
				c.dispatch(ctx, deps, seen, botID, p.D)
			}
		case opHeartbeat:
			// The server asked for an immediate beat.
			if err := write(gatewayPayload{Op: opHeartbeat, D: json.RawMessage("null")}); err != nil {
				return healthy, err
			}
		case opReconnect, opInvalidSession:
			return healthy, fmt.Errorf("discord gateway: server asked for a new session (op %d)", p.Op)
		case opHeartbeatACK:
		default:
		}
	}
}

// gatewayHeartbeat sends op 1 at the interval HELLO named, with the first
// beat jittered: every client of a large bot is handed the same interval, and
// an unjittered first beat would synchronise them into a thundering herd.
func (c *Connector) gatewayHeartbeat(ctx context.Context, write func(any) error, interval time.Duration) {
	first := time.Duration(rand.Float64() * float64(interval))
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if err := write(gatewayPayload{Op: opHeartbeat, D: json.RawMessage("null")}); err != nil {
			return
		}
		timer.Reset(interval)
	}
}

// dispatch routes one MESSAGE_CREATE through the declared subscriptions. A
// message no declaration covers is dropped: the runtime may narrow the
// declared set, never add to it (ADR 0054 d5).
func (c *Connector) dispatch(ctx context.Context, deps connector.Deps, seen *seenStore, botID string, raw json.RawMessage) {
	var m gatewayMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		if deps.Log != nil {
			deps.Log.Warn("discord gateway: undecodable MESSAGE_CREATE dispatch", "err", err)
		}
		return
	}
	if m.ID == "" {
		return
	}
	if m.Author.Bot {
		// Another bot (or this one, echoed back) is not inbound work: a bot
		// answering a bot is a loop.
		return
	}
	// A real mention of the bot is the ONLY thing that satisfies MentionOnly:
	// @everyone/@here widens the audience rather than addressing the bot, so it
	// must not qualify (ADR 0054 d5). When botID is "" — IDENTIFY has not yet
	// reported the bot's id — no message can be a bot mention, so a MentionOnly
	// subscription deliberately sees nothing until the id is known.
	mentioned := false
	for _, u := range m.Mentions {
		if botID != "" && u.ID == botID {
			mentioned = true
		}
	}
	// The frame does not say whether this is a thread: MESSAGE_CREATE has no
	// thread_id and no parent_id field, so m.ChannelID is the message's
	// channel and nothing more. Ask the channel itself. This FAILS SOFT — an
	// unresolvable channel is treated as a non-thread channel rather than
	// dropped, because a message the gateway delivered is real work and
	// losing it to a REST hiccup would be worse than a lost parent hint.
	parent := ""
	if info, err := c.resolveChannelCached(ctx, m.ChannelID); err != nil {
		if deps.Log != nil {
			deps.Log.Warn("discord gateway: could not resolve a channel; treating the message as a non-thread message", "channel", m.ChannelID, "err", err)
		}
	} else if info.isThread() {
		parent = info.ParentID
	}
	ev := inboundEvent{
		ID:            m.ID,
		Guild:         m.GuildID,
		Channel:       m.ChannelID,
		ParentChannel: parent,
		ThreadID:      m.ChannelID,
		Author:        m.Author.Username,
		AuthorID:      m.Author.ID,
		Content:       m.Content,
		Mentioned:     mentioned,
	}
	now := c.clock()
	for _, sub := range c.cfg.Subscriptions {
		if !sub.declares(EventMessageCreate) {
			continue
		}
		// ADR 0054 d5 with threads: a declaration naming the PARENT channel
		// reaches the threads under it, so a thread the bot did not start can
		// still be covered without declaring each new thread id. A thread id
		// declared directly is matched by covers() on the event's own
		// channel. A parent channel that is NOT declared is still a drop.
		covered := sub.covers(ev.Guild, ev.Channel)
		if !covered && ev.ParentChannel != "" {
			covered = sub.covers(ev.Guild, ev.ParentChannel)
		}
		if !covered {
			continue
		}
		if sub.MentionOnly && !ev.Mentioned {
			continue
		}
		if seen != nil && seen.has(sub.Name, ev.ID) {
			continue
		}
		// /end is the conversation's own terminator, recognised as MESSAGE
		// CONTENT rather than as an application command: the webhook's decoded
		// envelope carries no `data`, so a slash command would need a second
		// decode (ADR 0054 decision 6). It is tested AFTER coverage and AFTER
		// MentionOnly, so a MentionOnly subscription requires the ending message
		// to address the bot like any other message — the subscription's
		// declared reach is the whole authorisation. The event is marked seen so
		// a redelivery is not re-handled.
		if strings.TrimSpace(ev.Content) == "/end" {
			c.handleEnd(deps, sub.Name, ev, now)
			if seen != nil {
				seen.mark(sub.Name, ev.ID, now)
			}
			continue
		}
		err := c.enqueueEvent(ctx, deps, sub, EventMessageCreate, ev, now)
		switch {
		case err == nil:
			if seen != nil {
				seen.mark(sub.Name, ev.ID, now)
			}
		case errors.Is(err, thought.ErrDuplicateID):
			// A redelivery that slipped past the seen-set still collided on
			// the queue's deterministic id: record it and move on.
			if seen != nil {
				seen.mark(sub.Name, ev.ID, now)
			}
		default:
			// Left unmarked on purpose: the event is not handled, so a
			// redelivery should be able to try again.
			if deps.Log != nil {
				deps.Log.Warn("discord gateway: enqueue failed", "subscription", sub.Name, "event_id", ev.ID, "err", err)
			}
		}
	}
}

// readPayload reads and decodes one frame.
func readPayload(ctx context.Context, conn gatewayConn) (gatewayPayload, error) {
	data, err := conn.ReadMessage(ctx)
	if err != nil {
		return gatewayPayload{}, err
	}
	var p gatewayPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return gatewayPayload{}, fmt.Errorf("discord gateway: undecodable frame: %w", err)
	}
	return p, nil
}

func (c *Connector) gatewayURL() string {
	if u := c.cfg.Gateway.URL; u != "" {
		return u
	}
	return DefaultGatewayURL
}

func (c *Connector) gatewayIntents() int {
	if n := c.cfg.Gateway.Intents; n != 0 {
		return n
	}
	return DefaultGatewayIntents
}

func (c *Connector) gatewayBackoff() (time.Duration, time.Duration) {
	min := c.cfg.Gateway.BackoffMin
	if min <= 0 {
		min = DefaultGatewayBackoffMin
	}
	max := c.cfg.Gateway.BackoffMax
	if max <= 0 {
		max = DefaultGatewayBackoffMax
	}
	if max < min {
		max = min
	}
	return min, max
}

// terminalThoughtStatus reports whether a thought lifecycle status means the
// thought is over. pending, running, paused and awaiting_input are all LIVE:
// treating any of them as terminal is exactly the bug blocker 5 names.
func terminalThoughtStatus(s thought.ThoughtStatus) bool {
	switch s {
	case thought.ThoughtComplete, thought.ThoughtFailed, thought.ThoughtCancelled:
		return true
	}
	return false
}

// handleEnd terminates the conversation a thread was carrying. The thought is
// closed through CloseAwaiting — the queue's own door, the same one a human's
// /end reaches — and the thread row is marked closed only once the close has
// succeeded: marking it first would forget the conversation if the close
// failed, and the next message would open a second one beside a live thought.
//
// A thread with no open conversation, or a second /end in the same thread, is
// refused and logged. dispatch is void, so there is nowhere to return it to.
// Only a TERMINAL thought counts as already over. A row naming a live thought
// that is merely not awaiting input — pending, running, paused — is NOT closed:
// CloseAwaiting then fails with ErrInvalidTransition, the row stays OPEN, and
// the conversation is still reachable by the next message.
func (c *Connector) handleEnd(deps connector.Deps, sub string, ev inboundEvent, now time.Time) {
	row, ok := c.threads.threadThought(sub, ev.Guild, ev.ParentChannel, ev.ThreadID)
	if !ok || row.Status != threadOpen || row.ThoughtID == "" {
		if deps.Log != nil {
			deps.Log.Warn("discord: /end in a thread with no open conversation", "guild", ev.Guild, "channel", ev.Channel, "thread", ev.ThreadID)
		}
		return
	}
	if t, err := deps.ThoughtSystem.GetThought(row.ThoughtID); err == nil && t != nil && terminalThoughtStatus(t.Status) {
		// The conversation already ended elsewhere and the row is stale: close
		// it so the next message in this thread opens a fresh conversation.
		if deps.Log != nil {
			deps.Log.Warn("discord: /end on a conversation that already ended", "thought_id", row.ThoughtID)
		}
		c.threads.closeThreadThought(sub, ev.Guild, ev.ParentChannel, ev.ThreadID, now)
		return
	}
	closer, ok := deps.ThoughtSystem.(awaitingCloser)
	if !ok {
		if deps.Log != nil {
			deps.Log.Warn("discord: thought system cannot close an awaiting thought; /end ignored", "thought_id", row.ThoughtID)
		}
		return
	}
	if err := closer.CloseAwaiting(row.ThoughtID, "discord"); err != nil {
		// ErrInvalidTransition means the thought left awaiting_input since the
		// row was read (it completed, failed or was cancelled by the runtime
		// rather than this /end): the conversation is over, so the row is
		// closed and the next message opens a fresh one — otherwise the thread
		// wedges on a row pointing at a thought that can never be closed again.
		// Any other error leaves the row open so the /end can be retried.
		if errors.Is(err, thought.ErrInvalidTransition) {
			if deps.Log != nil {
				deps.Log.Warn("discord: /end on a conversation that already left awaiting_input", "thought_id", row.ThoughtID, "err", err)
			}
			c.threads.closeThreadThought(sub, ev.Guild, ev.ParentChannel, ev.ThreadID, now)
			return
		}
		if deps.Log != nil {
			deps.Log.Warn("discord: /end could not close the conversation", "thought_id", row.ThoughtID, "err", err)
		}
		return
	}
	c.threads.closeThreadThought(sub, ev.Guild, ev.ParentChannel, ev.ThreadID, now)
}
