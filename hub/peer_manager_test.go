package hub

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/navi"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// boundAddressed is the optional capability a served portal implements to
// report its actual bound address (port 0 tests read it).
type boundAddressed interface {
	BoundAddr() string
}

// startTestNavi starts a navi that serves a portal through navi.WithPortal
// (with an allow-all authenticator so the test needs no key material), and
// returns its gateway URL once it is serving.
func startTestNavi(t *testing.T, name string, enqueue ...string) (string, func()) {
	t.Helper()
	provider := llm.NewMockProvider(mockStream("pong"))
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
	for i, prompt := range enqueue {
		if err := n.Thoughts.Enqueue(&thought.Thought{
			ID: fmt.Sprintf("t%d", i+1), Prompt: prompt, Priority: 4, Status: thought.ThoughtPending,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n.Serving() {
			break
		}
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

func TestPeerManagerRefreshTracksAReachableNavi(t *testing.T) {
	clearHubEnv(t)
	url, stop := startTestNavi(t, "keeper")
	defer stop()

	m := NewPeerManager([]Peer{{Name: "keeper", URL: url, Kind: KindNavi}}, DefaultSettings(), "")
	m.Refresh(context.Background())

	st, ok := m.Get("keeper")
	if !ok {
		t.Fatal("keeper not tracked")
	}
	if st.Status != StatusIdle && st.Status != StatusBusy {
		t.Fatalf("status = %q, want idle or busy (reachable)", st.Status)
	}
	if st.Queue == nil {
		t.Fatal("queue stats missing for a reachable navi")
	}
	if st.Stale {
		t.Fatal("a reachable navi must not be marked stale")
	}
	if st.LastSeen.IsZero() {
		t.Fatal("LastSeen not set")
	}
	if st.NameFromSurface != "keeper" {
		t.Fatalf("NameFromSurface = %q, want keeper", st.NameFromSurface)
	}
}

func TestPeerManagerUnreachableKeepsStaleCache(t *testing.T) {
	clearHubEnv(t)
	url, stop := startTestNavi(t, "keeper")
	stateDir := t.TempDir()
	m := NewPeerManager([]Peer{{Name: "keeper", URL: url, Kind: KindNavi}}, DefaultSettings(), stateDir)
	m.Refresh(context.Background())

	// Stop the navi: the peer is now unreachable, and the manager keeps the
	// last-known stats as stale.
	stop()
	m.Refresh(context.Background())
	st, _ := m.Get("keeper")
	if st.Status != StatusUnreachable {
		t.Fatalf("status after the navi stopped = %q, want unreachable", st.Status)
	}
	if !st.Stale {
		t.Fatal("last-known stats must be marked stale when the peer is unreachable")
	}
	if st.Queue == nil {
		t.Fatal("last-known queue stats were dropped instead of kept as stale")
	}

	// A fresh manager seeded from the state cache shows the same stale stats
	// before its first refresh.
	m2 := NewPeerManager([]Peer{{Name: "keeper", URL: url, Kind: KindNavi}}, DefaultSettings(), stateDir)
	m2.ApplyCache()
	cached, _ := m2.Get("keeper")
	if cached.Queue == nil || !cached.Stale {
		t.Fatalf("state cache seed = %+v, want stale last-known stats", cached)
	}
	if !filepath.IsAbs(stateDir) {
		t.Fatal("sanity")
	}
}

func TestPeerManagerRelayIsTrackedWithoutStats(t *testing.T) {
	clearHubEnv(t)
	m := NewPeerManager([]Peer{{Name: "home-relay", URL: "https://relay.example", Kind: KindRelay, Scopes: []string{"*"}}}, DefaultSettings(), "")
	m.Refresh(context.Background())
	st, _ := m.Get("home-relay")
	if st.Kind != KindRelay {
		t.Fatalf("kind = %q, want relay", st.Kind)
	}
	if st.Queue != nil || st.Memory != nil {
		t.Fatal("a relay peer exposes no queue/memory stats")
	}
}

// mockStream scripts one assistant turn's stream events for the mock provider.
func mockStream(content string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.StreamEventContentDelta, Content: content},
		{Type: llm.StreamEventStop},
	}
}
