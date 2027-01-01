package huly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the Huly connector's inbound half (ADR 0023): the build-time
// subscription declaration and the poll loop that turns a declared event into a
// thought. It is the other half of ADR 0014's bidirectional connector — the
// egress half lives in huly.go.
//
// The governing decisions are ADR 0023's:
//
//   - Subscriptions are build-time declarations; runtime may narrow, never add.
//   - Delivery transport is a per-connector binding. Polling is the first
//     binding because it needs no public reachability (ADR 0023 d4); the
//     webhook binding lands on ADR 0029's seam.
//   - Idempotency is explicit and persisted: a redelivered event must not spawn
//     a second thought (ADR 0023 d5).
//   - The inbound loop consumes the SAME client the egress tools use (ADR 0023
//     d6).
//
// # The pick-up path
//
// `issue_assigned` is the path ADR 0031's claim model rests on: a human assigns
// an issue to this navi's Huly user and the navi picks it up. "This navi's Huly
// user" is the Person document the account resolves to — the id an issue's
// `assignee` references, which is neither the account uuid nor the social id
// (see lookupPersonID).

// DefaultPollInterval is how often a subscription polls when the connector does
// not declare one. It is deliberately unhurried: polling is the reachability-free
// binding, not a low-latency one.
const DefaultPollInterval = 60 * time.Second

// EventKind is a declared inbound event kind (ADR 0023 decision 1). Only the
// kinds a subscription names are ever polled; runtime cannot add one.
type EventKind string

const (
	// EventIssueAssigned fires for an issue assigned to this navi's Huly user —
	// the pick-up path.
	EventIssueAssigned EventKind = "issue_assigned"
	// EventIssueMentioned fires for a comment that mentions this navi's Huly
	// user.
	EventIssueMentioned EventKind = "issue_mentioned"
	// EventIssueStatusChanged fires when an issue the navi owns moves status.
	EventIssueStatusChanged EventKind = "issue_status_changed"
	// EventCommentOnMyIssue fires for a comment on an issue assigned to the
	// navi.
	EventCommentOnMyIssue EventKind = "comment_on_my_issue"
	// EventChatMessage fires for a message posted in a Huly chat channel that
	// mentions this navi's Huly user, or — a subscription may narrow it to a
	// channel — for any message in that channel. It is the chat half of the
	// inbound (NAVI-1030): the same subscription shape as the issue-assigned
	// inbound, with the same durable seen-set (ADR 0023 decision 5).
	EventChatMessage EventKind = "chat_message"
)

// Intent is what an inbound event does to the queue (ADR 0023 decision 8). It
// reuses the lifecycle vocabulary rather than inventing one; this binding
// implements spawn, and refuses a declaration it cannot serve rather than
// silently dropping the event.
type Intent string

const (
	// IntentSpawn queues a new thought.
	IntentSpawn Intent = "spawn"
	// IntentAttach attaches an event to an in-flight thought.
	IntentAttach Intent = "attach"
	// IntentSteer steers a running thought.
	IntentSteer Intent = "steer"
)

// Subscription is one build-time inbound declaration (ADR 0023 decisions 1-2).
// It is declared where the connector is composed, visible in main.go the way
// egress tools are.
type Subscription struct {
	// Name uniquely identifies the subscription (also the dedupe key scope).
	Name string
	// Project is the project identifier (e.g. "NAVI") whose issues the
	// assignment and status-change kinds poll. Empty = every project. A
	// mention or comment kind is not project-scoped by this binding: a mention
	// is a mention wherever it lands.
	Project string
	// Channel narrows the `chat_message` kind to one Huly chat channel (a name
	// or id). Empty = every channel the navi can read. A mention or comment
	// kind ignores it. The name is resolved at Start and again per poll, so a
	// subscription naming a channel that does not exist fails loudly rather
	// than silently delivering nothing.
	Channel string
	// Events are the event kinds to poll. Empty = no events (a no-op).
	Events []EventKind
	// Intent is what an event does to the queue. Empty = IntentSpawn.
	Intent Intent
	// Principal is the service principal the resulting thought acts as
	// (ADR 0023 decision 2, ADR 0021 decision 10). The zero Ref selects the
	// connector's own principal, connector:huly. Declare navi:<name> for work
	// that must act as the navi itself.
	Principal principal.Ref
	// Prompt is the thought prompt for an event. Empty = a generated prompt.
	Prompt string
	// Priority is an ADVISORY priority hint for the thoughts this
	// subscription spawns (ADR 0035 decision 5, ADR 0036 decision 2). Nil
	// (unset) lands at connector.DefaultPriority; a value is used verbatim,
	// including a deliberate 0 for the urgent band. An issue's OWN priority
	// wins over this hint when Huly states one — the hint is the fallback for
	// events that carry no priority of their own (a mention, a comment). A
	// hint is a starting position, not a verdict: only the running thought
	// can see the queue and revise it.
	Priority connector.PriorityHint
	// ResolveAuthor declares that this subscription RESOLVES the author of
	// each inbound event to a principal through the navi's trust directory
	// (ADR 0068 decisions 3-4). It is a build-time declaration, off by default:
	// absent it, the thought acts as the declared service principal exactly as
	// it did before the seam existed. A runtime setting may narrow this and may
	// never add one (ADR 0023 decision 1).
	//
	// NOTE: only a COMMENT-derived event carries an author at all. An
	// issue-derived event (`issue_assigned`, `issue_status_changed`) has no
	// author on the wire, so it resolves to nothing and keeps the declared
	// service principal (ADR 0068 decision 6).
	ResolveAuthor bool
	// RequireKnownAuthor makes a resolution MISS drop the event instead of
	// falling back to the declared service principal (ADR 0068 decision 6). It
	// is ignored unless ResolveAuthor is set. On an issue-derived event — which
	// carries no author — it would drop every event, so declare it only on a
	// comment-only subscription.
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

// inboundEvent is one polled stimulus, normalized across event kinds.
type inboundEvent struct {
	Kind       EventKind
	ID         string
	IssueID    string
	Identifier string
	Title      string
	Body       string
	// Author is the comment's `createdBy` — the author's SOCIAL id, the only
	// author fact an inbound event carries. It is the self-write filter's key and
	// the display the prompt and metadata show; it is NOT the stable account id a
	// Huly link is keyed on (see AuthorID).
	Author string
	// AuthorID is the author's STABLE Huly account id — the contact Person
	// document `_id` the social id is attached to — which is the subject half
	// of a `huly:<Person id>` link (ADR 0068 decision 1, NAVI-943). It is empty
	// for an issue-derived event (which carries no author at all) and for a
	// comment whose social id resolves to no Person, and an empty subject is what
	// the seam reads as "no account" (ExternalIdentity.IsZero).
	AuthorID string
	Status   string
	// Channel is the NAME of the Huly chat channel a `chat_message` event came
	// from (empty for every other kind); ChannelID is its document id. Both are
	// on the thought's metadata so the running thought can reply to the right
	// channel.
	Channel   string
	ChannelID string
	// ThreadID is the parent message id of a chat thread reply, so the thought
	// can reply in the same thread rather than start a new one. Empty for a
	// top-level channel message and for every non-chat kind.
	ThreadID string
	// Priority is the ISSUE's own priority name (Huly's scale), when the
	// event came from an issue. Empty for an event that has none (a mention
	// or a comment), so the subscription's hint is the fallback.
	Priority string
}

// dedupeKey is the event identity the seen-set is keyed on (ADR 0023 decision
// 5). A status change includes the new status, so A→B and B→C are two events
// while a replay of the same change is one.
func (e inboundEvent) dedupeKey() string {
	switch e.Kind {
	case EventIssueAssigned:
		return "assigned:" + e.IssueID
	case EventIssueStatusChanged:
		return "status:" + e.IssueID + ":" + e.Status
	case EventIssueMentioned:
		return "mention:" + e.ID
	case EventCommentOnMyIssue:
		return "comment:" + e.ID
	case EventChatMessage:
		return "chat:" + e.ID
	default:
		return string(e.Kind) + ":" + e.ID
	}
}

func (e inboundEvent) contextText() string {
	var b strings.Builder
	if e.Identifier != "" {
		fmt.Fprintf(&b, "issue: %s\n", e.Identifier)
	}
	if e.Title != "" {
		fmt.Fprintf(&b, "title: %s\n", e.Title)
	}
	if e.Channel != "" {
		fmt.Fprintf(&b, "channel: %s\n", e.Channel)
	} else if e.ChannelID != "" {
		fmt.Fprintf(&b, "channel: %s\n", e.ChannelID)
	}
	if e.Kind == EventChatMessage {
		fmt.Fprintf(&b, "message: %s\n", e.ID)
	}
	if e.ThreadID != "" {
		fmt.Fprintf(&b, "thread: %s\n", e.ThreadID)
	}
	if e.Status != "" {
		fmt.Fprintf(&b, "status: %s\n", e.Status)
	}
	if e.Author != "" {
		fmt.Fprintf(&b, "author: %s\n", e.Author)
	}
	if e.Body != "" {
		fmt.Fprintf(&b, "\n%s", e.Body)
	}
	return strings.TrimSpace(b.String())
}

// validateSubscription rejects a declaration this binding cannot serve, at
// composition time rather than by silently dropping events at runtime.
func validateSubscription(s Subscription, hasResolver bool) error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("subscription requires a name")
	}
	// A subscription that requires a known author but has no resolver to answer
	// with would drop every event: refused at composition (ADR 0068 decisions 4
	// and 6). It is doubly wrong for Huly, where an issue-derived event carries
	// no author at all and would be dropped even WITH a resolver.
	if err := connector.CheckRequireKnownAuthor(s.Name, s.ResolveAuthor, s.RequireKnownAuthor, hasResolver); err != nil {
		return err
	}
	if s.Priority != nil && !connector.ValidPriority(*s.Priority) {
		return fmt.Errorf("subscription %q: priority %d is outside the 0..10 scale", s.Name, *s.Priority)
	}
	intent := s.Intent
	if intent == "" {
		intent = IntentSpawn
	}
	if intent != IntentSpawn {
		return fmt.Errorf("subscription %q: intent %q is declared but not served by the polling binding", s.Name, intent)
	}
	for _, k := range s.Events {
		switch k {
		case EventIssueAssigned, EventIssueMentioned, EventIssueStatusChanged, EventCommentOnMyIssue, EventChatMessage:
		default:
			return fmt.Errorf("subscription %q: unknown event kind %q", s.Name, k)
		}
	}
	return nil
}

// startInbound validates the declared subscriptions and, when there are any,
// launches the poll loop bound to the navi's thought system. A declaration the
// binding cannot serve fails Start (and thus the navi's run), so a
// misconfiguration is visible at composition rather than as missing work.
func (c *Connector) startInbound(ctx context.Context, deps connector.Deps, seen *seenStore, interval time.Duration) error {
	if len(c.cfg.Subscriptions) == 0 {
		return nil
	}
	if deps.ThoughtSystem == nil {
		return fmt.Errorf("huly: inbound subscriptions require a thought system")
	}
	names := map[string]bool{}
	for _, s := range c.cfg.Subscriptions {
		if names[s.Name] {
			return fmt.Errorf("huly: duplicate subscription %q", s.Name)
		}
		names[s.Name] = true
		if err := validateSubscription(s, deps.Identity != nil); err != nil {
			return fmt.Errorf("huly: %w", err)
		}
	}
	// An account with no Person record has no "my issues" to poll; surface it
	// once rather than as a silent no-op every cycle.
	if cl, err := c.live.Get(); err == nil {
		if pid, _ := cl.myPersonID(ctx); pid == "" && deps.Log != nil {
			deps.Log.Warn("huly: the account has no Person record; inbound has no \"my issues\" to poll")
		}
		// A subscription narrowed to a channel that does not exist would
		// silently deliver nothing (or fail every poll); resolve it ONCE here so
		// a typo is visible at Start rather than as missing work.
		for _, s := range c.cfg.Subscriptions {
			if ref := strings.TrimSpace(s.Channel); ref != "" && s.declares(EventChatMessage) {
				if _, _, cerr := cl.findChannel(ctx, ref); cerr != nil {
					return fmt.Errorf("huly: subscription %q: %w", s.Name, cerr)
				}
			}
		}
	}
	pollCtx, cancel := context.WithCancel(ctx)
	c.pollCancel = cancel
	c.pollWG.Add(1)
	go func() {
		defer c.pollWG.Done()
		c.pollLoop(pollCtx, deps, seen, interval)
	}()
	return nil
}

// wireInbound builds the inbound seen store and wires it, and the self-write
// suppression window and clocks, onto the client the egress tools will use. It
// runs BEFORE the client is published, so the published client is never mutated
// and a wiring failure publishes nothing. It is called only when the config
// declares an inbound half (len(Subscriptions) > 0): an egress-only connector
// wires nothing — no tables, no warning, no self-write records (NAVI-692).
func (c *Connector) wireInbound(client *Client, deps connector.Deps) (*seenStore, time.Duration, error) {
	seen, err := newSeenStore(c.stateDB)
	if err != nil {
		return nil, 0, err
	}
	if c.stateDB == nil && deps.Log != nil {
		deps.Log.Warn("huly: inbound dedupe and poll watermark are in-memory only; a restart may replay a redelivery (wire WithStateStore)")
	}
	interval := c.cfg.PollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	// The inbound half and the egress tools share one seen store: the tools
	// record what they wrote, the poll reads it back to drop the echo of the
	// navi's own write (NAVI-692).
	client.selfStatus = seen
	client.selfWindow = selfStatusWindow(interval)
	client.now = c.clock
	if deps.Log != nil {
		client.warn = deps.Log.Warn
	}
	return seen, interval, nil
}

// pollLoop polls immediately, then on the interval, until ctx is cancelled.
func (c *Connector) pollLoop(ctx context.Context, deps connector.Deps, seen *seenStore, interval time.Duration) {
	c.pollOnce(ctx, deps, seen, interval)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.pollOnce(ctx, deps, seen, interval)
		}
	}
}

// pollOnce runs one poll over every declared subscription.
//
// The watermark advances per subscription only when that subscription's whole
// cycle succeeded: a failed fetch or enqueue leaves it in place, so the next
// poll re-reads the same window and a transient failure does not drop it (a
// failed event is not marked seen either, so it is retried). interval is the
// fallback lookback for a subscription that has never polled successfully — a
// first run, or a restart whose persisted watermark is absent — so downtime
// longer than one interval is recovered from the stored watermark, not lost.
func (c *Connector) pollOnce(ctx context.Context, deps connector.Deps, seen *seenStore, interval time.Duration) {
	now := c.clock()
	cl, err := c.live.Get()
	if err != nil {
		return // not serving; the loop stops when the connector stops
	}
	sess, err := cl.session(ctx)
	if err != nil {
		return // reported at start; the next poll retries
	}
	personID, self := sess.personID, sess.socialID
	if personID == "" {
		return // reported at start; nothing to poll
	}
	for _, sub := range c.cfg.Subscriptions {
		since := seen.watermark(sub.Name, now.Add(-interval))
		events, perr := c.pollSubscription(ctx, deps, cl, seen, sub, personID, since)
		if perr != nil {
			if deps.Log != nil {
				deps.Log.Warn("huly: poll failed", "subscription", sub.Name, "err", perr.Error())
			}
			continue
		}
		ok := true
		for _, ev := range events {
			if !sub.declares(ev.Kind) {
				continue
			}
			if self != "" && ev.Author == self {
				continue // the navi's own egress cannot re-enter as an event
			}
			key := ev.dedupeKey()
			if seen.has(sub.Name, key) {
				continue
			}
			if eerr := c.enqueueEvent(ctx, deps, sub, ev, now); eerr != nil {
				if errors.Is(eerr, thought.ErrDuplicateID) {
					// The deterministic thought id already exists: the seen-set was
					// lost but the queue survived, so the event has been handled.
					// Mark it seen rather than retrying it every poll.
					seen.mark(sub.Name, key, now)
					continue
				}
				ok = false
				if deps.Log != nil {
					deps.Log.Error("huly: enqueue failed", "subscription", sub.Name, "event", string(ev.Kind), "err", eerr.Error())
				}
				continue // not marked seen: retried next poll
			}
			seen.mark(sub.Name, key, now)
		}
		if ok {
			seen.setWatermark(sub.Name, now)
			// The marker is recorded only for a poll that completed without an
			// enqueue failure, exactly like the watermark: a failed cycle stays
			// unseeded, so the next one seeds the baseline it did not finish
			// reading in full. A failed write is warned and otherwise ignored
			// (setWatermark above ignores its own for the same reason).
			if merr := seen.recordBaselineSeeded(sub.Name, now); merr != nil && deps.Log != nil {
				deps.Log.Warn("huly: recording the cold-start marker failed; the next poll re-seeds the baseline", "subscription", sub.Name, "err", merr.Error())
			}
		}
	}
}

// pollSubscription fetches the events of one subscription. Assigned issues are
// polled once per subscription because they feed three kinds: a first sighting
// is an assignment, a changed status is a status change, and the set is what
// "my issue" means for a comment.
// An issue's description is fetched only when the subscription declares the
// kind the event it feeds will carry, and a read that fails degrades the event
// to a body-less one and is logged: a description is never worth a failed poll,
// and never worth holding the watermark back.
func (c *Connector) pollSubscription(ctx context.Context, deps connector.Deps, cl *Client, seen *seenStore, sub Subscription, personID string, since time.Time) ([]inboundEvent, error) {
	var out []inboundEvent

	issues, err := cl.listAssignedIssues(ctx, personID, sub.Project)
	if err != nil {
		return nil, err
	}
	mine := make(map[string]bool, len(issues))
	// done records the assigned issues whose observed status is terminal
	// (Done/Canceled): a comment on one is not work either (NAVI-732), the same
	// rule noOpStatus applies to the assignment and status-change paths.
	done := make(map[string]bool, len(issues))
	// refs carries each assigned issue's display identity, so a comment-derived
	// event can name the issue it sits on (NAVI-717) without a second RPC: the
	// poll already holds every assigned issue document here. A comment on an
	// issue OUTSIDE this set (a mention on someone else's issue) misses the map,
	// and the zero value degrades the event exactly as before rather than
	// costing a lookup or dropping the notification.
	refs := make(map[string]commentIssueRef, len(issues))
	// A cold start SEEDS the baseline instead of replaying it (NAVI-711): with no
	// baseline every assigned issue looks like a first sighting, so a fresh
	// database enqueued one assignment thought per assigned issue. Whether this
	// subscription has been seeded is a PERSISTED per-subscription marker, not an
	// inference from an empty status table — the status table is also written by
	// the navi's own egress tools, so emptiness cannot tell a cold start from a
	// warm store whose statuses were all written elsewhere. It is decided ONCE,
	// here, before the loop: evaluated per issue, the first issue would seed the
	// table and issues 2..N would still emit.
	seeded, serr := seen.baselineSeeded(sub.Name)
	if serr != nil && deps.Log != nil {
		deps.Log.Warn("huly: reading the cold-start marker failed; treating this subscription as unseeded", "subscription", sub.Name, "err", serr.Error())
	}
	seed := !seeded
	for _, is := range issues {
		id := stringField(is, "_id")
		mine[id] = true
		status := stringField(is, "status")
		if noOpStatus(status) {
			done[id] = true
		}
		// Recorded BEFORE the seed-mode continue, so a seeded poll still knows
		// each issue's identity for the comments it may later emit.
		refs[id] = commentIssueRef{
			Identifier: stringField(is, "identifier"),
			Title:      stringField(is, "title"),
			Status:     status,
		}
		if seed {
			// Seed mode: record the baseline and emit NOTHING — no description
			// read, no event — so a later reopen reads as a transition rather
			// than a first sighting.
			seen.setStatus(id, status, c.clock())
			continue
		}
		prev, known := seen.statusOf(id)
		if noOpStatus(status) {
			// Done/Canceled is not work: emit neither the assignment nor the
			// status change, but STILL record the status so a later reopen is a
			// transition rather than a first sighting.
			seen.setStatus(id, status, c.clock())
			// A terminal status is also a place a pending self-write can land: the
			// echo must be CONSUMED here even though no event is emitted, or the
			// record survives and can suppress a later human move to its recorded
			// destination (NAVI-692). Best-effort: a failure is warned and the
			// no-op still drops nothing that was owed — there is no event to emit
			// either way, so the result of the match is deliberately ignored.
			//
			// The record's endpoints are read FIRST, because consuming it
			// deletes/invalidates the row. A pending self-write explains this
			// poll only when BOTH of its endpoints match the transition the poll
			// held: its start must be the baseline the poll held AND its
			// destination must be the status observed now. A pending record with
			// a different start or a different destination cannot explain the
			// move — the egress tool re-adopted a read the poll never saw, or
			// wrote somewhere else — so the transition observed here is someone
			// else's and must be emitted, not swallowed.
			//
			// With NO pending record there is nothing to consume and the status
			// is a terminal no-op (Done/Canceled is not work): nothing is
			// emitted. The emit below is only ever for a pending self-write that
			// cannot account for the observed move.
			// Emitting is the safe side to fail on: a change wrongly dropped is a
			// lost event (NAVI-692), while a change wrongly emitted is only a
			// duplicate (NAVI-711).
			from, to, pending := cl.pendingSelfWrite(id)
			if _, cerr := cl.consumeSelfTransition(id, prev, status); cerr != nil && deps.Log != nil {
				deps.Log.Warn("huly: self-write invalidation failed on a no-op status; emitting the change", "err", cerr.Error())
			}
			if known && prev != status && pending && !(from == prev && to == status) {
				// The fetch is gated on the subscription declaring the kind the
				// event will carry: a comment-only subscription must not pay a
				// collaborator RPC for a description pollOnce's kind filter would
				// drop anyway.
				body := ""
				if sub.declares(EventIssueStatusChanged) {
					body = c.readIssueDescription(ctx, deps, cl, sub, id, is)
				}
				out = append(out, issueEvent(EventIssueStatusChanged, is, body))
			}
			continue
		}
		if !known {
			seen.setStatus(id, status, c.clock())
			// The fetch is gated on the subscription declaring the kind the
			// event will carry: a comment-only subscription must not pay a
			// collaborator RPC for a description pollOnce's kind filter would
			// drop anyway.
			body := ""
			if sub.declares(EventIssueAssigned) {
				body = c.readIssueDescription(ctx, deps, cl, sub, id, is)
			}
			out = append(out, issueEvent(EventIssueAssigned, is, body))
			continue
		}
		if prev != status {
			// The baseline moves either way: the suppression below drops the
			// echo of a status THIS navi wrote, and a baseline left stale would
			// make the echo reappear on every later poll (NAVI-692).
			//
			// The invalidating DELETE is best-effort, not a guarantee: one that
			// fails is only warned, so a surviving record can still match a later
			// HUMAN move to its recorded destination inside the window and
			// suppress that thought.
			seen.setStatus(id, status, c.clock())
			// A failed consumption is warned and the change is EMITTED: a
			// consumption that could not be decided has not been shown to be
			// the echo of this navi's own write, and a change wrongly dropped
			// is a lost event (NAVI-692).
			matched, err := cl.consumeSelfTransition(id, prev, status)
			if err != nil && deps.Log != nil {
				deps.Log.Warn("huly: self-write invalidation failed; emitting the change", "err", err)
			}
			if matched {
				continue
			}
			// The fetch is gated on the subscription declaring the kind the
			// event will carry: a comment-only subscription must not pay a
			// collaborator RPC for a description pollOnce's kind filter would
			// drop anyway.
			body := ""
			if sub.declares(EventIssueStatusChanged) {
				body = c.readIssueDescription(ctx, deps, cl, sub, id, is)
			}
			out = append(out, issueEvent(EventIssueStatusChanged, is, body))
		} else if err := cl.invalidateSelfStatus(id, status); err != nil && deps.Log != nil {
			// Warn and continue: an invalidating DELETE that fails leaves the record in
			// place, and a surviving record can still match a later HUMAN move to its
			// recorded destination inside the window, suppressing that thought.
			deps.Log.Warn("huly: self-write invalidate failed", "err", err)
		}
	}

	// The ChatMessage window, read ONCE for both the comment and the chat kinds:
	// an issue comment, a channel message and a thread reply are all
	// `chunter:class:ChatMessage` (ThreadMessage extends it, and find-all
	// returns subclasses) and the server cannot filter on the parent's class, so
	// each document is classified here by its `space` — a CHAT-side message's
	// space is a Channel or a DirectMessage, an issue comment's is the project's.
	needsComments := sub.declares(EventIssueMentioned) || sub.declares(EventCommentOnMyIssue)
	needsChat := sub.declares(EventChatMessage)
	var comments []map[string]any
	var chatByMsg, chanLabels map[string]string
	if needsComments || needsChat {
		var err error
		comments, err = cl.listCommentsSince(ctx, since)
		if err != nil {
			return nil, err
		}
		chatByMsg, chanLabels, err = cl.chatChannels(ctx, comments)
		if err != nil {
			return nil, err
		}
	}
	if needsComments {
		for _, cm := range comments {
			// A CHAT-side message is not an issue comment: letting one into this
			// loop would make a channel message matching a person id enqueue an
			// issue "mention" thought with no issue on it (or with the channel's
			// id as its "issue").
			if chatByMsg[stringField(cm, "_id")] != "" {
				continue
			}
			raw := stringField(cm, "message")
			text := proseMirrorText(raw)
			author := stringField(cm, "createdBy")
			issueID := stringField(cm, "attachedTo")

			// ONE comment is ONE event, however many declared kinds describe
			// it. A comment that both mentions the navi and sits on an issue
			// assigned to it matches two kinds, and emitting both spawned two
			// thoughts for one stimulus (NAVI-585) — the dedupe keys and the
			// deterministic thought ids are per-KIND, so neither idempotency
			// layer could collapse them.
			//
			// The kinds are precedence-ordered, most specific first: a mention
			// is the sharper signal, and "a comment on my issue" is the weaker
			// description of the same thing. The first match wins, so exactly
			// one event is emitted and the two layers agree by construction.
			// Precedence only chooses between kinds that BOTH match, so a
			// subscription declaring one of them is unaffected.
			// A comment on an issue that is already Done/Canceled is the echo
			// of the work closing — the operator's "merged → PR #N" report is
			// the everyday case (NAVI-732: 49 of 50 comment thoughts on a
			// Done issue were no-ops). The assignment and status-change paths
			// already drop terminal statuses via noOpStatus; the comment path
			// must too, or every close-out comment costs a triage thought that
			// can only conclude "nothing to do".
			if done[issueID] {
				continue
			}
			var kind EventKind
			switch {
			case sub.declares(EventIssueMentioned) && mentionsPerson(raw, personID):
				kind = EventIssueMentioned
			case sub.declares(EventCommentOnMyIssue) && mine[issueID]:
				kind = EventCommentOnMyIssue
			default:
				continue
			}
			// The stable account id a Huly link is keyed on is the Person the social
			// id is attached to (ADR 0068 decision 1, NAVI-943). A read that fails
			// degrades the event to an author-less one rather than dropping it: a
			// notification is never lost for a side read, and the seam then falls
			// back to the declared service principal (or drops under
			// RequireKnownAuthor) exactly as for an unlinked author.
			authorID, aerr := cl.personIDForSocial(ctx, author)
			if aerr != nil && deps.Log != nil {
				deps.Log.Warn("huly: resolving a comment author to a Person failed; the event is emitted without the stable id",
					"subscription", sub.Name, "comment", stringField(cm, "_id"), "err", aerr.Error())
			}
			out = append(out, commentEvent(kind, cm, text, author, authorID, refs[issueID]))
		}
	}

	// The chat path (NAVI-1030): a message in a Huly chat channel that mentions
	// this navi — or any message in the channel a subscription was narrowed to —
	// becomes a thought, the same subscription shape as the issue-assigned
	// inbound. The narrowing channel is resolved BEFORE the empty-window check:
	// a subscription declared for a channel that does not exist must fail loudly
	// even when the window happens to be empty.
	if needsChat {
		narrowID := ""
		if ref := strings.TrimSpace(sub.Channel); ref != "" {
			ch, _, err := cl.findChannel(ctx, ref)
			if err != nil {
				return nil, err
			}
			narrowID = stringField(ch, "_id")
		}
		out = append(out, c.chatEvents(ctx, deps, cl, sub, comments, chatByMsg, chanLabels, narrowID, personID)...)
	}
	return out, nil
}

// chatEvents turns the chat-side documents of one poll into events, dropping the
// ones the subscription does not want: a message in another channel, a message
// posted without mentioning the navi (when the subscription is not narrowed to
// one channel), or the navi's own write (filtered by the caller). chatByMsg
// names each chat-side message's channel; a message absent from it is an issue
// comment and is skipped. chanLabels maps a channel id to its display label.
func (c *Connector) chatEvents(ctx context.Context, deps connector.Deps, cl *Client, sub Subscription, msgs []map[string]any, chatByMsg, chanLabels map[string]string, narrowID, personID string) []inboundEvent {
	var out []inboundEvent
	for _, m := range msgs {
		id := stringField(m, "_id")
		chID := chatByMsg[id]
		if chID == "" {
			continue // not a chat-side message
		}
		if narrowID != "" && chID != narrowID {
			continue
		}
		raw := stringField(m, "message")
		// A mention is the signal that a message is meant for this navi. A
		// subscription narrowed to one channel takes every message in it, the
		// way a subscription to a project takes every assignment there.
		if narrowID == "" && !mentionsPerson(raw, personID) {
			continue
		}
		author := stringField(m, "createdBy")
		authorID, aerr := cl.personIDForSocial(ctx, author)
		if aerr != nil && deps.Log != nil {
			deps.Log.Warn("huly: resolving a chat author to a Person failed; the event is emitted without the stable id",
				"subscription", sub.Name, "message", id, "err", aerr.Error())
		}
		ev := inboundEvent{
			Kind:      EventChatMessage,
			ID:        id,
			Body:      proseMirrorText(raw),
			Author:    author,
			AuthorID:  authorID,
			Channel:   chanLabels[chID],
			ChannelID: chID,
		}
		// A thread reply answers a parent message; naming the parent lets the
		// thought reply in the same thread rather than start a new one.
		if parent := stringField(m, "attachedTo"); parent != "" && stringField(m, "attachedToClass") != classChannel && stringField(m, "attachedToClass") != classDirectMessage {
			ev.ThreadID = parent
		}
		out = append(out, ev)
	}
	return out
}

// chatChannels resolves which of a ChatMessage window's documents are CHAT-side,
// and the display label of each channel they live in. A document is chat-side
// iff its `space` is a `chunter:class:Channel` or a `chunter:class:DirectMessage`
// — a channel message's space is the channel, a thread reply's is the channel
// too, while an issue comment's is the project's. That test needs one find-all
// per channel class (never one per message), and it is the only classification
// available: the server cannot filter a ChatMessage query on its parent's class,
// and following a reply to its parent would cost a read per reply.
func (c *Client) chatChannels(ctx context.Context, msgs []map[string]any) (map[string]string, map[string]string, error) {
	byMsg := map[string]string{}
	labels := map[string]string{}
	if len(msgs) == 0 {
		return byMsg, labels, nil
	}
	spaces := make([]string, 0, len(msgs))
	for _, m := range msgs {
		spaces = appendUnique(spaces, stringField(m, "space"))
	}
	if len(spaces) == 0 {
		return byMsg, labels, nil
	}
	ids := make([]any, 0, len(spaces))
	for _, s := range spaces {
		ids = append(ids, s)
	}
	for _, class := range []string{classChannel, classDirectMessage} {
		chans, err := c.findAll(ctx, class, map[string]any{"_id": map[string]any{"$in": ids}}, map[string]any{"limit": len(spaces)})
		if err != nil {
			return nil, nil, err
		}
		for _, ch := range chans {
			labels[stringField(ch, "_id")] = channelLabel(ch)
		}
	}
	for _, m := range msgs {
		space := stringField(m, "space")
		if _, ok := labels[space]; ok {
			byMsg[stringField(m, "_id")] = space
		}
	}
	return byMsg, labels, nil
}

// readIssueDescription fetches the text of an issue's description for the event
// being built. The description is not text on the issue document: it is a
// reference to a collaborator document, so it has to be fetched here, at the
// event. A read that fails degrades to none: the event is still emitted, because
// a notification is never dropped for a missing description, and a description
// must never fail a poll or hold the watermark back.
//
// The failure is logged because it is otherwise permanent and silent: Body is
// baked into the thought at enqueue time and the event is marked seen, so an
// auth failure, an instance with no COLLABORATOR_URL, or a collaborator outage
// would degrade every issue thought to a body-less context with nothing to show
// for it.
func (c *Connector) readIssueDescription(ctx context.Context, deps connector.Deps, cl *Client, sub Subscription, identifier string, is map[string]any) string {
	body, err := cl.readDescription(ctx, is)
	if err != nil && deps.Log != nil {
		deps.Log.Warn("huly: issue description unavailable; the event is emitted without it",
			"subscription", sub.Name, "issue", identifier, "err", err.Error())
	}
	return body
}

// issueEvent projects an issue document to a normalized event. body is the
// issue's description text, fetched by the caller because a description does
// not live on the issue document — it is a reference to a collaborator
// document.
func issueEvent(kind EventKind, is map[string]any, body string) inboundEvent {
	ev := inboundEvent{
		Kind:       kind,
		ID:         stringField(is, "_id"),
		IssueID:    stringField(is, "_id"),
		Identifier: stringField(is, "identifier"),
		Title:      stringField(is, "title"),
		Status:     stringField(is, "status"),
		Priority:   issuePriorityName(is),
		Body:       body,
	}
	if kind == EventIssueStatusChanged {
		// Two different status changes on one issue are two events.
		ev.ID = stringField(is, "_id") + ":" + ev.Status
	}
	return ev
}

// issuePriorityName reads an issue's own priority as its Huly name, so the
// priority hint can be derived from the issue rather than the subscription
// (ADR 0035 decision 5). Huly stores it as a number on its own scale
// (urgent=1 .. low=4, no-priority=0); an unset or unrecognised value returns
// "", which the hint resolver reads as "no opinion" and falls back to the
// subscription's declared hint.
func issuePriorityName(is map[string]any) string {
	v, ok := is["priority"]
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case float64: // JSON numbers
		return priorityToString(int(t))
	case string:
		return t
	default:
		return ""
	}
}

// commentIssueRef is the display identity of the issue a comment sits on:
// its identifier, title, and status. It is resolved from the issue documents
// the poll already holds (NAVI-717) — never from a per-comment lookup — so a
// comment event can name its issue without a second RPC. The ZERO value is a
// valid degrade: the comment sits on an issue the poll did not see (a mention
// on someone else's issue), and the event is emitted with no issue identity
// exactly as it was before this fix.
type commentIssueRef struct {
	Identifier string
	Title      string
	Status     string
}

// commentEvent projects a comment document to a normalized event. author is the
// comment's `createdBy` (the social id) and authorID the Person document `_id` it
// resolves to — the stable subject a Huly link is keyed on (NAVI-943). authorID
// is "" when the author has no Person, which the seam reads as no account. ref
// is the issue the comment sits on, when the poll resolved it (NAVI-717); the
// zero value leaves the issue identity empty rather than failing the event.
//
// The event ID stays the COMMENT's `_id`, not the issue's: a comment-derived
// thought is identified by the comment, not by the kind or the issue (NAVI-585).
func commentEvent(kind EventKind, cm map[string]any, text, author, authorID string, ref commentIssueRef) inboundEvent {
	return inboundEvent{
		Kind:       kind,
		ID:         stringField(cm, "_id"),
		IssueID:    stringField(cm, "attachedTo"),
		Identifier: ref.Identifier,
		Title:      ref.Title,
		Status:     ref.Status,
		Body:       text,
		Author:     author,
		AuthorID:   authorID,
	}
}

// commentDerived reports whether an event kind is derived from a COMMENT, as
// opposed to from an issue. The two comment kinds are two descriptions of one
// stimulus, so a comment-derived thought is identified by the comment, not by
// the kind (NAVI-585).
func commentDerived(kind EventKind) bool {
	return kind == EventIssueMentioned || kind == EventCommentOnMyIssue
}

// mentionsPerson reports whether a comment's raw ProseMirror markup names the
// person outside code and quoted text. A Huly mention embeds the person's
// document id in the markup (the UI resolves it from there), so the id is the
// reliable signal — the display name is not, and the exact node shape is not
// part of the contract. A code block, a block quote, or inline code carries the
// id too but is not a request to the navi, so those subtrees are dropped before
// the search. Markup that is not the JSON object Huly stores falls back to a
// whole-string search rather than dropping a possible mention.
func mentionsPerson(raw, personID string) bool {
	if strings.TrimSpace(personID) == "" {
		return false
	}
	if stripped, ok := stripMarkupNoise(raw); ok {
		return strings.Contains(stripped, personID)
	}
	return strings.Contains(raw, personID)
}

// stripMarkupNoise removes ProseMirror code-block, block-quote, and inline-code
// subtrees from a comment's markup, returning the remaining JSON. ok is false
// when the markup is not the JSON object Huly stores.
func stripMarkupNoise(raw string) (string, bool) {
	var doc any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", false
	}
	blob, err := json.Marshal(pruneNoiseNodes(doc))
	if err != nil {
		return "", false
	}
	return string(blob), true
}

// pruneNoiseNodes drops the node subtrees a mention must not be read from:
// code blocks, block quotes, and text carrying a `code` mark. It returns nil
// for a dropped node (or a JSON null), and the parent omits it.
func pruneNoiseNodes(node any) any {
	switch v := node.(type) {
	case map[string]any:
		switch stringField(v, "type") {
		case "codeBlock", "code_block", "blockquote":
			return nil
		case "text":
			if hasCodeMark(v) {
				return nil
			}
		}
		out := make(map[string]any, len(v))
		for k, child := range v {
			if pruned := pruneNoiseNodes(child); pruned != nil {
				out[k] = pruned
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, child := range v {
			if pruned := pruneNoiseNodes(child); pruned != nil {
				out = append(out, pruned)
			}
		}
		return out
	default:
		return node
	}
}

// hasCodeMark reports whether a ProseMirror text node is inline code.
func hasCodeMark(node map[string]any) bool {
	marks, _ := node["marks"].([]any)
	for _, mark := range marks {
		if m, ok := mark.(map[string]any); ok && stringField(m, "type") == "code" {
			return true
		}
	}
	return false
}

// enqueueEvent turns one stimulus into a thought (ADR 0023 decision 8) and
// enqueues it. The thought id is deterministic from the subscription, the kind,
// and the event id, so a redelivery that slips past the seen-set still collides
// on the queue rather than spawning a second thought.
func (c *Connector) enqueueEvent(ctx context.Context, deps connector.Deps, sub Subscription, ev inboundEvent, now time.Time) error {
	prompt := strings.TrimSpace(sub.Prompt)
	if prompt == "" {
		prompt = defaultPrompt(ev)
	}
	actor := sub.Principal
	if actor.IsZero() {
		ref, err := principal.New(principal.KindConnector, "huly")
		if err != nil {
			return fmt.Errorf("huly: default service principal: %w", err)
		}
		actor = ref
	}
	// Who caused this event (ADR 0068): a comment's `createdBy` is a social id, and
	// the connector resolves it to the contact Person it is attached to, which is
	// the STABLE account id ADR 0068 decision 1 spells a Huly link with
	// (`huly:<Person id>`, NAVI-943). An issue-derived event carries no author, so
	// its evidence is zero and it keeps the declared service principal; a comment
	// whose social id resolves to no Person is the same (an empty subject is "no
	// account", never a guessed Person).
	att := connector.AttributeAuthor(ctx, deps, connector.AuthorRequest{
		Resolve:      sub.ResolveAuthor,
		RequireKnown: sub.RequireKnownAuthor,
		Service:      actor,
		Identity: connector.ExternalIdentity{
			Provider: "huly",
			Subject:  ev.AuthorID,
			Display:  ev.Author,
		},
		Transport: "huly",
		Channel:   connector.ChannelConnector,
		At:        now,
	})
	// A comment author whose social id resolves to no Person is an author the
	// connector cannot NAME: the stable id is empty, so the seam is handed no
	// account to ask about (ExternalIdentity.IsZero) and returns the fallback
	// without consulting the resolver. That is still a MISS, so a subscription
	// that REQUIRES a known author refuses it here rather than silently
	// delivering an unattributed comment (ADR 0068 decision 6). An issue-derived
	// event carries no author at all and is deliberately NOT dropped: there is no
	// fact to be unknown, which is why RequireKnownAuthor is documented for a
	// comment-only subscription.
	if !att.Drop && sub.RequireKnownAuthor && ev.Author != "" && ev.AuthorID == "" {
		if deps.Log != nil {
			deps.Log.Warn("huly: inbound author could not be resolved to a Person; the subscription requires a known author, so the event is dropped",
				"subscription", sub.Name, "event", string(ev.Kind))
		}
		att.Drop = true
	}
	if att.Drop {
		// A subscription that requires a known author drops an unlinked one
		// rather than attributing it to the connector. Returning nil marks the
		// event HANDLED: a missing link is an operator's omission, not a
		// transient failure, so retrying it every poll would only spam.
		return nil
	}
	t := &thought.Thought{
		ID:     thoughtID(sub.Name, ev),
		Prompt: prompt,
		// An issue's own priority wins; the subscription's hint is the
		// fallback for events with no priority of their own (ADR 0035
		// decision 5, ADR 0036 decision 2). Advisory: the triaging thought
		// may revise it once it has seen the queue.
		Priority: connector.HintForEventPriority(ev.Priority, sub.Priority),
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
			"connector":    "huly",
			"subscription": sub.Name,
			"event":        string(ev.Kind),
			"principal":    att.Origin.String(),
		},
	}
	if ev.Author != "" {
		t.Metadata["author"] = ev.Author
	}
	if !att.Author.IsZero() {
		// The resolved author, present ONLY on a link hit: its absence is what
		// tells a reader the thought fell back to the service principal (ADR
		// 0068 decision 5).
		t.Metadata[connector.MetadataAuthorPrincipal] = att.Author.String()
	}
	if ev.IssueID != "" {
		t.Metadata["issue_id"] = ev.IssueID
	}
	if ev.Identifier != "" {
		t.Metadata["identifier"] = ev.Identifier
	}
	if ev.ChannelID != "" {
		t.Metadata["channel_id"] = ev.ChannelID
	}
	if ev.Channel != "" {
		t.Metadata["channel"] = ev.Channel
	}
	// A chat thought names the message that triggered it, so the running thought
	// can reply in the thread or react to the message rather than only posting a
	// fresh channel message (huly_chat_reply / huly_chat_react both take a
	// message id).
	if ev.Kind == EventChatMessage && ev.ID != "" {
		t.Metadata["message_id"] = ev.ID
	}
	if ev.ThreadID != "" {
		t.Metadata["thread_id"] = ev.ThreadID
	}
	return deps.ThoughtSystem.Enqueue(t)
}

// thoughtID is the deterministic thought id for an event: the second
// idempotency backstop ADR 0023 decision 5 describes, so a redelivery that
// slips past the seen-set still collides on the queue rather than spawning a
// second thought.
//
// A comment-derived event is keyed on the COMMENT, not the kind (NAVI-585).
// The two comment kinds are two descriptions of one stimulus, so a
// kind-bearing id would let the same comment enqueue twice under two ids —
// which is exactly what happened before the precedence rule, and is why this
// backstop did not catch it. Issue-derived kinds keep their kind in the id,
// because an issue legitimately produces several distinct events (assigned,
// then a status change).
func thoughtID(subName string, ev inboundEvent) string {
	if commentDerived(ev.Kind) {
		return fmt.Sprintf("huly-%s-comment-%s", subName, ev.ID)
	}
	return fmt.Sprintf("huly-%s-%s-%s", subName, ev.Kind, ev.ID)
}

// defaultPrompt is the thought prompt for an event when the subscription does
// not declare one.
func defaultPrompt(ev inboundEvent) string {
	name := ev.Identifier
	if name == "" {
		name = ev.IssueID
	}
	switch ev.Kind {
	case EventIssueAssigned:
		return fmt.Sprintf("Huly issue assigned to you: %s — %s", name, ev.Title)
	case EventIssueStatusChanged:
		return fmt.Sprintf("Huly issue %s moved to status %s", name, ev.Status)
	case EventIssueMentioned:
		return fmt.Sprintf("You were mentioned in Huly on %s", name)
	case EventCommentOnMyIssue:
		return fmt.Sprintf("New comment on your Huly issue %s", name)
	case EventChatMessage:
		where := ev.Channel
		if where == "" {
			where = ev.ChannelID
		}
		return fmt.Sprintf("Huly chat message in %s", where)
	default:
		return fmt.Sprintf("Huly event %s on %s", ev.Kind, name)
	}
}

// ── the persisted seen-set and status baseline (ADR 0023 decision 5) ────

// seenStore dedupes redelivered events, remembers the last status seen for an
// issue, and remembers each subscription's poll watermark. With a state store it
// is SQLite shared with the navi's session DB; without one it is in memory, and
// a restart replays the last interval rather than resuming from the watermark.
type seenStore struct {
	db  *sql.DB
	mu  sync.Mutex
	mem map[string]struct{}
	// statuses remembers each issue's last-seen status so a change is a
	// transition, not a first sighting.
	statuses map[string]string
	// watermarks remembers each subscription's last successful poll time so a
	// restart resumes from it instead of re-scanning a fixed lookback window.
	watermarks map[string]time.Time
	// selfWrites remembers the statuses THIS navi wrote through the egress
	// tools, so the next poll can tell the echo of its own write from a change
	// someone else made (NAVI-692). Entries are consumed on match.
	selfWrites map[string]selfWrite
	// seeded is the EXPLICIT per-subscription cold-start marker (NAVI-711):
	// a row in huly_issue_status says nothing about whether the baseline was
	// ever seeded (the egress tools and earlier polls both write statuses), so
	// seeding is recorded in a row of its own, keyed by subscription name.
	seeded map[string]bool
}

// selfWrite is a status this navi wrote through an egress tool: the status id it
// wrote and when. It is the pending half of the suppression in pollSubscription
// (NAVI-692).
type selfWrite struct {
	from   string
	status string
	at     time.Time
}

const selfWriteDeleteScoped = `DELETE FROM huly_self_status_written WHERE issue_id = ? AND status_before = ? AND status = ? AND written_at = ?`

const selfWriteInvalidateStale = `DELETE FROM huly_self_status_written WHERE issue_id = ? AND status <> ?`

func newSeenStore(db *sql.DB) (*seenStore, error) {
	s := &seenStore{db: db, mem: map[string]struct{}{}, statuses: map[string]string{}, watermarks: map[string]time.Time{}, selfWrites: map[string]selfWrite{}, seeded: map[string]bool{}}
	if db != nil {
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS huly_seen_events (
			subscription TEXT NOT NULL,
			event_id TEXT NOT NULL,
			seen_at DATETIME NOT NULL,
			PRIMARY KEY (subscription, event_id)
		)`); err != nil {
			return nil, fmt.Errorf("huly: create huly_seen_events: %w", err)
		}
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS huly_issue_status (
			issue_id TEXT PRIMARY KEY,
			status TEXT NOT NULL,
			updated_at DATETIME NOT NULL
		)`); err != nil {
			return nil, fmt.Errorf("huly: create huly_issue_status: %w", err)
		}
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS huly_poll_watermark (
			subscription TEXT PRIMARY KEY,
			since DATETIME NOT NULL
		)`); err != nil {
			return nil, fmt.Errorf("huly: create huly_poll_watermark: %w", err)
		}
		// huly_self_status_written holds the statuses this navi wrote itself, so the
		// poll can drop the echo of its own write instead of enqueueing a thought
		// for it (NAVI-692). A row is deleted the first time it explains a poll.
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS huly_self_status_written (
			issue_id TEXT PRIMARY KEY,
			status_before TEXT NOT NULL,
			status TEXT NOT NULL,
			written_at DATETIME NOT NULL
		)`); err != nil {
			return nil, fmt.Errorf("huly: create huly_self_status_written: %w", err)
		}
		// huly_baseline_seeded records that a subscription has decided its cold
		// start and seeded the baseline (NAVI-711). Emptiness of huly_issue_status
		// cannot answer that question: the table also holds statuses written by
		// an earlier poll and by the navi egress tools.
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS huly_baseline_seeded (
			subscription TEXT PRIMARY KEY,
			seeded_at DATETIME NOT NULL
		)`); err != nil {
			return nil, fmt.Errorf("huly: create huly_baseline_seeded: %w", err)
		}
	}
	return s, nil
}

func (s *seenStore) has(sub, id string) bool {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.mem[sub+"\x00"+id]
		return ok
	}
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM huly_seen_events WHERE subscription = ? AND event_id = ?`, sub, id).Scan(&one)
	return err == nil
}

func (s *seenStore) mark(sub, id string, at time.Time) {
	if s.db == nil {
		s.mu.Lock()
		s.mem[sub+"\x00"+id] = struct{}{}
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(`INSERT OR IGNORE INTO huly_seen_events (subscription, event_id, seen_at) VALUES (?, ?, ?)`,
		sub, id, at.UTC().Format(time.RFC3339Nano))
}

// statusOf returns the last status seen for an issue, and whether one is known.
func (s *seenStore) statusOf(issueID string) (string, bool) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		st, ok := s.statuses[issueID]
		return st, ok
	}
	var st string
	err := s.db.QueryRow(`SELECT status FROM huly_issue_status WHERE issue_id = ?`, issueID).Scan(&st)
	return st, err == nil
}

// setStatus records the last status seen for an issue.
func (s *seenStore) setStatus(issueID, status string, at time.Time) {
	if s.db == nil {
		s.mu.Lock()
		s.statuses[issueID] = status
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(`INSERT INTO huly_issue_status (issue_id, status, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(issue_id) DO UPDATE SET status = excluded.status, updated_at = excluded.updated_at`,
		issueID, status, at.UTC().Format(time.RFC3339Nano))
}

// selfStatusWindow bounds how long a recorded self-write can suppress a polled
// status change. It must be at least one poll interval (the echo of a write
// lands on the next poll) and is bounded so a record left behind by a write the
// poll never saw cannot suppress a genuinely later change to the same status
// (NAVI-692).
func selfStatusWindow(interval time.Duration) time.Duration {
	w := 2 * interval
	if w < 5*time.Minute {
		w = 5 * time.Minute
	}
	return w
}

// recordSelfStatus remembers that this navi wrote from->to on issueID, so the
// next poll can recognise the echo of its own write (NAVI-692). A later write
// to the same issue replaces the record: only the most recent self-write can be
// pending, since a poll between two writes consumes the earlier one.
func (s *seenStore) recordSelfStatus(issueID, from, to string, at time.Time) error {
	if s.db == nil {
		s.mu.Lock()
		s.selfWrites[issueID] = selfWrite{from: from, status: to, at: at}
		s.mu.Unlock()
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO huly_self_status_written (issue_id, status_before, status, written_at) VALUES (?, ?, ?, ?)
ON CONFLICT(issue_id) DO UPDATE SET status_before = excluded.status_before, status = excluded.status, written_at = excluded.written_at`,
		issueID, from, to, at.UTC().Format(time.RFC3339Nano))
	return err
}

// invalidateSelfStatus drops any recorded self-write for issueID whose recorded
// destination is not the status just observed.
func (s *seenStore) invalidateSelfStatus(issueID, observed string) error {
	if s.db == nil {
		// The mem map is shared with the poll's read paths, so the read and the
		// delete are taken under the same mutex recordSelfStatus and
		// consumeSelfTransition use (NAVI-692).
		s.mu.Lock()
		defer s.mu.Unlock()
		if w, ok := s.selfWrites[issueID]; ok && w.status != observed {
			delete(s.selfWrites, issueID)
		}
		return nil
	}
	_, err := s.db.Exec(selfWriteInvalidateStale, issueID, observed)
	return err
}

// pendingSelfWrite returns both endpoints of the self-write still pending for
// issueID and whether one is recorded AND fresh. It is the other half of the
// baseline decision in the egress update tools: only a pending record that
// starts at the poll's observed baseline and ends at the status just read
// proves the navi moved the issue itself, so the observed baseline is the
// `from` the echo will be matched against (NAVI-692). Any error, a missing
// row, an unreadable timestamp or a record outside its window reports no
// record, so the helper never fails toward suppression: falling back to the
// fresh read can only cost a duplicate echo.
func (s *seenStore) pendingSelfWrite(issueID string, now time.Time, window time.Duration) (from, to string, ok bool) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		w, ok := s.selfWrites[issueID]
		if !ok {
			return "", "", false
		}
		return w.from, w.status, selfWriteFresh(w.at, now, window)
	}
	var haveFrom, haveTo string
	var raw any
	if err := s.db.QueryRow(`SELECT status_before, status, written_at FROM huly_self_status_written WHERE issue_id = ?`, issueID).Scan(&haveFrom, &haveTo, &raw); err != nil {
		return "", "", false
	}
	at, ok := parseStoredTime(raw)
	if !ok {
		return "", "", false
	}
	return haveFrom, haveTo, selfWriteFresh(at, now, window)
}

// consumeSelfTransition reports whether a polled change on issueID is the echo
// of the from->to transition this navi wrote itself, and CONSUMES the record.
// The match is exact on both endpoints and fresh. The mem record is deleted
// either way, so a later real return to the same status is not suppressed by a
// stale entry. In the db branch an observed change that does NOT match
// INVALIDATES the row for the same reason. Any db error fails toward EMITTING:
// a change wrongly enqueued is a duplicate thought, a change wrongly dropped is
// a lost event (NAVI-692). The error is reported so the caller can warn and
// emit anyway; a non-nil error always means "not the echo, emit".
func (s *seenStore) consumeSelfTransition(issueID, from, to string, now time.Time, window time.Duration) (bool, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		w, ok := s.selfWrites[issueID]
		if !ok {
			return false, nil
		}
		delete(s.selfWrites, issueID)
		return w.from == from && w.status == to && selfWriteFresh(w.at, now, window), nil
	}
	var haveFrom, haveTo string
	var raw any
	// No row is not an error: nothing was recorded for this issue, so there is
	// no echo to consume. Only sql.ErrNoRows is treated that way; any other error is
	// surfaced and the caller warns and emits rather than swallowing it.
	if err := s.db.QueryRow(`SELECT status_before, status, written_at FROM huly_self_status_written WHERE issue_id = ?`, issueID).Scan(&haveFrom, &haveTo, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	at, ok := parseStoredTime(raw)
	if !ok {
		// The timestamp is unreadable, so the row cannot be addressed by value;
		// it also cannot explain this change. Delete by issue alone and emit.
		if _, err := s.db.Exec(`DELETE FROM huly_self_status_written WHERE issue_id = ?`, issueID); err != nil {
			return false, err
		}
		return false, nil
	}
	if haveFrom != from || haveTo != to || !selfWriteFresh(at, now, window) {
		// The row cannot explain this change, so it must not survive to
		// suppress a later one (the mem branch deletes either way). Scope the
		// delete by the columns actually read — recordSelfStatus upserts
		// ON CONFLICT(issue_id), so a row rewritten between the read and the
		// delete carries different values and is left alone.
		if _, err := s.db.Exec(selfWriteDeleteScoped,
			issueID, haveFrom, haveTo, at.UTC().Format(time.RFC3339Nano)); err != nil {
			return false, err
		}
		return false, nil
	}
	res, err := s.db.Exec(selfWriteDeleteScoped,
		issueID, from, to, at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// selfWriteFresh reports whether a write at writtenAt is recent enough to
// explain a change seen at now. A negative age is NOT fresh: it means the two
// clocks disagree (a record stamped ahead of the connector clock is a mis-wired
// clock, never a match), and a record outside its window must not suppress a
// change it cannot explain (NAVI-692).
func selfWriteFresh(writtenAt, now time.Time, window time.Duration) bool {
	age := now.Sub(writtenAt)
	return age >= 0 && age < window
}

// parseStoredTime reads a timestamp a driver returned as time.Time, string, or
// []byte (SQLite drivers differ), the same way the poll watermark does.
func parseStoredTime(raw any) (time.Time, bool) {
	switch v := raw.(type) {
	case time.Time:
		return v.UTC(), true
	case string:
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return at.UTC(), true
		}
	case []byte:
		if at, err := time.Parse(time.RFC3339Nano, string(v)); err == nil {
			return at.UTC(), true
		}
	}
	return time.Time{}, false
}

// watermark returns the subscription's last successful poll time, or fallback
// when it has never polled successfully (a first run, or a restart before the
// first success).
func (s *seenStore) watermark(sub string, fallback time.Time) time.Time {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if at, ok := s.watermarks[sub]; ok {
			return at
		}
		return fallback
	}
	var raw any
	if err := s.db.QueryRow(`SELECT since FROM huly_poll_watermark WHERE subscription = ?`, sub).Scan(&raw); err != nil {
		return fallback
	}
	switch v := raw.(type) {
	case time.Time:
		return v.UTC()
	case string:
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return at.UTC()
		}
	case []byte:
		if at, err := time.Parse(time.RFC3339Nano, string(v)); err == nil {
			return at.UTC()
		}
	}
	return fallback
}

// setWatermark records a successful poll. A write failure is not fatal to the
// poll: the next cycle falls back to the lookback window rather than losing
// events.
func (s *seenStore) setWatermark(sub string, at time.Time) {
	at = at.UTC()
	if s.db == nil {
		s.mu.Lock()
		s.watermarks[sub] = at
		s.mu.Unlock()
		return
	}
	_, _ = s.db.Exec(`INSERT OR REPLACE INTO huly_poll_watermark (subscription, since) VALUES (?, ?)`,
		sub, at.Format(time.RFC3339Nano))
}

// ── read-side API calls (the shared client, ADR 0023 decision 6) ────────

// myPersonID is the Person document id the account resolves to.
func (c *Client) myPersonID(ctx context.Context) (string, error) {
	s, err := c.session(ctx)
	if err != nil {
		return "", err
	}
	return s.personID, nil
}

// commentPageSize and issuePageSize bound one find-all request, not the result:
// findAllKeyset follows the sort key past them so a burst is read whole.
const (
	commentPageSize = 100
	issuePageSize   = 200
)

// listAssignedIssues returns every issue assigned to personID, optionally
// narrowed to one project, walking the keyset so a set larger than one page is
// read whole rather than truncated. It is polled in full (no `since` window)
// because the persisted seen-set and status baseline are what make it
// idempotent: an issue assigned while the navi was down is picked up, not
// skipped.
func (c *Client) listAssignedIssues(ctx context.Context, personID, project string) ([]map[string]any, error) {
	query := map[string]any{"assignee": personID}
	if p := strings.TrimSpace(project); p != "" {
		proj, err := c.findProject(ctx, p)
		if err != nil {
			return nil, err
		}
		query["space"] = stringField(proj, "_id")
	}
	return c.findAllKeyset(ctx, classIssue, "modifiedOn", true, nil, query,
		map[string]any{"limit": issuePageSize})
}

// listCommentsSince returns every CHAT-MESSAGE-CLASS document created at or
// after t, oldest first, walking the keyset so a burst larger than one page is
// read whole rather than truncated. The bound is inclusive so a message written
// in the same millisecond as the watermark is re-read (and deduped) rather than
// skipped.
//
// The read is deliberately of the WHOLE class: an issue comment, a channel
// message and a thread reply are all `chunter:class:ChatMessage` (ThreadMessage
// extends it and find-all returns subclasses), and the server cannot filter on
// the parent's class. The caller classifies each document by its `space`
// (chatChannels).
func (c *Client) listCommentsSince(ctx context.Context, since time.Time) ([]map[string]any, error) {
	start := since.UnixMilli()
	return c.findAllKeyset(ctx, classChatMessage, "createdOn", false, &start, nil,
		map[string]any{"limit": commentPageSize})
}

// baselineSeeded reports whether sub has already decided its cold start, from
// the per-subscription marker recorded the first time a poll of it succeeds
// (NAVI-711). A row in huly_issue_status cannot answer this: that table also
// holds statuses written by an earlier poll and by the navi's own egress
// tools, so emptiness of it says nothing about seeding. A missing marker row
// is a cold start, not an error; any other read failure IS reported, and the
// caller treats it as unseeded.
func (s *seenStore) baselineSeeded(sub string) (bool, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.seeded[sub], nil
	}
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM huly_baseline_seeded WHERE subscription = ?`, sub).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// recordBaselineSeeded marks sub's cold start as decided. The write is
// reported so the caller can warn, but it is not fatal to the poll: an
// unrecorded marker costs one more seeding pass after a restart (a
// transition created before that pass is absorbed), not a lost event by
// itself — the seed pass emits nothing, and the poll after it re-seeds from
// the statuses observed then (NAVI-711).
func (s *seenStore) recordBaselineSeeded(sub string, at time.Time) error {
	if s.db == nil {
		s.mu.Lock()
		s.seeded[sub] = true
		s.mu.Unlock()
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO huly_baseline_seeded (subscription, seeded_at) VALUES (?, ?)
ON CONFLICT(subscription) DO UPDATE SET seeded_at = excluded.seeded_at`,
		sub, at.UTC().Format(time.RFC3339Nano))
	return err
}

// noOpStatus reports whether a Huly status id describes an issue that is not
// work: Done, Canceled or Cancelled. Huly status fields arrive as ids like
// "tracker:status:Done" — the polled issue document exposes ONLY the status id,
// and the status CATEGORY lives on separate issue-status documents — so the last
// ":"-separated segment is compared, CASE-INSENSITIVELY: the workspace's own
// vocabulary spells the same terminal state both "Canceled" (the category,
// task:statusCategory:Canceled) and "Cancelled" (the status name), and a
// comparison that knew only one spelling would replay the other as a change.
func noOpStatus(status string) bool {
	last := status
	if i := strings.LastIndex(status, ":"); i >= 0 {
		last = status[i+1:]
	}
	switch {
	case strings.EqualFold(last, "Done"), strings.EqualFold(last, "Canceled"), strings.EqualFold(last, "Cancelled"):
		return true
	}
	return false
}
