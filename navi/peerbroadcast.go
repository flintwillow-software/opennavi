package navi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/tool"
)

// This file is the peer egress BROADCAST half (NAVI-761, ADR 0070; it
// implements the fan-out ADR 0059 decision 6 describes and amends): sending
// ONE message to a GROUP instead of to one peer.
//
// Two paths, and they are deliberately NOT the same promise:
//
//   - SendToScope is the GUARANTEED path, and it is the one work delivery
//     uses. It resolves the scope's MEMBERS — the roster peers that declare a
//     scope covering it — and loops the existing pairwise Send over them. Each
//     member therefore keeps everything the pairwise path already gives it:
//     its own synchronous ack, its own durable outbox entry, its own
//     per-sender ordering, and its own expiry (ADR 0059 decisions 3-4, ADR
//     0046 decisions 6-7). One member that cannot be reached does not cost the
//     others their delivery: its envelope is staged and retried, and the
//     caller is told which member is not yet delivered.
//
//     There was no code for this before: ADR 0059 decision 6 records the
//     intent ("a loop of sealed point-to-point sends"), and the loop is what
//     this file adds. Nothing here re-implements the pairwise machinery — a
//     broadcast is N sends, and the sends are unchanged.
//
//   - Publish is the BEST-EFFORT path: one floodsub publish on a declared
//     group topic (peertopic.go). It is one datagram to whoever is subscribed
//     and connected at that instant — no ack, no retry, no durable record. It
//     exists for traffic where a miss is cheaper than a guarantee, and it is
//     NEVER the default for work delivery: silently downgrading group sends to
//     floodsub would break the at-least-once, ack-gated promise ADR 0059
//     decision 3 makes to the fleet.
//
// The tool below (navi_broadcast) is an ORDINARY egress tool built exactly
// like navi_send (ADR 0020 decisions 4-6): the author adds it explicitly,
// it is namespaced, it is lifecycle-gated (a call before the peer link serves
// returns ErrNotStarted), and it is provenance-stamped. It takes a
// `guaranteed` flag that DEFAULTS TO TRUE, so the honest default is the
// acknowledged fan-out and best-effort is something the caller asks for.
//
// Authorization is the SAME seam as navi_send's: reaching the tool at all is a
// `call:navi_broadcast` grant, and the topic path is additionally gated by the
// compiled ceiling's `pub:<topic>` (topicPubGate) exactly as publishGroup is.
// A broadcast to a scope is N pairwise sends, so the verb it exercises is the
// one `send:<peer>` already names.

// SendToScope delivers text to every member of a declared scope and returns
// the envelope ids it created, one per member (roster order). re names the
// envelope this message replies to, as Send's does.
//
// The scope's members are the roster peers whose declared scopes COVER it
// (ScopeMatches, ADR 0031 decision 7): a peer that publishes to `team/alpha`
// is a member of `team/alpha` and of `team/alpha/notices`, because the
// namespace is a declaration and not a wildcard expression. Membership is
// therefore a property of the DECLARATION — the same vocabulary that derives
// `pub:`/`sub:`/`send:` into the compiled ceiling — and a peer that declares
// no scopes is in no group.
//
// Each member is delivered to over the pairwise path, so each has its own
// ack-gated delivery: a member that is unreachable RIGHT NOW has its envelope
// staged in the durable outbox and retried, which is not a lost message. A
// hard failure (a member whose agreement key was never learned, so nothing can
// be sealed to it) is reported, and the members that could be sent to still
// are — the error names every member that failed, and an id is reported for
// every envelope that was created. An empty scope is an empty result, not an
// error: "nobody publishes here" is an answer.
func (l *peerLink) SendToScope(ctx context.Context, scope, text, re string) ([]string, error) {
	if err := ValidateScope(scope); err != nil {
		return nil, fmt.Errorf("peer-link: broadcast scope: %w", err)
	}
	if l.roster == nil {
		return nil, fmt.Errorf("peer-link: broadcast to %q: no peer roster is declared (a group is the peers that publish to a scope)", scope)
	}
	members := l.scopeMembers(scope)
	ids := make([]string, 0, len(members))
	var failed []error
	for _, p := range members {
		// The pairwise send, unchanged: per-recipient ack, durable outbox,
		// per-sender ordering, and its own expiry.
		id, err := l.Send(ctx, p.Ref(), text, re)
		if id != "" {
			// The envelope exists (and is staged when delivery is pending), so
			// its id is a real correlation handle even when err != nil.
			ids = append(ids, id)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", p.Ref(), err))
		}
	}
	if len(failed) > 0 {
		return ids, fmt.Errorf("peer-link: broadcast to scope %q: %d of %d member(s) not delivered: %w",
			scope, len(failed), len(members), errors.Join(failed...))
	}
	return ids, nil
}

// scopeMembers returns the roster peers that declare a scope covering scope,
// in roster order. A navi is not a member of its own group: a roster that
// lists this navi does not make it a recipient of its own broadcast.
func (l *peerLink) scopeMembers(scope string) []*Peer {
	var out []*Peer
	for _, p := range l.roster.All() {
		if p == nil {
			continue
		}
		if l.id != nil && p.Ref() == l.id.Ref() {
			continue
		}
		for _, declared := range p.Scopes() {
			if ScopeMatches(declared, scope) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// Publish multicasts text on a declared group topic (NAVI-761, ADR 0070) and
// returns the envelope id. It is the BEST-EFFORT path: one floodsub publish to
// whoever is subscribed at that instant, with no ack, no retry, and no durable
// record — a thin wrapper over the topic channel's publishGroup, which owns the
// joined-check, the publisher-side `pub:<topic>` gate, the group sealing, and
// the signing. Use SendToScope when delivery has to be guaranteed.
func (l *peerLink) Publish(ctx context.Context, topic, text, re string) (string, error) {
	return l.publishGroup(ctx, topic, text, re)
}

// PeerBroadcastTool returns the navi_broadcast egress tool for the author to
// add explicitly, exactly as navi_send is added:
//
//	broadcast, err := n.PeerBroadcastTool()
//	if err != nil { ... }
//	if err := n.Tools.Add(broadcast); err != nil { ... }
//
// It shares navi_send's lifecycle gate (the ONE live handle the peer link
// flips at Start and clears at Stop), so a call before the link serves returns
// ErrNotStarted and a call after it stops does too.
//
// `guaranteed` defaults to TRUE and selects the ack-gated fan-out over the
// scope's members; the caller must ask for `false` to get the best-effort
// topic publish. The default is the guarantee on purpose: a group send of work
// that quietly became lossy would break ADR 0059 decision 3.
func (n *Navi) PeerBroadcastTool() (tool.Tool, error) {
	if n.peerSendLive == nil {
		n.peerSendLive = connector.NewLive[*peerLink]()
	}
	schema, err := tool.ParseSchema([]byte(`{
		"type": "object",
		"properties": {
			"scope": {
				"type": "string",
				"description": "The declared scope to broadcast to (e.g. team/alpha). Every roster peer that publishes to a scope covering it is a member. Required when guaranteed is true (the default)."
			},
			"topic": {
				"type": "string",
				"description": "The declared group topic to publish on (e.g. team/alpha/notices). Required when guaranteed is false."
			},
			"message": {
				"type": "string",
				"description": "The message text to deliver."
			},
			"re": {
				"type": "string",
				"description": "Optional: the envelope id this message replies to (a conversation correlation handle)."
			},
			"guaranteed": {
				"type": "boolean",
				"description": "Default true: deliver to every member of the scope over the acknowledged, retried point-to-point path (at-least-once). Set false for a best-effort multicast over the topic channel, which is neither acknowledged nor retried."
			}
		},
		"required": ["message"],
		"additionalProperties": false
	}`))
	if err != nil {
		return tool.Tool{}, err
	}

	def := tool.Def{
		Name:          "navi_broadcast",
		Description:   "Send one message to a group of peer navis. By default the message goes to every member of a declared scope and each member's delivery is acknowledged and retried until it confirms receipt; with guaranteed=false it is published once, best-effort, on a group topic.",
		InputSchema:   schema,
		Access:        tool.AccessWrite,
		Timeout:       60 * time.Second, // a fan-out is one send per member, each with its own ack wait
		Recovery:      "retry_once",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"peer", "p2p", "navi", "message", "broadcast", "group"},
		Version:       "0.1.0",
		PromptSnippet: "navi_broadcast — send one message to a group of peer navis",
		PromptGuidelines: []string{
			"Name the SCOPE to reach a group (team/alpha); the members are the peers that publish to a scope covering it.",
			"Leave guaranteed unset unless a lost message is acceptable — the default is acknowledged, retried delivery to every member.",
		},
	}
	return connector.SendTool(def, n.peerSendLive, func(ctx context.Context, link *peerLink, args map[string]any) (string, error) {
		message := stringArg(args["message"])
		if message == "" {
			return "", fmt.Errorf("navi_broadcast: message is required")
		}
		re := strings.TrimSpace(stringArg(args["re"]))
		// The default is the guarantee: only an explicit false selects the
		// best-effort topic publish.
		guaranteed := true
		if v, ok := args["guaranteed"].(bool); ok {
			guaranteed = v
		}
		if !guaranteed {
			topic := strings.TrimSpace(stringArg(args["topic"]))
			if topic == "" {
				return "", fmt.Errorf("navi_broadcast: topic is required when guaranteed is false")
			}
			id, err := link.Publish(ctx, topic, message, re)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("published %s to topic %s (best-effort: delivery is not acknowledged)", id, topic), nil
		}
		scope := strings.TrimSpace(stringArg(args["scope"]))
		if scope == "" {
			return "", fmt.Errorf("navi_broadcast: scope is required (or pass guaranteed=false with a topic for a best-effort publish)")
		}
		ids, err := link.SendToScope(ctx, scope, message, re)
		if err != nil {
			return "", err
		}
		if len(ids) == 0 {
			return fmt.Sprintf("broadcast to scope %s: no members; nothing sent", scope), nil
		}
		return fmt.Sprintf("sent %d message(s) to scope %s: %s", len(ids), scope, strings.Join(ids, ", ")), nil
	})
}
