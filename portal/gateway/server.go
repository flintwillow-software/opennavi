package gateway

import "github.com/flintwillow-software/opennavi/portal"

// The gateway is the SDK's portal.Server (ADR 0058 decision 3): the contract a
// navi serves when it exposes a portal, and the interface an out-of-repo
// portal server (a web UI, a bot) satisfies too. These assertions keep the
// gateway honest against the named contract.
var (
	_ portal.Portal            = (*Gateway)(nil)
	_ portal.Addressed         = (*Gateway)(nil)
	_ portal.Server            = (*Gateway)(nil)
	_ portal.ConversationEnder = (*Gateway)(nil)
	_ portal.TurnStopper       = (*Gateway)(nil)
)
