package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/portal"
)

// This file is the TUI's client entry point. The TUI is a portal *client*, not
// a portal component a navi embeds (ADR 0058 decision 4): there is no
// in-process `Portal` type over a tea.Program any more — the only TUI is the
// one `opennavi portal tui` runs, attached to a navi's served portal
// (`portal.Server`, mounted with navi.WithPortal).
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

// RunAttached runs the TUI against a remote navi's portal gateway until the
// user quits. It is the whole client: no thought system, model, or datastore,
// because everything it renders and every action it posts goes through the
// remote object surface and observation stream (ADR 0017) — which is what a
// remote front-end is.
func RunAttached(ctx context.Context, base string, creds portal.CredentialSource) error {
	tr, err := NewRemote(base, creds)
	if err != nil {
		return err
	}
	defer tr.Close()
	prog := tea.NewProgram(NewModel(tr),
		tea.WithAltScreen(), tea.WithoutSignalHandler(), tea.WithContext(ctx))
	pumpCtx, pumpCancel := context.WithCancel(ctx)
	defer pumpCancel()
	// The pump pushes mailbox batches into the program; the program's Send
	// unblocks on its context, so the goroutine ends when the TUI exits.
	go Pump(pumpCtx, tr.Feed(), func(msg tea.Msg) { prog.Send(msg) })
	_, err = prog.Run()
	return err
}

// Compile-time check: the in-process transport satisfies Transport.
var _ Transport = (*inProcessTransport)(nil)
