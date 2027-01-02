package cli

import (
	"context"
	"fmt"

	"github.com/flintwillow-software/opennavi/hub"
	"github.com/flintwillow-software/opennavi/portal/tui"
)

// This file is the hub runtime for `opennavi portal tui` (NAVI-1040, ADR 0077
// decision 4): load the operator's peer list, build the hub's PeerManager
// (plus a Discovery when a trust store and a default credential exist), open
// the streams, and hand the fleet + the hub's own seams to the TUI.
//
// The TUI itself (portal/tui) does not import hub; this file is the one place
// the two meet, and it lives in navi/cli — the same package that owns the
// one-nav client roles — so `opennavi portal tui` and a navi binary's own
// `portal` command share the runtime.

// RunHub is the `portal tui` client: the hub over the operator's peer list.
// A named peer (--peer) does NOT narrow the hub to that peer — it starts with
// that peer ATTACHED (a convenience over the degenerate fleet, not a second
// mode). The whole fleet is always dialled.
func RunHub(ctx context.Context, attachPeer string) error {
	peersPath := hub.PeersPath()
	settingsPath := hub.SettingsPath()
	stateDir := hub.StateDir()

	peersFile, err := hub.LoadPeers(peersPath)
	if err != nil {
		return err
	}
	settings, err := hub.LoadSettings(settingsPath)
	if err != nil {
		return err
	}

	mgr := hub.NewPeerManager(peersFile.Peers, settings, stateDir)
	mgr.ApplyCache()

	// Relay discovery (ADR 0042/0074/0075): only when the operator pinned a
	// trust store and declared relay peers. A hand-listed fleet needs neither.
	var disc *hub.Discovery
	if len(peersFile.Peers) > 0 {
		if trust, terr := hub.LoadTrustSource(hub.TrustPath()); terr != nil {
			return terr
		} else if trust != nil {
			d, derr := hub.NewDiscoveryWithDialer(peersFile.Peers, trust, settings, nil, peersFile.RelayDialURL)
			if derr != nil {
				return derr
			}
			if d.Enabled() {
				disc = d
				mgr.SetDiscovery(disc)
				defer disc.Close()
			}
		}
	}
	defer mgr.Close()

	// One dial pass to fill the fleet before the first frame: an unreachable
	// peer records its reason, it does not stop the UI.
	mgr.Refresh(ctx)

	fleet := peerStreams(mgr.Peers())
	// A named peer starts attached; the fleet is dialled either way.
	if attachPeer != "" {
		found := false
		for _, ps := range fleet {
			if ps.Name == attachPeer {
				found = true
				break
			}
		}
		if !found {
			// The peer may be in the list but unreachable (no stream): the
			// attach is a no-op with a status line, not a refusal to start.
			for _, p := range peersFile.Peers {
				if p.Name == attachPeer {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("unknown peer %q — not in %s", attachPeer, peersPath)
			}
		}
	}

	opts := tui.HubOptions{
		Fleet: fleet,
		PeerRows: func() []tui.PeerRow {
			return mgr.PeerRows(settings.IsFavourite)
		},
		Refresh: func() { go mgr.Refresh(ctx) },
		FavouriteToggle: func(name string) bool {
			pin := settings.ToggleFavourite(name)
			if err := hub.SaveSettings(settingsPath, settings); err != nil {
				return pin
			}
			return pin
		},
		Clipper: nil,
		LoadSettings: func() (tui.HubSettings, error) {
			return hub.SettingsToTUI(settings, peersPath), nil
		},
		SaveSettings: func(v tui.HubSettings) error {
			next := hub.SettingsFromTUI(v, settings)
			if err := hub.SaveSettings(settingsPath, next); err != nil {
				return err
			}
			*settings = *next
			return nil
		},
		OpenEditor: hub.OpenInEditor,
		Attach: func(name string) (tui.PeerStream, error) {
			st, ok := mgr.Get(name)
			if !ok {
				return tui.PeerStream{}, fmt.Errorf("unknown peer %q", name)
			}
			if st.Stream == nil {
				s, err := mgr.Attach(ctx, name)
				if err != nil {
					return tui.PeerStream{}, err
				}
				return tui.PeerStream{Name: name, Status: string(st.Status), Stream: s}, nil
			}
			return tui.PeerStream{Name: name, Status: string(st.Status), Stream: st.Stream}, nil
		},
	}

	model := tui.NewHubModel(opts)
	if attachPeer != "" {
		model.AttachPeer(attachPeer)
	}
	return tui.RunHubModel(ctx, model, opts)
}

// peerStreams projects the hub's peer states into the TUI's fleet: one entry
// per navi peer the hub holds an open stream for. A relay has no stream and
// is not in the list (it is still in the PeerRows projection the navis tab
// reads).
func peerStreams(states []hub.PeerState) []tui.PeerStream {
	out := make([]tui.PeerStream, 0, len(states))
	for _, st := range states {
		if st.Kind == hub.KindRelay || st.Stream == nil {
			continue
		}
		out = append(out, tui.PeerStream{
			Name:   st.Name,
			Status: string(st.Status),
			Stream: st.Stream,
		})
	}
	return out
}

// HubAddressHint is printed before the TUI starts: which peer list and how
// many navis the hub dialled. It is an orienting line on stdout before the
// alt-screen takes over.
func HubAddressHint(peersPath string, n int) string {
	word := "navis"
	if n == 1 {
		word = "navi"
	}
	return fmt.Sprintf("hub: %d %s from %s", n, word, peersPath)
}
