package discord

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the Discord connector's inbound half: the build-time
// subscription declaration and the translation of one dispatch into a thought.
// The delivery transport is the gateway loop (gateway.go); the interactions
// webhook lives in webhook.go and the egress half in discord.go.
//
// The governing decisions are ADR 0054's:
//
//   - d1: the gateway loop is an INTERNAL of the connector's Start — no new
//     contract in connector/, no new navi listener or port, no new navi option.
//   - d5: WHICH guilds and channels the bot listens to is a BUILD-TIME
//     declaration in the connector configuration — the Subscription shape
//     below, visible in main.go the way the egress tools are. The runtime may
//     NARROW that set, never add to it: a dispatch no declared subscription
//     covers is dropped rather than routed to a default. That is also why a
//     declaration scoped to neither a guild nor a channel is REFUSED: it would
//     listen everywhere.
//   - d5 (threads): a thread the bot did not start and that does not mention it
//     is not a conversation. MentionOnly is how a shared channel is bound
//     without answering every message in it; the rule is a declaration, never
//     an instruction in a prompt.
//
// Idempotency follows ADR 0023 decision 5: a redelivered event must not spawn a
// second thought. Discord redelivers on a resumed session and a reconnect can
// replay dispatches, so the seen-set is persisted whenever the navi has a state
// store.

// EventKind is a declared inbound event kind. Only the kinds a subscription
// names are ever routed; the runtime cannot add one.
type EventKind string

const (
	// EventMessageCreate fires for a message the bot can see in a declared
	// guild or channel (gateway dispatch MESSAGE_CREATE).
	EventMessageCreate EventKind = "message_create"
)

// Intent is what an inbound event does to the queue. It reuses the lifecycle
// vocabulary rather than inventing one: this binding implements spawn, and
// refuses a declaration it cannot serve at composition time rather than
// silently dropping events at runtime.
type Intent string

const (
	// IntentSpawn queues a new thought.
	IntentSpawn Intent = "spawn"
	// IntentAttach attaches an event to an in-flight thought.
	IntentAttach Intent = "attach"
	// IntentSteer steers a running thought.
	IntentSteer Intent = "steer"
)

// Subscription is one build-time inbound declaration (ADR 0054 decision 5).
// It is declared where the connector is composed, so what the bot listens to
// is reviewable in the deployment's own config rather than inferred from the
// bot's permissions.
type Subscription struct {
	// Name uniquely identifies the subscription (also the dedupe key scope).
	Name string
	// Guilds are the guild (server) ids this subscription serves. An empty
	// list declares no guild scope; it is only valid alongside Channels.
	Guilds []string
	// Channels are the channel ids this subscription serves, which is how a
	// bot bound to one room in a busy guild is expressed. An empty list
	// declares no channel scope; it is only valid alongside Guilds.
	Channels []string
	// MentionOnly narrows the subscription to messages that mention the bot
	// (ADR 0054 d5, threads). It is a narrowing, so it can only remove
	// messages from the declared set, never add one.
	MentionOnly bool
	// Events are the event kinds to route. Empty = no events (a no-op).
	Events []EventKind
	// Intent is what an event does to the queue. Empty = IntentSpawn.
	Intent Intent
	// Principal is the service principal the resulting thought acts as
	// (ADR 0021 decision 10). The zero Ref selects the connector's own
	// principal, connector:discord, so inbound work is attributed to the
	// connector rather than laundered into the navi's service principal.
	Principal principal.Ref
	// Prompt is the thought prompt for an event. Empty = a generated prompt.
	Prompt string
	// Priority is an ADVISORY priority hint for the thoughts this subscription
	// spawns (ADR 0035 decision 5, ADR 0036 decision 2). Nil (unset) lands at
	// connector.DefaultPriority; a value is used verbatim, including a
	// deliberate 0 for the urgent band. A hint is a starting position, not a
	// verdict — only the running thought can see the queue and revise it.
	Priority connector.PriorityHint
	// ResolveAuthor declares that this subscription RESOLVES the author of
	// each inbound event to a principal through the navi's trust directory
	// (ADR 0068 decisions 3-4). It is a build-time declaration, off by default:
	// absent it, the thought acts as the declared service principal exactly as
	// it did before the seam existed. A runtime setting may narrow this and may
	// never add one (ADR 0023 decision 1).
	ResolveAuthor bool
	// RequireKnownAuthor makes a resolution MISS drop the event instead of
	// falling back to the declared service principal (ADR 0068 decision 6). It
	// is ignored unless ResolveAuthor is set. Use it where work attributed to
	// the connector would be wrong — a shared channel where every speaker is
	// expected to be linked.
	RequireKnownAuthor bool
}

// declares reports whether the subscription names an event kind.
func (s Subscription) declares(k EventKind) bool {
	for _, e := range s.Events {
		if e == k {
			return true
		}
	}
	return false
}

// covers reports whether the subscription's declaration reaches a guild and
// channel pair. It is the runtime half of ADR 0054 d5: a dispatch is only
// routed through a subscription that already declared it. An empty scope list
// means "no scope of this kind is declared", not "any scope", so a
// declaration that names a guild does not thereby serve every channel in it
// unless its Channels list is empty — declaring the guild IS the reach in that
// case, which is what validateSubscription requires the author to state.
func (s Subscription) covers(guild, channel string) bool {
	if len(s.Guilds) == 0 && len(s.Channels) == 0 {
		return false // refused at composition; never routes
	}
	if len(s.Channels) > 0 && !contains(s.Channels, channel) {
		return false
	}
	if len(s.Guilds) > 0 && !contains(s.Guilds, guild) {
		return false
	}
	return true
}

// contains reports whether want holds got, compared exactly (Discord ids are
// snowflakes: opaque strings, never numbers to be parsed).
func contains(want []string, got string) bool {
	for _, w := range want {
		if w == got {
			return true
		}
	}
	return false
}

// inboundEvent is one dispatched stimulus, normalized away from the gateway
// envelope so the enqueue path is testable without a socket.
type inboundEvent struct {
	// ID is the Discord message id (a snowflake, as a string).
	ID string
	// Guild is the guild the message was sent in; empty for a direct message.
	Guild string
	// Channel is the channel the message was sent in.
	Channel string
	// Author is the author's display name, for the prompt.
	Author string
	// AuthorID is the author's id, which is how a bot's own egress is filtered.
	AuthorID string
	// Content is the message text.
	Content string
	// Mentioned reports whether the message mentioned the bot, so a
	// MentionOnly subscription can be applied without re-parsing content.
	Mentioned bool
	// ParentChannel is the channel a thread hangs off; empty outside a
	// thread. A declaration naming this channel reaches the thread.
	ParentChannel string
	// ThreadID is the thread's own id (the message's channel_id when
	// the message was sent in a thread).
	ThreadID string
}

// where names the message's location for a generated prompt, preferring the
// channel (the narrower scope) and falling back to the guild.
func (e inboundEvent) where() string {
	switch {
	case e.Channel != "":
		return e.Channel
	case e.Guild != "":
		return e.Guild
	}
	return "a direct message"
}

func (e inboundEvent) contextText() string {
	var b strings.Builder
	if e.Guild != "" {
		fmt.Fprintf(&b, "guild: %s\n", e.Guild)
	}
	if e.Channel != "" {
		fmt.Fprintf(&b, "channel: %s\n", e.Channel)
	}
	if e.Author != "" {
		fmt.Fprintf(&b, "author: %s\n", e.Author)
	}
	if e.ID != "" {
		fmt.Fprintf(&b, "message_id: %s\n", e.ID)
	}
	if e.Content != "" {
		fmt.Fprintf(&b, "\n%s", e.Content)
	}
	return strings.TrimSpace(b.String())
}

// validateSubscriptions rejects the declared set as a whole: each declaration
// must be servable (validateSubscription), and no two may carry the same NAME.
// The name is the subscription's identity — the seen-set keys on it and the
// thought id is derived from it — so two declarations sharing one name collide,
// and the duplicate is refused at composition time rather than dropped at
// runtime.
func validateSubscriptions(subs []Subscription, hasResolver bool) error {
	seen := make(map[string]bool, len(subs))
	for _, s := range subs {
		if err := validateSubscription(s, hasResolver); err != nil {
			return err
		}
		name := strings.TrimSpace(s.Name)
		if seen[name] {
			return fmt.Errorf("subscription %q: declared more than once; names must be unique", s.Name)
		}
		seen[name] = true
	}
	return nil
}

// validateSubscription rejects a declaration this binding cannot serve, at
// composition time rather than by silently dropping events at runtime.
func validateSubscription(s Subscription, hasResolver bool) error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("subscription requires a name")
	}
	// A subscription that requires a known author but has no resolver to answer
	// with would drop every event: refused at composition (ADR 0068 decisions 4
	// and 6).
	if err := connector.CheckRequireKnownAuthor(s.Name, s.ResolveAuthor, s.RequireKnownAuthor, hasResolver); err != nil {
		return err
	}
	if s.Priority != nil && !connector.ValidPriority(*s.Priority) {
		return fmt.Errorf("subscription %q: priority %d is outside the 0..10 scale", s.Name, *s.Priority)
	}
	if len(s.Guilds) == 0 && len(s.Channels) == 0 {
		// ADR 0054 d5: the guild/channel set is the declaration. Without one
		// the subscription would listen to every guild and channel the bot can
		// see, which is the opposite of a declaration.
		return fmt.Errorf("subscription %q: declare at least one guild or channel; otherwise it listens everywhere", s.Name)
	}
	for _, g := range s.Guilds {
		if strings.TrimSpace(g) == "" {
			// ADR 0054 d5: a scope entry IS the declaration. A blank one is
			// what an unset env var yields, and covers() compares ids exactly,
			// so it would match every message with an empty guild id — every
			// direct message — which is the opposite of a declaration.
			return fmt.Errorf("subscription %q: guild ids must not be blank; a blank entry would match every guild (an unset env var produces one)", s.Name)
		}
	}
	for _, ch := range s.Channels {
		if strings.TrimSpace(ch) == "" {
			return fmt.Errorf("subscription %q: channel ids must not be blank; a blank entry would match every channel", s.Name)
		}
	}

	intent := s.Intent
	if intent == "" {
		intent = IntentSpawn
	}
	if intent != IntentSpawn {
		return fmt.Errorf("subscription %q: intent %q is declared but not served by the gateway binding", s.Name, intent)
	}
	for _, k := range s.Events {
		switch k {
		case EventMessageCreate:
		default:
			return fmt.Errorf("subscription %q: unknown event kind %q", s.Name, k)
		}
	}
	return nil
}

// threadThoughtID names the thought carrying one Discord thread. It is derived
// from the thread's identity alone — the subscription, the guild, the PARENT
// channel and the thread id — so every message of one conversation maps to the
// same thought without a timestamp or a random part, and a redelivery that
// slipped past the seen-set collides on the queue rather than opening a second
// conversation. The message id is deliberately NOT an ingredient: two messages
// in one thread must reach one thought.
func threadThoughtID(subName, guild, parent, thread string) string {
	sum := sha256.Sum256([]byte(threadKey(subName, guild, parent, thread)))
	return fmt.Sprintf("discord-%s-%x", subName, sum[:8])
}

// messageResponder is the slice of the queue the conversation wiring needs in
// order to push a later message into a thought that is waiting for one. It is a
// NARROW LOCAL interface rather than a widening of thought.ThoughtSystem (ADR
// 0054 d1): the connector asserts it on the injected system and falls back to
// routing when the system does not implement it.
type messageResponder interface {
	Respond(id, msg string) error
}

// awaitingCloser is the slice of the queue the /end entry point needs in order
// to close the thought a thread was carrying. CloseAwaiting is the queue's own
// door (it refuses a blank source); this connector does not use Cancel.
type awaitingCloser interface {
	CloseAwaiting(id, source string) error
}

// enqueueEvent turns one stimulus from one conversation into the thought that
// carries that conversation. The thread the message arrived in decides which
// thought that is (NAVI-726): the first message of a thread opens a new
// conversation thought and records the mapping, a later message is delivered
// into the thought the mapping names, and a thread whose row was closed by /end
// starts a fresh conversation.
//
// ErrDuplicateID is reported to the caller so a redelivery that slipped past
// the seen-set can be treated as handled.
func (c *Connector) enqueueEvent(ctx context.Context, deps connector.Deps, sub Subscription, kind EventKind, ev inboundEvent, now time.Time) error {
	prompt := strings.TrimSpace(sub.Prompt)
	if prompt == "" {
		if ev.Content != "" {
			prompt = fmt.Sprintf("Discord %s in %s from %s: %s", kind, ev.where(), ev.Author, ev.Content)
		} else {
			prompt = fmt.Sprintf("Discord %s in %s", kind, ev.where())
		}
	}
	actor := sub.Principal
	if actor.IsZero() {
		ref, err := principal.New(principal.KindConnector, "discord")
		if err != nil {
			return fmt.Errorf("discord: default service principal: %w", err)
		}
		actor = ref
	}
	// Who caused this event (ADR 0068): the author's snowflake is the EVIDENCE
	// the navi resolves against its trust directory. A subscription that does
	// not resolve authors keeps the declared service principal, and a message
	// whose author the gateway did not name resolves to nothing.
	att := connector.AttributeAuthor(ctx, deps, connector.AuthorRequest{
		Resolve:      sub.ResolveAuthor,
		RequireKnown: sub.RequireKnownAuthor,
		Service:      actor,
		Identity: connector.ExternalIdentity{
			Provider: "discord",
			Subject:  ev.AuthorID,
			Display:  ev.Author,
		},
		Transport: "discord",
		Channel:   connector.ChannelConnector,
		At:        now,
	})
	if att.Drop {
		// A subscription that requires a known author drops an unlinked one
		// rather than attributing it to the connector. Returning nil marks the
		// event HANDLED: a missing link is an operator's omission, not a
		// transient failure, so retrying it every redelivery would only spam.
		//
		// The drop is decided BEFORE the thread lookup below, so it applies
		// alike to an event that would OPEN a conversation and to one that
		// would CONTINUE an already-open one (NAVI-942): RequireKnownAuthor is
		// declared for a shared channel where every speaker is expected to be
		// linked, and an unlinked speaker is refused rather than delivered into
		// a linked person's conversation. The conversation still keeps the
		// principal that opened it either way — a continuation is never
		// re-attributed — so this narrows no attribution, only what reaches the
		// queue.
		return nil
	}
	base := threadThoughtID(sub.Name, ev.Guild, ev.ParentChannel, ev.ThreadID)
	row, known := c.threads.threadThought(sub.Name, ev.Guild, ev.ParentChannel, ev.ThreadID)
	if known && row.Status == threadOpen && row.ThoughtID != "" {
		switch err := c.continueThread(deps, row.ThoughtID, prompt); {
		case err == nil:
			return nil
		case errors.Is(err, errStaleThread):
			// The row names a thought that is terminal or gone: the
			// conversation is over, but the row was never closed, so close it
			// and fall through to a FRESH conversation below. Delivering into
			// the dead thought could only fail, and a failure here would leave
			// the event unmarked and every later message retrying the same
			// grave.
			c.threads.closeThreadThought(sub.Name, ev.Guild, ev.ParentChannel, ev.ThreadID, now)
		default:
			return err
		}
	}
	// A thread the store has never seen OPENS a conversation; a thread whose row
	// was closed — by /end, or because the thought it named is no longer live —
	// REOPENS one. The reopened id is derived from the
	// opening message, so it is deterministic per message: a redelivery of that
	// same message collides, while a genuinely second conversation in the same
	// thread does not collide with the first.
	id := base
	if known {
		id = base + "-" + ev.ID
	}
	t := &thought.Thought{
		ID:     id,
		Prompt: prompt,
		// Discord states no per-message priority, so the subscription's hint is
		// the whole signal (ADR 0035 decision 5). Advisory: the triaging
		// thought may revise it once it has seen the queue.
		Priority: connector.ResolvePriority(sub.Priority),
		Context:  ev.contextText(),
		Status:   thought.ThoughtPending,
		// Origin is the verified principal that CAUSED this thought (ADR 0022
		// decision 2, ADR 0068 decision 5): the resolved human on a link hit,
		// else the subscription's declared service principal. Leaving it zero
		// made the navi credit ITSELF with what a person did (ADR 0068
		// decision 10).
		Origin:     att.Origin,
		OriginInfo: att.Info,
		CreatedAt:  now.UTC(),
		UpdatedAt:  now.UTC(),
		Metadata: map[string]string{
			"connector":    "discord",
			"subscription": sub.Name,
			"event":        string(kind),
			"guild":        ev.Guild,
			"channel":      ev.Channel,
			"event_id":     ev.ID,
			"author":       ev.Author,
			"principal":    att.Origin.String(),
			// The role is what makes the queue treat this as a foreground
			// conversation (ADR 0050 decisions 1 and 9) — normalized to
			// Foreground at the creation door — and what lets a later message
			// be delivered as an answer rather than a second spawn.
			thought.MetadataRole: thought.RoleConversation,
		},
	}
	if !att.Author.IsZero() {
		// The resolved author, present ONLY on a link hit: its absence is what
		// tells a reader the thought fell back to the service principal (ADR
		// 0068 decision 5).
		t.Metadata[connector.MetadataAuthorPrincipal] = att.Author.String()
	}
	if err := deps.ThoughtSystem.Enqueue(t); err != nil {
		return err
	}
	c.threads.putThreadThought(sub.Name, ev.Guild, ev.ParentChannel, ev.ThreadID, t.ID, now)
	return nil
}

// errStaleThread reports that the thought a thread row names is terminal or
// gone, so the row no longer describes a live conversation. enqueueEvent
// catches it, closes the row, and opens a fresh conversation.
var errStaleThread = errors.New("discord: thread names a thought that is no longer live")

// continueThread delivers a later message of a thread into the thought that
// carries it: an ANSWER when that thought is awaiting input (Respond), a ROUTED
// message in any other live state (RouteMessage, which delivers by lifecycle).
// A system that implements neither is not something to panic on — the message
// is routed, which is the pre-NAVI-726 behaviour, and the degradation is logged.
//
// A mapped thought that is terminal (complete, failed, cancelled) or gone is
// NOT continued: no delivery into it can succeed, and the message would be
// stranded. errStaleThread says so, and the caller opens a fresh conversation.
func (c *Connector) continueThread(deps connector.Deps, thoughtID, prompt string) error {
	t, err := deps.ThoughtSystem.GetThought(thoughtID)
	if err != nil || t == nil || terminalThoughtStatus(t.Status) {
		if deps.Log != nil {
			deps.Log.Warn("discord: thread names a thought that is no longer live; opening a fresh conversation", "thought_id", thoughtID)
		}
		return errStaleThread
	}
	if responder, ok := deps.ThoughtSystem.(messageResponder); ok {
		if t.Status == thought.ThoughtAwaitingInput {
			return responder.Respond(thoughtID, prompt)
		}
		return deps.ThoughtSystem.RouteMessage(thoughtID, prompt)
	}
	if deps.Log != nil {
		deps.Log.Warn("discord: thought system cannot answer a conversation; routing instead", "thought_id", thoughtID)
	}
	return deps.ThoughtSystem.RouteMessage(thoughtID, prompt)
}

// ── the persisted seen-set (ADR 0023 decision 5) ────────────────────────

// seenStore dedupes redelivered messages. With a state store it is a SQLite
// table shared with the navi's session DB (the cron connector's pattern);
// without one it is an in-memory set, and a restart then forgets what it has
// seen — the deterministic thought id is the backstop.
//
// There is deliberately NO watermark table, unlike the GitHub connector's
// store. A watermark bounds a POLL: it records how far a window has been read
// so the next cycle re-reads from there instead of from a fixed lookback. The
// gateway has no poll window — a dispatch arrives once, addressed to the
// connection that is open — so there is nothing to re-read and no cursor to
// keep. A dropped connection loses whatever arrived while it was down; that gap
// is a property of the transport (ADR 0054 open question 1), not something a
// watermark could cover, because Discord keeps no server-side window for this
// session to resume from.
type seenStore struct {
	db  *sql.DB
	mu  sync.Mutex
	mem map[string]struct{}
}

func newSeenStore(db *sql.DB) (*seenStore, error) {
	s := &seenStore{db: db, mem: map[string]struct{}{}}
	if db != nil {
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS discord_seen_events (
			subscription TEXT NOT NULL,
			event_id TEXT NOT NULL,
			seen_at DATETIME NOT NULL,
			PRIMARY KEY (subscription, event_id)
		)`); err != nil {
			return nil, fmt.Errorf("discord: create discord_seen_events: %w", err)
		}
	}
	return s, nil
}

// has reports whether this subscription has already handled an event id. A
// read failure reports false: an unreadable seen-set means the deterministic
// thought id has to do the deduping, not that the event should be dropped.
func (s *seenStore) has(sub, id string) bool {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.mem[sub+"\x00"+id]
		return ok
	}
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM discord_seen_events WHERE subscription = ? AND event_id = ?`, sub, id).Scan(&one)
	return err == nil
}

// mark records an event as handled. A write failure is not fatal: the event's
// deterministic thought id still collides on the queue, so the worst case is a
// repeat that is refused rather than a duplicate thought.
func (s *seenStore) mark(sub, id string, at time.Time) {
	if s.db == nil {
		s.mu.Lock()
		s.mem[sub+"\x00"+id] = struct{}{}
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(`INSERT OR IGNORE INTO discord_seen_events (subscription, event_id, seen_at) VALUES (?, ?, ?)`,
		sub, id, at.UTC().Format(time.RFC3339Nano))
}

// errNoThoughtSystem is the composition error Start reports when subscriptions
// are declared but the navi supplied nothing to enqueue into.
var errNoThoughtSystem = errors.New("discord: inbound subscriptions require a thought system")
