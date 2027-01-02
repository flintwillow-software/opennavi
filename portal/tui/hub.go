package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
)

// This file is the HUB run loop (NAVI-1040, ADR 0077 decision 4): the one TUI
// `opennavi portal tui` runs. It is built over the operator's peer list, not
// over one endpoint: the hub runtime (navi/cli, which owns hub.PeerManager)
// hands it the fleet (PeerStreams) and the hub seams (PeerRows, settings,
// favourites), then this runs the Bubble Tea program and pumps EVERY peer's
// feed into it, each batch tagged with its peer.
//
// There is no single-nav entry point beside this one: a single navi is the
// degenerate one-entry fleet, and a navi page is a pushed screen over the
// attached peer (fleet.go).

// HubOptions is everything the hub run loop needs from the caller: the fleet
// of peer streams and the hub's own seams (each may be nil — a missing seam is
// a screen that says so, never a silent no-op).
type HubOptions struct {
	// Fleet is the peer streams the hub holds open, one per navi peer.
	Fleet []PeerStream
	// PeerRows returns the fleet table rows (the hub's PeerManager projection).
	PeerRows func() []PeerRow
	// Refresh re-dials the fleet (the navis tab's `r`).
	Refresh func()
	// FavouriteToggle persists a favourite pin and reports the new state.
	FavouriteToggle func(name string) bool
	// Clipper copies text to the terminal clipboard (the navis tab's `c`).
	Clipper func(text string)
	// Settings is the hub's own settings seam (the settings tab).
	LoadSettings func() (HubSettings, error)
	SaveSettings func(HubSettings) error
	OpenEditor   func(path string) error
	// Attach is where the model's attach request goes (the navi page opens a
	// peer): the caller may (re)dial the peer and bind a stream; a nil hook
	// binds the already-open stream from the fleet.
	Attach func(name string) (PeerStream, error)
}

// NewHubModel builds the model over the hub: the fleet attached and every seam
// installed. A fleet with one peer attaches it; a fleet with none is a model
// with nothing attached (the navis tab says the peer list is empty).
func NewHubModel(opts HubOptions) *tuiModel {
	var tr Transport
	for _, ps := range opts.Fleet {
		if ps.Stream != nil {
			tr = ps.Stream
			break
		}
	}
	m := NewModel(tr)
	m.SetPeerStreams(opts.Fleet)
	if opts.PeerRows != nil {
		m.SetPeers(opts.PeerRows, opts.Refresh)
	}
	if opts.FavouriteToggle != nil {
		m.SetFavouriteToggle(opts.FavouriteToggle)
	}
	if opts.Clipper != nil {
		m.SetClipper(opts.Clipper)
	}
	if opts.Attach != nil {
		m.attachHook = opts.Attach
	}
	if opts.LoadSettings != nil || opts.SaveSettings != nil || opts.OpenEditor != nil {
		m.SetHubSettings(opts.LoadSettings, opts.SaveSettings, opts.OpenEditor)
	}
	return m
}

// RunHub runs the hub TUI until the user quits (ADR 0077 decision 4). It pumps
// every fleet member's feed into the program, one PumpPeer per peer, so a
// slow UI loses only its own peer's events and one peer's dead stream cannot
// silence another's.
func RunHub(ctx context.Context, opts HubOptions) error {
	if len(opts.Fleet) == 0 {
		// Still open the program: the navis tab's empty state is the answer
		// (the peer list is empty and that names the file to edit).
		return runHubModel(ctx, NewEmptyHubModel(opts), opts)
	}
	m := NewHubModel(opts)
	return runHubModel(ctx, m, opts)
}

// RunHubModel runs an already-built hub model (the caller attached a named
// peer or installed extra seams): the program loop and the per-peer feed pumps.
func RunHubModel(ctx context.Context, m *tuiModel, opts HubOptions) error {
	return runHubModel(ctx, m, opts)
}

// NewEmptyHubModel builds a hub model with no attached stream: the navis tab
// shows the empty peer list and the settings tab shows the hub settings.
func NewEmptyHubModel(opts HubOptions) *tuiModel {
	m := newModel(nil)
	if opts.PeerRows != nil {
		m.SetPeers(opts.PeerRows, opts.Refresh)
	}
	if opts.FavouriteToggle != nil {
		m.SetFavouriteToggle(opts.FavouriteToggle)
	}
	if opts.Clipper != nil {
		m.SetClipper(opts.Clipper)
	}
	if opts.LoadSettings != nil || opts.SaveSettings != nil || opts.OpenEditor != nil {
		m.SetHubSettings(opts.LoadSettings, opts.SaveSettings, opts.OpenEditor)
	}
	return m
}

// runHubModel runs one program over the model and pumps the fleet's feeds.
func runHubModel(ctx context.Context, m *tuiModel, opts HubOptions) error {
	prog := tea.NewProgram(m,
		tea.WithAltScreen(), tea.WithoutSignalHandler(), tea.WithContext(ctx))
	pumpCtx, pumpCancel := context.WithCancel(ctx)
	defer pumpCancel()
	send := func(msg tea.Msg) { prog.Send(msg) }
	for _, ps := range opts.Fleet {
		if ps.Stream == nil {
			continue
		}
		// One pump per peer: the batch is tagged with the peer name and the
		// model folds it into that peer's namespaced page (fleet.go).
		go PumpPeer(pumpCtx, ps.Name, ps.Stream.Feed(), send)
	}
	_, err := prog.Run()
	return err
}
