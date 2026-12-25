package navi

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/tool"
)

// This file is the peer egress tool (NAVI-412, ADR 0020/0014): navi_send,
// the agent-facing half of the peer link. It is an ORDINARY tool the author
// adds explicitly — nothing auto-registers it — built through
// connector.SendTool, so it is namespaced, lifecycle-gated (a call before
// the peer link serves returns ErrNotStarted), and stamped with provenance
// like every other egress capability (ADR 0020 decisions 4-6).
//
// The navi-side inbound half lives in peerlink.go: a verified peer message
// becomes a thought attributed to the peer principal. Together they make a
// navi-to-navi link a bidirectional integration, which is what ADR 0014
// defines a connector to be.

// PeerSendTool returns the navi_send egress tool for the author to add
// explicitly:
//
//	send, err := n.PeerSendTool()
//	if err != nil { ... }
//	if err := n.Tools.Add(send); err != nil { ... }
//
// The tool refuses to send to a navi outside the declared roster, and the
// LINK refuses a send whose recipient's agreement key has not been learned
// from signed material (a presence assertion or a received message) — the
// fail-closed direction for both halves (ADR 0042, ADR 0059).
func (n *Navi) PeerSendTool() (tool.Tool, error) {
	if n.peerSendLive == nil {
		n.peerSendLive = connector.NewLive[*peerLink]()
	}
	schema, err := tool.ParseSchema([]byte(`{
		"type": "object",
		"properties": {
			"peer": {
				"type": "string",
				"description": "The recipient navi's principal reference (navi:<name>), as listed in the peer roster."
			},
			"message": {
				"type": "string",
				"description": "The message text to deliver."
			},
			"re": {
				"type": "string",
				"description": "Optional: the envelope id this message replies to (a conversation correlation handle)."
			}
		},
		"required": ["peer", "message"],
		"additionalProperties": false
	}`))
	if err != nil {
		return tool.Tool{}, err
	}

	def := tool.Def{
		Name:          "navi_send",
		Description:   "Send a message to a peer navi over the relay. The message arrives as work on the peer's queue, attributed to this navi; delivery is acknowledged and retried until the peer confirms receipt.",
		InputSchema:   schema,
		Access:        tool.AccessWrite,
		Timeout:       30 * time.Second,
		Recovery:      "retry_once",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"peer", "p2p", "navi", "message"},
		Version:       "0.1.0",
		PromptSnippet: "navi_send — send a message to a peer navi",
		PromptGuidelines: []string{
			"Address peers by their principal reference (navi:<name>); a peer outside the roster is refused.",
		},
	}
	return connector.SendTool(def, n.peerSendLive, func(ctx context.Context, link *peerLink, args map[string]any) (string, error) {
		peerArg := strings.TrimSpace(stringArg(args["peer"]))
		message := stringArg(args["message"])
		if peerArg == "" || message == "" {
			return "", fmt.Errorf("navi_send: peer and message are required")
		}
		ref, err := principal.Parse(peerArg)
		if err != nil {
			// A bare name is accepted: the roster's vocabulary is navi:<name>,
			// and the model sees exactly that in the roster surface.
			ref, err = principal.New(principal.KindNavi, peerArg)
			if err != nil {
				return "", fmt.Errorf("navi_send: %w", err)
			}
		}
		id, err := link.Send(ctx, ref, message, strings.TrimSpace(stringArg(args["re"])))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("sent %s to %s", id, ref), nil
	})
}

// stringArg reads a tool argument as a string, defensively.
func stringArg(v any) string {
	s, _ := v.(string)
	return s
}
