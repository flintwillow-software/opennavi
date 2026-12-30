package relay

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"

	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// The relay's presence access validation and withholding (NAVI-752; ADR 0042
// decisions 5, 6, 9), over real libp2p connections: a declared table decides
// who may query and which publishers are listed, a `*` query lists only what
// the caller may see, a withheld publisher is absent from every answer, and an
// undeclared table filters nothing.

// pushPresence stores an assertion from h under its own PeerID, declaring the
// given scopes, and returns nothing (the relay acked).
func pushPresence(t *testing.T, h host.Host, relayAddr string, scopes []string, blob []byte) {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbAssert}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeStringList(s, scopes); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(time.Hour/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if err := writeFrame(s, blob); err != nil {
		t.Fatalf("assertion: %v", err)
	}
	if ack, _ := readFrame(s); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("assert submit ack = %v", ack)
	}
}

// queryPresence asks the relay for a scope from h and returns the assertion
// frames before the end marker.
func queryPresence(t *testing.T, h host.Host, relayAddr, scope string) [][]byte {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(s, []byte(scope)); err != nil {
		t.Fatalf("scope: %v", err)
	}
	var out [][]byte
	for {
		blob, err := readFrame(s)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if len(blob) == 0 {
			return out
		}
		out = append(out, blob)
	}
}

func testRelayWithPresence(t *testing.T, cfg PresenceConfig) (*Relay, string) {
	t.Helper()
	r, err := New([]libp2p.Option{
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings(
			"/ip4/127.0.0.1/udp/0/quic-v1",
			"/ip4/127.0.0.1/tcp/0",
		),
	}, WithPresence(cfg))
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	r.Start()
	t.Cleanup(r.Stop)
	var dial string
	for _, a := range r.Host().Addrs() {
		dial = a.String() + "/p2p/" + r.Host().ID().String()
		break
	}
	if dial == "" {
		t.Fatal("relay host has no dialable address")
	}
	return r, dial
}

func TestPresenceTableAccessValidation(t *testing.T) {
	publisher := testHost(t)
	allowedCaller := testHost(t)
	stranger := testHost(t)
	cfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: allowedCaller.ID().String(), Scopes: []string{"team/alpha"}}},
	}
	_, relayAddr := testRelayWithPresence(t, cfg)

	blob := []byte(`{"opaque":"published by team/alpha"}`)
	pushPresence(t, publisher, relayAddr, []string{"team/alpha"}, blob)

	// The declared caller, querying its granted scope, is listed.
	got := queryPresence(t, allowedCaller, relayAddr, "team/alpha")
	if len(got) != 1 || !bytes.Equal(got[0], blob) {
		t.Fatalf("declared caller: got %d answers %q, want the assertion", len(got), got)
	}
	// A caller the table does not name is listed to nobody.
	if got := queryPresence(t, stranger, relayAddr, "team/alpha"); len(got) != 0 {
		t.Fatalf("undeclared caller got %d answers, want none (fail closed)", len(got))
	}
	// A `*` query from an undeclared caller lists nothing either.
	if got := queryPresence(t, stranger, relayAddr, "*"); len(got) != 0 {
		t.Fatalf("undeclared caller `*` got %d answers, want none", len(got))
	}
}

func TestPresenceTableScopeGrant(t *testing.T) {
	publisherA := testHost(t)
	publisherB := testHost(t)
	caller := testHost(t)
	cfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: caller.ID().String(), Scopes: []string{"team/alpha"}}},
	}
	_, relayAddr := testRelayWithPresence(t, cfg)

	blobA := []byte(`{"n":"A"}`)
	blobB := []byte(`{"n":"B"}`)
	pushPresence(t, publisherA, relayAddr, []string{"team/alpha"}, blobA)
	pushPresence(t, publisherB, relayAddr, []string{"team/beta"}, blobB)

	// The granted scope lists its publisher.
	if got := queryPresence(t, caller, relayAddr, "team/alpha"); len(got) != 1 || !bytes.Equal(got[0], blobA) {
		t.Fatalf("granted scope: got %q", got)
	}
	// A scope outside the grant lists nothing, even though the relay holds it.
	if got := queryPresence(t, caller, relayAddr, "team/beta"); len(got) != 0 {
		t.Fatalf("out-of-grant scope got %d answers, want none", len(got))
	}
	// A `*` query lists only what the grant covers: A yes, B no.
	got := queryPresence(t, caller, relayAddr, "*")
	if len(got) != 1 || !bytes.Equal(got[0], blobA) {
		t.Fatalf("`*` query: got %d answers %q, want only A", len(got), got)
	}
}

func TestPresenceTableStarGrant(t *testing.T) {
	publisherA := testHost(t)
	publisherB := testHost(t)
	caller := testHost(t)
	cfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: caller.ID().String(), Scopes: []string{"*"}}},
	}
	_, relayAddr := testRelayWithPresence(t, cfg)

	blobA := []byte(`{"n":"A"}`)
	blobB := []byte(`{"n":"B"}`)
	pushPresence(t, publisherA, relayAddr, []string{"team/alpha"}, blobA)
	pushPresence(t, publisherB, relayAddr, []string{"fleet"}, blobB)

	if got := queryPresence(t, caller, relayAddr, "team/alpha"); len(got) != 1 {
		t.Fatalf("named scope under `*` grant: got %d", len(got))
	}
	if got := queryPresence(t, caller, relayAddr, "fleet"); len(got) != 1 {
		t.Fatalf("second named scope under `*` grant: got %d", len(got))
	}
	if got := queryPresence(t, caller, relayAddr, "*"); len(got) != 2 {
		t.Fatalf("`*` query under `*` grant: got %d answers, want 2", len(got))
	}
	// An empty scope frame is the same as `*`.
	if got := queryPresence(t, caller, relayAddr, ""); len(got) != 2 {
		t.Fatalf("empty query under `*` grant: got %d answers, want 2", len(got))
	}
}

func TestPresenceTableWithholding(t *testing.T) {
	publisher := testHost(t)
	other := testHost(t)
	caller := testHost(t)
	cfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: caller.ID().String(), Scopes: []string{"*"}}},
		Withhold: []string{publisher.ID().String()},
	}
	_, relayAddr := testRelayWithPresence(t, cfg)

	blobWithheld := []byte(`{"n":"withheld"}`)
	blobOther := []byte(`{"n":"other"}`)
	pushPresence(t, publisher, relayAddr, []string{"team/alpha"}, blobWithheld)
	pushPresence(t, other, relayAddr, []string{"team/alpha"}, blobOther)

	got := queryPresence(t, caller, relayAddr, "team/alpha")
	if len(got) != 1 || !bytes.Equal(got[0], blobOther) {
		t.Fatalf("withholding: got %d answers %q, want only the other publisher", len(got), got)
	}
	// A `*` query still omits the withheld publisher.
	got = queryPresence(t, caller, relayAddr, "*")
	if len(got) != 1 || !bytes.Equal(got[0], blobOther) {
		t.Fatalf("withholding under `*`: got %d answers %q", len(got), got)
	}
	// Withholding is a listing filter, not a ban (ADR 0042 decision 9): the
	// withheld publisher is itself an allowed caller and may still query — it
	// sees OTHER publishers, and only its own assertion is absent from the answer.
	cfg.Allow = append(cfg.Allow, PresenceAllow{Peer: publisher.ID().String(), Scopes: []string{"*"}})
	_, relayAddr2 := testRelayWithPresence(t, cfg)
	pushPresence(t, publisher, relayAddr2, []string{"team/alpha"}, blobWithheld)
	pushPresence(t, other, relayAddr2, []string{"team/alpha"}, blobOther)
	got = queryPresence(t, publisher, relayAddr2, "team/alpha")
	if len(got) != 1 || !bytes.Equal(got[0], blobOther) {
		t.Fatalf("withheld publisher as caller: got %d answers %q, want only the other publisher", len(got), got)
	}
}

func TestPresenceUndeclaredTableFiltersNothing(t *testing.T) {
	publisher := testHost(t)
	caller := testHost(t)
	// Zero PresenceConfig: no filtering, the pre-NAVI-752 behaviour.
	_, relayAddr := testRelayWithPresence(t, PresenceConfig{})

	blob := []byte(`{"opaque":"anything"}`)
	pushPresence(t, publisher, relayAddr, []string{"team/alpha"}, blob)

	if got := queryPresence(t, caller, relayAddr, "team/alpha"); len(got) != 1 || !bytes.Equal(got[0], blob) {
		t.Fatalf("undeclared table: got %q", got)
	}
	if got := queryPresence(t, caller, relayAddr, "*"); len(got) != 1 {
		t.Fatalf("undeclared table `*`: got %d answers, want 1", len(got))
	}
}

func TestPresenceDeclaredEmptyTableListsToNobody(t *testing.T) {
	publisher := testHost(t)
	caller := testHost(t)
	// A DECLARED but empty allow list is fail-closed, distinct from an absent
	// section.
	_, relayAddr := testRelayWithPresence(t, PresenceConfig{Declared: true})

	blob := []byte(`{"opaque":"x"}`)
	pushPresence(t, publisher, relayAddr, []string{"team/alpha"}, blob)

	if got := queryPresence(t, caller, relayAddr, "team/alpha"); len(got) != 0 {
		t.Fatalf("declared-empty table: got %d answers, want none", len(got))
	}
	if got := queryPresence(t, caller, relayAddr, "*"); len(got) != 0 {
		t.Fatalf("declared-empty table `*`: got %d answers, want none", len(got))
	}
}

func TestPresenceAnswerHelper(t *testing.T) {
	cases := []struct {
		name      string
		allowed   []string
		published []string
		want      string
		ok        bool
	}{
		{"star grant overlaps", []string{"*"}, []string{"team/alpha"}, "*", true},
		{"empty grant overlaps", nil, []string{"team/alpha"}, "", true},
		{"named match", []string{"team/alpha"}, []string{"team/alpha"}, "team/alpha", true},
		{"named miss", []string{"team/alpha"}, []string{"team/beta"}, "team/beta", false},
		{"star query outside grant", []string{"team/alpha"}, []string{"team/beta"}, "*", false},
		{"star query inside grant", []string{"team/alpha"}, []string{"team/alpha"}, "*", true},
		{"unscoped publisher never named", []string{"*"}, nil, "team/alpha", false},
		{"unscoped publisher under star query", []string{"*"}, nil, "*", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := presenceAnswer(c.allowed, c.published, c.want); got != c.ok {
				t.Fatalf("presenceAnswer(%v,%v,%q) = %v, want %v", c.allowed, c.published, c.want, got, c.ok)
			}
		})
	}
}

func TestLoadRelayTablePresence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "table.yaml")
	yaml := `
webhooks:
  listen: ":8080"
  routes:
    - provider: github
      navi: bastilli
      path: /webhooks/github/bastilli
      upstream: http://b:8081
      route: /github
presence:
  allow:
    - peer: 12D3KooWQYV9dGMFoRzNStwpXztXaBUjtPqi6aU76ZgUriHhKust
      scopes: [team/alpha, fleet]
  withhold:
    - 12D3KooWDpJ7As7BWAwRMfu1VU2WCqNjvq387JEYKDBj4kx6nXTN
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	wh, cfg, err := LoadRelayTable(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Declared {
		t.Fatal("presence section should be Declared")
	}
	if len(cfg.Allow) != 1 || len(cfg.Allow[0].Scopes) != 2 {
		t.Fatalf("allow = %+v", cfg.Allow)
	}
	if len(cfg.Withhold) != 1 {
		t.Fatalf("withhold = %+v", cfg.Withhold)
	}
	if wh.Listen != ":8080" || len(wh.Routes) != 1 {
		t.Fatalf("webhook half not loaded: %+v", wh)
	}

	t.Run("absent section is not declared", func(t *testing.T) {
		p := filepath.Join(dir, "no-presence.yaml")
		if err := os.WriteFile(p, []byte("webhooks:\n  listen: \":8080\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, cfg, err := LoadRelayTable(p)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if cfg.Declared {
			t.Fatal("absent presence section must not be Declared")
		}
	})
	t.Run("unknown key rejected", func(t *testing.T) {
		p := filepath.Join(dir, "bad.yaml")
		if err := os.WriteFile(p, []byte("presence:\n  allowz: []\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadRelayTable(p); err == nil {
			t.Fatal("want error for unknown key")
		}
	})
	t.Run("principal ref refused", func(t *testing.T) {
		p := filepath.Join(dir, "ref.yaml")
		if err := os.WriteFile(p, []byte("presence:\n  allow:\n    - peer: navi:bastilli\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadRelayTable(p); err == nil {
			t.Fatal("want error for a principal ref in the allow list")
		}
	})
	t.Run("bad peer id refused", func(t *testing.T) {
		p := filepath.Join(dir, "badpeer.yaml")
		if err := os.WriteFile(p, []byte("presence:\n  allow:\n    - peer: not-a-peer-id\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadRelayTable(p); err == nil {
			t.Fatal("want error for an invalid PeerID")
		}
	})
	t.Run("duplicate caller refused", func(t *testing.T) {
		p := filepath.Join(dir, "dup.yaml")
		body := "presence:\n  allow:\n    - peer: 12D3KooWQYV9dGMFoRzNStwpXztXaBUjtPqi6aU76ZgUriHhKust\n    - peer: 12D3KooWQYV9dGMFoRzNStwpXztXaBUjtPqi6aU76ZgUriHhKust\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadRelayTable(p); err == nil {
			t.Fatal("want error for a duplicated caller")
		}
	})
	t.Run("missing file", func(t *testing.T) {
		if _, _, err := LoadRelayTable(filepath.Join(dir, "nope.yaml")); err == nil {
			t.Fatal("want error for a missing file")
		}
	})
}
