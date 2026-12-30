package hub

import (
	"strings"
	"testing"
	"time"
)

// TestPeerRowsProjectsStatesIntoFleetRows: PeerManager.PeerRows is the one
// bridge the home fleet grid (NAVI-747) and the navis tab read: status word,
// queue/memory stats rendered compactly, the favourite pin read from settings,
// and the last-seen time a stale row shows its age from.
func TestPeerRowsProjectsStatesIntoFleetRows(t *testing.T) {
	settings := DefaultSettings()
	settings.ToggleFavourite("bastilli")
	m := NewPeerManager([]Peer{
		{Name: "bastilli", URL: "http://10.0.0.51:8090", Kind: KindNavi},
		{Name: "home-relay", URL: "https://relay.example", Kind: KindRelay},
	}, settings, "")
	seen := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	m.mu.Lock()
	st := m.byName["bastilli"]
	st.Status = StatusBusy
	st.Queue = &QueueStats{Running: 2, Pending: 3, Awaiting: 1}
	st.Memory = &MemoryStats{HasMemory: true, Percent: 41, Notes: 1200}
	st.LastSeen = seen
	m.byName["home-relay"] = &PeerState{Name: "home-relay", Kind: KindRelay, Via: "local",
		Endpoint: "https://relay.example", Status: StatusIdle}
	m.mu.Unlock()

	rows := m.PeerRows(settings.IsFavourite)
	if len(rows) != 2 {
		t.Fatalf("PeerRows returned %d rows, want 2", len(rows))
	}
	b := rows[0]
	if b.Name != "bastilli" || b.Kind != KindNavi || b.Status != "busy" || !b.Favourite {
		t.Errorf("navi row = %+v, want bastilli/navi/busy/favourite", b)
	}
	if b.Queue != "2 running · 3 pending · 1 awaiting" {
		t.Errorf("queue = %q, want the running/pending/awaiting summary", b.Queue)
	}
	if b.Memory != "41%" || b.MemNotes != "1.2k" {
		t.Errorf("memory = %q / %q, want 41%% / 1.2k", b.Memory, b.MemNotes)
	}
	if !b.LastSeen.Equal(seen) {
		t.Errorf("LastSeen = %v, want %v", b.LastSeen, seen)
	}

	relay := rows[1]
	if relay.Name != "home-relay" || relay.Kind != KindRelay || relay.Favourite {
		t.Errorf("relay row = %+v, want relay, not favourite", relay)
	}
	if relay.Queue != "" || relay.Memory != "" || relay.MemNotes != "" {
		t.Errorf("relay row invents stats: %+v", relay)
	}
}

// TestPeerRowsQueueFormatting pins the compact queue summary: the UX doc's
// home box shows `2 running · 3 pending`, and an idle navi shows `0/0`.
func TestPeerRowsQueueFormatting(t *testing.T) {
	cases := []struct {
		q    QueueStats
		want string
	}{
		{QueueStats{Running: 2, Pending: 3}, "2 running · 3 pending"},
		{QueueStats{Awaiting: 1}, "1 awaiting"},
		{QueueStats{}, "0/0"},
	}
	for _, c := range cases {
		if got := formatQueueStats(&c.q); got != c.want {
			t.Errorf("formatQueueStats(%+v) = %q, want %q", c.q, got, c.want)
		}
	}
	if got := itoaShort(1200); !strings.HasSuffix(got, "k") {
		t.Errorf("itoaShort(1200) = %q, want a k-suffixed count", got)
	}
}

// TestPeerRowsRelayScopesAndQueueShort: a relay row carries its declared
// scopes (or `*` for "everything I may see"), and a navi row carries the
// compact queue summary the navis table shows beside the descriptive one.
func TestPeerRowsRelayScopesAndQueueShort(t *testing.T) {
	settings := DefaultSettings()
	m := NewPeerManager([]Peer{
		{Name: "bastilli", URL: "http://10.0.0.51:8090", Kind: KindNavi},
		{Name: "home-relay", URL: "https://relay.example", Kind: KindRelay, Scopes: []string{"team/alpha", "team/beta"}},
		{Name: "all-relay", URL: "https://relay2.example", Kind: KindRelay},
	}, settings, "")
	m.mu.Lock()
	m.byName["bastilli"].Status = StatusBusy
	m.byName["bastilli"].Queue = &QueueStats{Running: 2, Pending: 3}
	m.mu.Unlock()

	rows := m.PeerRows(settings.IsFavourite)
	if rows[0].QueueShort != "2/3" {
		t.Errorf("QueueShort = %q, want 2/3", rows[0].QueueShort)
	}
	if rows[1].Scopes != "team/alpha, team/beta" {
		t.Errorf("relay scopes = %q, want the declared list", rows[1].Scopes)
	}
	if rows[2].Scopes != "*" {
		t.Errorf("relay with no declared scopes = %q, want *", rows[2].Scopes)
	}
	if rows[0].Scopes != "" {
		t.Errorf("navi row carries scopes: %q", rows[0].Scopes)
	}
}
