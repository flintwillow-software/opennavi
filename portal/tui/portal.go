package tui

import (
	"github.com/flintwillow-software/opennavi/portal"
)

// This file is the TUI's transport entry point. The TUI is a portal *client*,
// not a portal component a navi embeds (ADR 0058 decision 4): there is no
// in-process `Portal` type over a tea.Program any more — the only TUI is the
// one `opennavi portal tui` runs, and it is the HUB (ADR 0077): a fleet of
// peer streams, run by hub.go. The single-nav attach (`RunAttached` over one
// endpoint) is removed; a single navi is the degenerate one-entry fleet.
//
// The model is unchanged: it renders a `portal.Deps`-backed transport (for
// tests) or a remote gateway stream, through the same contract.

// NewDepsTransport builds the Deps-backed transport: the thought system, the
// live observation feed, and the typed-object surface (ADR 0017), so the TUI
// renders descriptors rather than a typed handle per concern. It is the
// in-process binding tests build their model over; a navi serves a portal
// through navi.WithPortal and a client attaches over the remote binding.
func NewDepsTransport(deps portal.Deps) (*inProcessTransport, error) {
	return NewInProcess(deps)
}

// Compile-time check: the in-process transport satisfies Transport.
var _ Transport = (*inProcessTransport)(nil)
