package cli

import (
	"context"
	"fmt"
	"sync/atomic"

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

	peersFile, err := hub.LoadPeers(peersPath)
	if err != nil {
		return err
	}
	settings, err := hub.LoadSettings(settingsPath)
	if err != nil {
		return err
	}

	rt, err := newHubRuntime(ctx, peersFile, settings, peersPath, settingsPath)
	if err != nil {
		return err
	}
	defer rt.Close()

	// One dial pass to fill the fleet before the first frame: an unreachable
	// peer records its reason, it does not stop the UI.
	rt.mgr.Refresh(ctx)

	fleet := peerStreams(rt.mgr.Peers())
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

	opts := rt.options(ctx, fleet)
	model := tui.NewHubModel(opts)
	if attachPeer != "" {
		model.AttachPeer(attachPeer)
	}
	return tui.RunHubModel(ctx, model, opts)
}

// hubRuntime is the hub as `opennavi portal tui` builds it: the PeerManager,
// the optional relay Discovery, the settings document and the paths they were
// loaded from. It is a value so a test can build one over temp files and drive
// the fleet without opening a terminal.
type hubRuntime struct {
	mgr          *hub.PeerManager
	disc         *hub.Discovery
	settings     *hub.Settings
	peersFile    *hub.PeersFile
	peersPath    string
	settingsPath string
	// refreshing guards the TUI's `r` refresh against stacking dials.
	refreshing atomic.Bool
}

// newHubRuntime builds the manager over the loaded peer list and settings, plus
// a Discovery when the operator pinned a trust store AND declared relay peers
// (ADR 0042/0074/0075 — the fail-closed default otherwise: a hand-listed fleet
// needs neither).
func newHubRuntime(ctx context.Context, peersFile *hub.PeersFile, settings *hub.Settings, peersPath, settingsPath string) (*hubRuntime, error) {
	mgr := hub.NewPeerManager(peersFile.Peers, settings, hub.StateDir())
	mgr.ApplyCache()
	rt := &hubRuntime{mgr: mgr, settings: settings, peersFile: peersFile, peersPath: peersPath, settingsPath: settingsPath}
	if len(peersFile.Peers) > 0 {
		trust, terr := hub.LoadTrustSource(hub.TrustPath())
		if terr != nil {
			mgr.Close()
			return nil, terr
		}
		if trust != nil {
			d, derr := hub.NewDiscoveryWithDialer(peersFile.Peers, trust, settings, nil, peersFile.RelayDialURL)
			if derr != nil {
				mgr.Close()
				return nil, derr
			}
			if d.Enabled() {
				rt.disc = d
				mgr.SetDiscovery(d)
			} else {
				// A host that could not be built because there is no default
				// credential: discovery is off, the fleet is the hand-listed
				// peers (the fail-closed default).
				_ = d.Close()
			}
		}
	}
	return rt, nil
}

// Close drops the hub's streams and shuts the discovery host down.
func (rt *hubRuntime) Close() {
	rt.mgr.Close()
	if rt.disc != nil {
		_ = rt.disc.Close()
	}
}

// options projects the runtime into the TUI's hub seams (ADR 0077 decision 4):
// the peer rows, the favourite pin persisted to settings.yaml, the settings
// tab's load/save/editor, and the attach hook that re-dials a peer the fleet
// has no stream for yet.
func (rt *hubRuntime) options(ctx context.Context, fleet []tui.PeerStream) tui.HubOptions {
	settings := rt.settings
	return tui.HubOptions{
		Fleet: fleet,
		PeerRows: func() []tui.PeerRow {
			return rt.mgr.PeerRows(settings.IsFavourite)
		},
		Refresh: func() {
			// One refresh at a time: pressing `r` twice must not stack dials.
			if rt.refreshing.CompareAndSwap(false, true) {
				go func() {
					defer rt.refreshing.Store(false)
					rt.mgr.Refresh(ctx)
				}()
			}
		},
		FavouriteToggle: func(name string) bool {
			pin := settings.ToggleFavourite(name)
			_ = hub.SaveSettings(rt.settingsPath, settings)
			return pin
		},
		Clipper: nil,
		LoadSettings: func() (tui.HubSettings, error) {
			return hub.SettingsToTUI(settings, rt.peersPath), nil
		},
		SaveSettings: func(v tui.HubSettings) error {
			next := hub.SettingsFromTUI(v, settings)
			if err := hub.SaveSettings(rt.settingsPath, next); err != nil {
				return err
			}
			*settings = *next
			return nil
		},
		OpenEditor: hub.OpenInEditor,
		Attach: func(name string) (tui.PeerStream, error) {
			st, ok := rt.mgr.Get(name)
			if !ok {
				return tui.PeerStream{}, fmt.Errorf("unknown peer %q", name)
			}
			if st.Stream == nil {
				s, err := rt.mgr.Attach(ctx, name)
				if err != nil {
					return tui.PeerStream{}, err
				}
				st, _ = rt.mgr.Get(name)
				return tui.PeerStream{Name: name, Status: string(st.Status), Stream: s}, nil
			}
			return tui.PeerStream{Name: name, Status: string(st.Status), Stream: st.Stream}, nil
		},
	}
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
