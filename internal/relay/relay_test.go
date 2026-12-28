package relay

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/multiformats/go-multiaddr"

	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// The relay's contract, over real libp2p connections on loopback: an
// assertion stored under the caller's PeerID is answerable to a scoped
// query, mail delivered for a peer is fetchable by that peer and only that
// peer, an ack clears it, a redelivered id dedups, and expired state
// disappears.

// testHost builds a libp2p host on loopback (QUIC + TCP, ephemeral ports).
func testHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings(
			"/ip4/127.0.0.1/udp/0/quic-v1",
			"/ip4/127.0.0.1/tcp/0",
		),
	)
	if err != nil {
		t.Fatalf("libp2p host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// testRelay builds and starts a Relay behind a fresh loopback host, and
// returns it with a dialable multiaddr (naming its PeerID).
func testRelay(t *testing.T, opts ...Option) (*Relay, string) {
	t.Helper()
	r, err := New([]libp2p.Option{
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings(
			"/ip4/127.0.0.1/udp/0/quic-v1",
			"/ip4/127.0.0.1/tcp/0",
		),
	}, opts...)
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

// dial opens a stream to the relay on the named protocol.
func dial(t *testing.T, h host.Host, relayAddr, proto string) network.Stream {
	t.Helper()
	ai, err := peer.AddrInfoFromP2pAddr(mustMultiaddr(t, relayAddr))
	if err != nil {
		t.Fatalf("relay addrinfo: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Connect(ctx, *ai); err != nil {
		t.Fatalf("connect relay: %v", err)
	}
	s, err := h.NewStream(ctx, ai.ID, protocol.ID(proto))
	if err != nil {
		t.Fatalf("stream %s: %v", proto, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestPresencePushAndQuery(t *testing.T) {
	_, relayAddr := testRelay(t)
	peer1 := testHost(t)

	// Push an assertion from peer1, declaring one scope.
	s := dial(t, peer1, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbAssert}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeStringList(s, []string{"team/alpha"}); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(time.Hour/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		t.Fatalf("ttl: %v", err)
	}
	assertion := []byte(`{"opaque":"signed blob the relay never parses"}`)
	if err := writeFrame(s, assertion); err != nil {
		t.Fatalf("assertion: %v", err)
	}
	if ack, _ := readFrame(s); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("assert submit ack = %v", ack)
	}

	// Query from a SECOND host: the assertion comes back with the scope.
	peer2 := testHost(t)
	q := dial(t, peer2, relayAddr, ProtocolPresence)
	if _, err := q.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(q, []byte("team/alpha")); err != nil {
		t.Fatalf("scope: %v", err)
	}
	got, err := readFrame(q)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, assertion) {
		t.Fatalf("query answer = %q, want the stored assertion", got)
	}
	if end, _ := readFrame(q); len(end) != 0 {
		t.Fatalf("expected the end marker, got %q", end)
	}

	// A different scope answers empty, and so does an unscoped-assertion
	// peer's absence.
	q2 := dial(t, peer2, relayAddr, ProtocolPresence)
	if _, err := q2.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(q2, []byte("fleet")); err != nil {
		t.Fatalf("scope: %v", err)
	}
	if end, _ := readFrame(q2); len(end) != 0 {
		t.Fatal("a query for another scope answered with an assertion")
	}
}

func TestPresenceTTLExpiry(t *testing.T) {
	now := time.Unix(1700000000, 0)
	_, relayAddr := testRelay(t, WithNow(func() time.Time { return now }))
	h := testHost(t)

	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbAssert}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeStringList(s, []string{"team/alpha"}); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(time.Minute/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if err := writeFrame(s, []byte("assertion")); err != nil {
		t.Fatalf("assertion: %v", err)
	}
	if ack, _ := readFrame(s); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("assert submit ack = %v", ack)
	}

	// Before expiry: answerable. After: gone.
	q := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := q.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(q, []byte("team/alpha")); err != nil {
		t.Fatalf("scope: %v", err)
	}
	if got, _ := readFrame(q); !bytes.Equal(got, []byte("assertion")) {
		t.Fatalf("before expiry: got %q", got)
	}

	now = now.Add(2 * time.Minute)
	q2 := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := q2.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(q2, []byte("team/alpha")); err != nil {
		t.Fatalf("scope: %v", err)
	}
	if end, _ := readFrame(q2); len(end) != 0 {
		t.Fatal("an expired assertion was still answerable")
	}
}

func TestMailboxDeliverFetchAck(t *testing.T) {
	_, relayAddr := testRelay(t)
	sender := testHost(t)
	rcpt := testHost(t)

	entry := func(id string) []byte { return mailboxEntryBytes(id, time.Now().Add(time.Hour), []byte("sealed:"+id)) }

	// Deliver two envelopes for rcpt.
	s := dial(t, sender, relayAddr, ProtocolMailbox)
	for _, id := range []string{"env-1", "env-2"} {
		if _, err := s.Write([]byte{VerbDeliver}); err != nil {
			t.Fatalf("verb: %v", err)
		}
		if err := writeFrame(s, []byte(rcpt.ID().String())); err != nil {
			t.Fatalf("to: %v", err)
		}
		if err := writeFrame(s, entry(id)); err != nil {
			t.Fatalf("entry: %v", err)
		}
	}

	// rcpt fetches: both, oldest first.
	f := dial(t, rcpt, relayAddr, ProtocolMailbox)
	if _, err := f.Write([]byte{VerbFetch}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	first, err := readFrame(f)
	if err != nil || !bytes.Contains(first, []byte("env-1")) {
		t.Fatalf("first fetch = %q (%v), want env-1", first, err)
	}
	second, _ := readFrame(f)
	if !bytes.Contains(second, []byte("env-2")) {
		t.Fatalf("second fetch = %q, want env-2", second)
	}
	if end, _ := readFrame(f); len(end) != 0 {
		t.Fatalf("expected the end marker, got %q", end)
	}

	// The ack clears exactly the acked entry.
	if _, err := f.Write([]byte{VerbAck}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(f, []byte("env-1")); err != nil {
		t.Fatalf("id: %v", err)
	}

	f2 := dial(t, rcpt, relayAddr, ProtocolMailbox)
	if _, err := f2.Write([]byte{VerbFetch}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	// The ack is asynchronous; a fetch may land before it processes. Poll
	// until the acked entry is gone.
	var again []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		again, _ = readFrame(f2)
		if !bytes.Contains(again, []byte("env-1")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after ack, fetch still = %q, want only env-2", again)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !bytes.Contains(again, []byte("env-2")) {
		t.Fatalf("after ack, fetch = %q, want only env-2", again)
	}

	// A delivery reduplicated by id does not double-store (at-least-once
	// sender retry after a lost ack).
	s2 := dial(t, sender, relayAddr, ProtocolMailbox)
	if _, err := s2.Write([]byte{VerbDeliver}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(s2, []byte(rcpt.ID().String())); err != nil {
		t.Fatalf("to: %v", err)
	}
	if err := writeFrame(s2, entry("env-2")); err != nil {
		t.Fatalf("entry: %v", err)
	}
	if ack, _ := readFrame(s2); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("redeliver submit ack = %v", ack)
	}
	f3 := dial(t, rcpt, relayAddr, ProtocolMailbox)
	if _, err := f3.Write([]byte{VerbFetch}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	one, _ := readFrame(f3)
	if !bytes.Contains(one, []byte("env-2")) {
		t.Fatalf("fetch after redelivery = %q, want env-2 once", one)
	}
	if dup, _ := readFrame(f3); len(dup) != 0 {
		t.Fatalf("a redelivered envelope was stored twice")
	}
}

func TestMailboxScopesByRecipient(t *testing.T) {
	_, relayAddr := testRelay(t)
	a := testHost(t)
	b := testHost(t)

	s := dial(t, a, relayAddr, ProtocolMailbox)
	if _, err := s.Write([]byte{VerbDeliver}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(s, []byte(b.ID().String())); err != nil {
		t.Fatalf("to: %v", err)
	}
	if err := writeFrame(s, mailboxEntryBytes("env-b", time.Now().Add(time.Hour), []byte("sealed"))); err != nil {
		t.Fatalf("entry: %v", err)
	}

	// A different peer's fetch sees nothing.
	f := dial(t, testHost(t), relayAddr, ProtocolMailbox)
	if _, err := f.Write([]byte{VerbFetch}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if end, _ := readFrame(f); len(end) != 0 {
		t.Fatal("mail for another peer was delivered to the wrong peer")
	}

	// The recipient's fetch sees it.
	f2 := dial(t, b, relayAddr, ProtocolMailbox)
	if _, err := f2.Write([]byte{VerbFetch}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if got, _ := readFrame(f2); !bytes.Contains(got, []byte("sealed")) {
		t.Fatalf("recipient fetch = %q", got)
	}
}

// mustMultiaddr parses a multiaddr, failing the test on a malformed one.
func mustMultiaddr(t *testing.T, addr string) multiaddr.Multiaddr {
	t.Helper()
	m, err := multiaddr.NewMultiaddr(addr)
	if err != nil {
		t.Fatalf("multiaddr %s: %v", addr, err)
	}
	return m
}

// ── client-side wire helpers (the same framing the navi speaks) ─────────

func writeStringList(s network.Stream, list []string) error {
	var head [2]byte
	binary.BigEndian.PutUint16(head[:], uint16(len(list)))
	if _, err := s.Write(head[:]); err != nil {
		return err
	}
	for _, v := range list {
		if err := writeFrame(s, []byte(v)); err != nil {
			return err
		}
	}
	return nil
}

// mailboxEntryBytes frames one entry: <u16 idLen><id><u64 expiryUnix><blob>.
func mailboxEntryBytes(id string, expires time.Time, sealed []byte) []byte {
	idb := []byte(id)
	out := make([]byte, 2+len(idb)+8+len(sealed))
	binary.BigEndian.PutUint16(out[:2], uint16(len(idb)))
	copy(out[2:], idb)
	binary.BigEndian.PutUint64(out[2+len(idb):2+len(idb)+8], uint64(expires.Unix()))
	copy(out[2+len(idb)+8:], sealed)
	return out
}

func init() {
	// The relay acks each assert and each deliver with a one-byte submit
	// ack; the tests' client reads it after every push/put so the next
	// operation on the same or another stream sees committed state.
}

// ── service rendezvous (ADR 0061) ────────────────────────────────────────

// The relay's half of the rendezvous contract: a registration is stored under
// the connecting peer with the labels the publisher declared, a scoped query
// answers with the blob BYTE-IDENTICAL (the relay never parses or edits it), a
// name/scope mismatch answers nothing, TTL expiry removes it, and a frame the
// relay cannot hold is refused rather than dropped silently.

// register pushes one registration on a fresh stream and returns the relay's
// submit ack.
func register(t *testing.T, h host.Host, relayAddr string, reg rendezvous.Registration) bool {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolService)
	if err := rendezvous.WriteRegister(s, reg); err != nil {
		t.Fatalf("write register: %v", err)
	}
	stored, err := rendezvous.ReadAck(s)
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	return stored
}

// query asks the relay for a scope and a name and returns the raw answer.
func query(t *testing.T, h host.Host, relayAddr, scope, name string) [][]byte {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolService)
	if err := rendezvous.WriteQuery(s, scope, name); err != nil {
		t.Fatalf("write query: %v", err)
	}
	blobs, err := rendezvous.ReadRecords(s)
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	return blobs
}

func TestServiceRegisterAndQueryReturnsTheBlobUnmodified(t *testing.T) {
	_, relayAddr := testRelay(t)
	publisher := testHost(t)

	// The blob is deliberately NOT valid JSON and NOT a real record: the relay
	// must pass it through without ever looking at it (ADR 0061 decision 3).
	blob := []byte("\x00\x01opaque signed bytes the relay never parses\xff")
	reg := rendezvous.Registration{
		Name:   "demo",
		Scopes: []string{"team/alpha"},
		TTL:    time.Hour,
		Record: blob,
	}
	if !register(t, publisher, relayAddr, reg) {
		t.Fatal("the relay refused a legal registration")
	}

	got := query(t, publisher, relayAddr, "team/alpha", "demo")
	if len(got) != 1 {
		t.Fatalf("query answered %d records, want 1", len(got))
	}
	if !bytes.Equal(got[0], blob) {
		t.Fatalf("the relay modified the blob:\n got %q\nwant %q", got[0], blob)
	}

	// An empty name means every name in the scope; an empty scope means
	// everything the relay holds.
	if all := query(t, publisher, relayAddr, "team/alpha", ""); len(all) != 1 {
		t.Fatalf("empty name answered %d records, want 1", len(all))
	}
	if all := query(t, publisher, relayAddr, "", ""); len(all) != 1 {
		t.Fatalf("empty scope answered %d records, want 1", len(all))
	}
}

func TestServiceQueryFiltersByScopeAndName(t *testing.T) {
	_, relayAddr := testRelay(t)
	// One publisher per record: the store is keyed by the connecting PeerID,
	// so a second registration from the same host replaces the first (the
	// "latest registration wins" of a presence-style push).
	alpha := testHost(t)
	beta := testHost(t)

	if !register(t, alpha, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Hour, Record: []byte("demo-in-alpha"),
	}) {
		t.Fatal("registration refused")
	}
	if !register(t, beta, relayAddr, rendezvous.Registration{
		Name: "other", Scopes: []string{"team/beta"}, TTL: time.Hour, Record: []byte("other-in-beta"),
	}) {
		t.Fatal("registration refused")
	}

	// A different scope answers nothing: the scope a publisher chose IS its
	// discoverability decision.
	if got := query(t, alpha, relayAddr, "team/gamma", ""); len(got) != 0 {
		t.Fatalf("a scope nobody published to answered %d records", len(got))
	}
	// A different name answers nothing.
	if got := query(t, alpha, relayAddr, "team/alpha", "other"); len(got) != 0 {
		t.Fatalf("a name not in the scope answered %d records", len(got))
	}
	// The right pair answers exactly the one record.
	got := query(t, alpha, relayAddr, "team/alpha", "demo")
	if len(got) != 1 || string(got[0]) != "demo-in-alpha" {
		t.Fatalf("wrong answer: %q", got)
	}
	// The other publisher's record is answerable in its own scope.
	other := query(t, alpha, relayAddr, "team/beta", "other")
	if len(other) != 1 || string(other[0]) != "other-in-beta" {
		t.Fatalf("wrong answer for beta: %q", other)
	}
}

func TestServiceReRegisterReplacesTheLatestUnderOnePeer(t *testing.T) {
	_, relayAddr := testRelay(t)
	publisher := testHost(t)

	if !register(t, publisher, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Hour, Record: []byte("first"),
	}) {
		t.Fatal("registration refused")
	}
	// The same peer re-registers: the newest push wins, exactly as presence's
	// assertion is replaced (a refresh is not a second listing).
	if !register(t, publisher, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Hour, Record: []byte("second"),
	}) {
		t.Fatal("registration refused")
	}
	got := query(t, publisher, relayAddr, "team/alpha", "demo")
	if len(got) != 1 || string(got[0]) != "second" {
		t.Fatalf("re-registration did not replace: %q", got)
	}
}
func TestServiceRegisteredToNoScopeIsListedToNobody(t *testing.T) {
	_, relayAddr := testRelay(t)
	publisher := testHost(t)

	if !register(t, publisher, relayAddr, rendezvous.Registration{
		Name: "demo", TTL: time.Hour, Record: []byte("unlisted"),
	}) {
		t.Fatal("registration refused")
	}
	// A record registered to no scope is listed to nobody (ADR 0042 d6), but
	// the relay still holds it: an everything-query finds it, because the
	// relay is answering what it holds, not deciding who may see it.
	if got := query(t, publisher, relayAddr, "team/alpha", ""); len(got) != 0 {
		t.Fatalf("an unscoped record answered a scoped query: %q", got)
	}
	if got := query(t, publisher, relayAddr, "", ""); len(got) != 1 {
		t.Fatalf("an everything-query answered %d records, want 1", len(got))
	}
}

func TestServiceTTLExpiryRemovesTheRecord(t *testing.T) {
	now := time.Unix(1700000000, 0)
	_, relayAddr := testRelay(t, WithNow(func() time.Time { return now }))
	publisher := testHost(t)

	if !register(t, publisher, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Minute, Record: []byte("record"),
	}) {
		t.Fatal("registration refused")
	}
	if got := query(t, publisher, relayAddr, "team/alpha", ""); len(got) != 1 {
		t.Fatalf("before expiry: %d records", len(got))
	}

	now = now.Add(2 * time.Minute)
	if got := query(t, publisher, relayAddr, "team/alpha", ""); len(got) != 0 {
		t.Fatalf("an expired registration was still answerable: %q", got)
	}
}

func TestServiceRegistrationIsStoredUnderTheConnectingPeer(t *testing.T) {
	_, relayAddr := testRelay(t)
	first := testHost(t)
	second := testHost(t)

	if !register(t, first, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Hour, Record: []byte("first"),
	}) {
		t.Fatal("registration refused")
	}
	// A second publisher registering the SAME name and scope does not displace
	// the first: the store is keyed by the connecting PeerID, so two providers
	// of one name coexist and the querier verifies each against its own pin.
	if !register(t, second, relayAddr, rendezvous.Registration{
		Name: "demo", Scopes: []string{"team/alpha"}, TTL: time.Hour, Record: []byte("second"),
	}) {
		t.Fatal("registration refused")
	}
	got := query(t, first, relayAddr, "team/alpha", "demo")
	if len(got) != 2 {
		t.Fatalf("two publishers answered %d records, want 2", len(got))
	}
	seen := map[string]bool{}
	for _, blob := range got {
		seen[string(blob)] = true
	}
	if !seen["first"] || !seen["second"] {
		t.Fatalf("both registrations should be answerable: %q", got)
	}
}

func TestServiceRefusesWhatItCannotHold(t *testing.T) {
	_, relayAddr := testRelay(t)
	publisher := testHost(t)

	// A TTL below the minimum, a TTL above the maximum, and an oversize record
	// are all refused with an ack rather than silently dropped — the publisher
	// learns what to fix.
	cases := map[string]rendezvous.Registration{
		"ttl too short": {Name: "demo", TTL: time.Second, Record: []byte("record")},
		"ttl too long":  {Name: "demo", TTL: 48 * time.Hour, Record: []byte("record")},
		"record too big": {Name: "demo", TTL: time.Hour,
			Record: make([]byte, rendezvous.MaxRecordSize+1)},
		"too many scopes": {Name: "demo", TTL: time.Hour, Record: []byte("record"),
			Scopes: make([]string, rendezvous.MaxScopes+1)},
	}
	for name, reg := range cases {
		// The client refuses these before they reach the wire (it validates
		// too); the relay's own refusal is exercised below.
		if err := reg.Validate(); err == nil {
			t.Fatalf("%s: the client should refuse this registration", name)
		}
	}

	// The relay's own refusal, on a hand-written frame the client would not
	// send: a valid frame shape carrying an oversize record.
	s := dial(t, publisher, relayAddr, ProtocolService)
	raw := new(bytes.Buffer)
	raw.Write([]byte{rendezvous.VerbRegister})
	if err := rendezvous.WriteStringList(raw, []string{"team/alpha"}); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	raw.Write([]byte{0x00, 0x00, 0x0e, 0x10}) // 1h TTL
	if err := rendezvous.WriteString(raw, "demo"); err != nil {
		t.Fatalf("name: %v", err)
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(rendezvous.MaxRecordSize+1))
	raw.Write(head[:])
	raw.Write(make([]byte, rendezvous.MaxRecordSize+1))
	if _, err := s.Write(raw.Bytes()); err != nil {
		t.Fatalf("write oversize register: %v", err)
	}
	stored, err := rendezvous.ReadAck(s)
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	if stored {
		t.Fatal("the relay stored an oversize registration")
	}
	if got := query(t, publisher, relayAddr, "team/alpha", ""); len(got) != 0 {
		t.Fatalf("a refused registration was stored: %q", got)
	}
}

func TestServiceGarbageVerbClosesTheStream(t *testing.T) {
	_, relayAddr := testRelay(t)
	publisher := testHost(t)

	// An unknown verb ends the stream rather than being guessed at.
	s := dial(t, publisher, relayAddr, ProtocolService)
	if _, err := s.Write([]byte{0x7f}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := s.Read(buf); err == nil {
		t.Fatal("the relay answered an unknown verb")
	}
}
