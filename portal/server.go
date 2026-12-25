package portal

import (
	"net/http"
)

// Server is the contract a navi serves when it exposes itself as a portal
// server (ADR 0058 decision 3). A portal *client* (the `opennavi portal`
// commands) dials a Server; a navi's composition declares that it is one by
// composing navi.WithPortal, which mounts a Server on the navi's behalf.
//
// Server names the capability the HTTP gateway already implements: the unified
// stream (`GET/POST /portal/stream`), the control channel
// (`POST /portal/control`), the typed-object surface (`/_types`, `/{type}`),
// and the stream-version header (`X-Navi-Stream-Version`, StreamVersion) a
// client reads on the opening stream and refuses when it does not understand
// it (ADR 0019 decision 9). The stream version is the compatibility point —
// there is no handshake and no assumption that the navi's SDK version matches
// the client's.
//
// A Server is an http.Handler so a host that already runs an HTTP server can
// mount it, and it is a Portal so it composes and starts under the same
// lifecycle every portal does. Out of the repo, a web UI or a bot can satisfy
// Server too — the framing lives in portal/gateway, and this interface is the
// contract it satisfies.
type Server interface {
	// Portal is the serving lifecycle and control surface: Start/Stop, Attach,
	// and the control actions. A Server authorizes through the same path a
	// navi's control portal does — the navi validates the requester's identity
	// (ADR 0021) and decides what it may do.
	Portal
	// Addressed reports the listen address, so the composition root can detect
	// port conflicts before serving. A Server that serves on no address simply
	// does not appear in the check.
	Addressed
	// ServeHTTP serves the portal surface over HTTP: the unified stream, the
	// control channel, and the typed-object surface.
	http.Handler
	// Name identifies the server in diagnostics and the health view.
	Name() string
	// BoundAddr reports the address the server actually bound after Start (useful
	// when the configured address used port 0), or "" before Start / after Stop.
	BoundAddr() string
	// SetBinding labels how this server's connections arrive (ADR 0021 decision
	// 9): the transport that carried the connection and the input channel that
	// carries the intent. The labels are load-bearing — a policy scoped to a
	// transport or channel matches on them — so one label must name one path.
	SetBinding(transport, channel string)
	// EndConversation explicitly closes an awaiting conversation (ADR 0050
	// decision 10).
	EndConversation(actor Actor, thoughtID string) error
	// StopTurn aborts a running thought's in-flight inference (ADR 0050 decision
	// 10).
	StopTurn(actor Actor, thoughtID string) error
}
