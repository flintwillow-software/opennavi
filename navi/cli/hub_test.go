package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/hub"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/navi"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/tui"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// The hub runtime e2e (NAVI-1046): TWO REAL gateway servers, the hub runtime
// built the way `opennavi portal tui` builds it, and the fleet driven over
// them. The model is driven directly (the TUI is interactive and cannot be
// driven headless): the streams are real gateway clients.

type boundAddressed interface{ BoundAddr() string }

func startRealNavi(t *testing.T, name, prompt string) (string, func()) {
	t.Helper()
	provider := llm.NewMockProvider([]llm.StreamEvent{
		{Type: llm.StreamEventContentDelta, Content: "pong"},
		{Type: llm.StreamEventStop},
	})
	n := navi.New(name,
		navi.WithProvider(provider),
		navi.WithWorkers(1),
		navi.WithPlanCloseCheck(false),
		navi.WithPortalAuthenticator(portal.AllowAllAuthenticator(principal.MustParse("navi:"+name))),
		navi.WithPortal("127.0.0.1:0"),
	)
	if err := n.Datastores.Add(inmem.Candidate()); err != nil {
		t.Fatal(err)
	}
	if prompt != "" {
		if err := n.Thoughts.Enqueue(&thought.Thought{
			ID: name + "-t1", Prompt: prompt, Priority: 4, Status: thought.ThoughtPending,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !n.Serving() {
		time.Sleep(2 * time.Millisecond)
	}
	if !n.Serving() {
		cancel()
		t.Fatal("navi never reported serving")
	}
	var url string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range n.Portals.All() {
			if b, ok := p.(boundAddressed); ok && b.BoundAddr() != "" {
				url = "http://" + b.BoundAddr()
			}
		}
		if url != "" {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if url == "" {
		cancel()
		t.Fatal("the served portal never bound an address")
	}
	return url, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("navi Run did not return after cancellation")
		}
	}
}

// newTestHubRuntime builds the runtime over a temp peers.yaml (no trust store,
// no default credential → discovery off, the fail-closed default).
func newTestHubRuntime(t *testing.T, peersYAML string) (*hubRuntime, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(hub.EnvConfigDir, dir)
	t.Setenv(hub.EnvStateDir, filepath.Join(dir, "state"))
	t.Setenv(hub.EnvPeers, "")
	t.Setenv(hub.EnvSettings, "")
	t.Setenv(hub.EnvTrust, "")
	peersPath := filepath.Join(dir, "peers.yaml")
	settingsPath := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(peersPath, []byte(peersYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	pf, err := hub.LoadPeers(peersPath)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := hub.LoadSettings(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newHubRuntime(context.Background(), pf, settings, peersPath, settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	return rt, dir
}

// TestHubRuntimeOverTwoRealNavis: the runtime dials both real navis, the fleet
// has two streams, the model merges both queues with each row tagged with its
// navi, the drill-down switches the attached peer, and every peer is
// reachable.
func TestHubRuntimeOverTwoRealNavis(t *testing.T) {
	bastilliURL, stopB := startRealNavi(t, "bastilli", "bastilli work")
	defer stopB()
	tutoreURL, stopT := startRealNavi(t, "tutore", "tutore work")
	defer stopT()

	rt, _ := newTestHubRuntime(t, fmt.Sprintf("peers:\n  - name: bastilli\n    url: %s\n  - name: tutore\n    url: %s\n", bastilliURL, tutoreURL))
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt.mgr.Refresh(ctx)

	fleet := peerStreams(rt.mgr.Peers())
	if len(fleet) != 2 {
		t.Fatalf("fleet = %d streams, want 2 (bastilli, tutore); peers=%+v", len(fleet), rt.mgr.Peers())
	}
	opts := rt.options(ctx, fleet)
	m := tui.NewHubModel(opts)
	tui.ThemeForTest(m)
	if got := m.Attached(); got == "" {
		t.Fatal("no attached peer")
	}
	m.ShowQueueTab()
	seen := map[string]string{}
	for _, r := range m.QueueRows() {
		seen[r.ID] = r.Navi
	}
	if len(seen) != 2 {
		t.Fatalf("merged queue over two real navis = %v, want one row from each", seen)
	}
	for id, nv := range seen {
		if nv != "bastilli" && nv != "tutore" {
			t.Errorf("row %q navi = %q, want bastilli or tutore", id, nv)
		}
	}
	m.OpenNaviPage("tutore")
	if m.Attached() != "tutore" {
		t.Errorf("attached after opening tutore's navi page = %q, want tutore", m.Attached())
	}
	m.OpenNaviPage("bastilli")
	if m.Attached() != "bastilli" {
		t.Errorf("attached after opening bastilli's navi page = %q, want bastilli", m.Attached())
	}
	for _, p := range opts.PeerRows() {
		if p.Status != "busy" && p.Status != "idle" && p.Status != "degraded" {
			t.Errorf("fleet row %s status = %q, want a reachable word", p.Name, p.Status)
		}
	}
}

// TestHubRuntimeDiscoversARelayPeerIsNotAPortal: a relay entry is in the peers
// table but never becomes a stream (a relay has no portal stream) — the fleet
// is the navi peers only, and the relay row is still listed.
func TestHubRuntimeDiscoversARelayPeerIsNotAPortal(t *testing.T) {
	bastilliURL, stop := startRealNavi(t, "bastilli", "work")
	defer stop()
	rt, _ := newTestHubRuntime(t, fmt.Sprintf("peers:\n  - name: bastilli\n    url: %s\n  - name: home-relay\n    kind: relay\n    url: /ip4/127.0.0.1/tcp/7300/p2p/abc\n    scopes: [\"*\"]\n", bastilliURL))
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt.mgr.Refresh(ctx)
	fleet := peerStreams(rt.mgr.Peers())
	if len(fleet) != 1 || fleet[0].Name != "bastilli" {
		t.Fatalf("fleet = %v, want only bastilli (the relay has no portal stream)", fleet)
	}
	rows := rt.mgr.PeerRows(nil)
	if len(rows) != 2 {
		t.Fatalf("peers table rows = %d, want 2 (bastilli + the relay)", len(rows))
	}
	found := false
	for _, r := range rows {
		if r.Name == "home-relay" && r.Kind == hub.KindRelay {
			found = true
		}
	}
	if !found {
		t.Error("the relay row is missing from the fleet table")
	}
}
