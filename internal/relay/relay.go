// Package relay is the navi relay's supporting package (ADR 0024 decision 9):
// the fleet's rendezvous point for peer traffic, implementable as a dedicated
// service (cmd/navi-relay) or embedded in a navi-hosted relay role.
//
// The relay is INFRASTRUCTURE, not an authority (ADR 0024 decision 5, ADR
// 0042): it authenticates connections at the libp2p transport (a peer's key
// IS its PeerID, ADR 0031 decision 2) and routes, but it holds no principal,
// no policy, and no plaintext. Two protocols ride libp2p streams:
//
//   - Presence (/navi/presence/1, ADR 0042 decisions 1-2): a navi PUSHES a
//     signed presence assertion — an opaque blob the relay stores under the
//     peer's PeerID with a TTL and never interprets; a querier asks for a
//     scope and receives the stored assertions back. The relay caches, it
//     does not decide; verification is the querier's job, against keys it
//     already pins.
//
//   - Mailbox (/navi/mailbox/1, ADR 0031 decision 8): the store-and-forward
//     half of delivery. A sender delivers SEALED envelopes for an offline
//     peer; the peer fetches and acknowledges on reconnect. The relay sees
//     ciphertext and routing metadata only.
//
//   - Service rendezvous (/navi/service/1, ADR 0061): a provider PUSHES a
//     signed service record — the same opaque blob discipline as presence,
//     indexed by the service name and the scope list the publisher declares
//     in the clear BESIDE the blob. A querier asks for a scope and a name and
//     receives the stored blobs back. The relay never parses the record: it
//     holds a label, not a rule, and verifying a provider is the querier's job
//     against keys it already pins.
//
// State is deliberately ephemeral: a restart loses warmth (registrations,
// undelivered mail) but never correctness — a cold boot re-registers and
// re-asks (ADR 0042, "The relay is disposable").
package relay

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/flintwillow-software/opennavi/service/rendezvous"
)

// Protocol identifiers. A peer speaks exactly these; a bump is a new
// protocol, not a mutation of an old one.
const (
	// ProtocolPresence is the presence protocol (push + query).
	ProtocolPresence = "/navi/presence/1"
	// ProtocolMailbox is the store-and-forward mailbox protocol.
	ProtocolMailbox = "/navi/mailbox/1"
	// ProtocolService is the service-rendezvous protocol (register + query,
	// ADR 0061 decision 1). It takes the RELAY's namespace, not
	// /opennavi/service/…: that prefix is the provider<->consumer protocol
	// (ADR 0032 decision 1), and a second ID under it would read as the same
	// protocol at another version.
	ProtocolService = rendezvous.ProtocolID
)

// Limits bound what a relay will hold, so a misbehaving peer cannot make the
// relay pay for unbounded state (ADR 0042: the relay can refuse).
const (
	// MaxAssertionSize bounds one signed presence assertion.
	MaxAssertionSize = 8 << 10 // 8 KiB
	// MaxMailboxMessage bounds one sealed envelope.
	MaxMailboxMessage = 1 << 20 // 1 MiB
	// MaxMailboxMessages bounds one peer's mailbox: an offline peer's mail
	// is capped, and a sender whose recipient never returns learns at
	// deliver time.
	MaxMailboxMessages = 1024
	// MinAssertionTTL is the shortest TTL a registration may carry.
	MinAssertionTTL = time.Minute
	// MaxAssertionTTL is the longest TTL a registration may carry.
	MaxAssertionTTL = 24 * time.Hour
	// MaxServiceRecords bounds how many service registrations a relay holds. It
	// is the per-relay cap on an answer, mirroring MaxMailboxMessages: a relay
	// can refuse rather than grow without bound (ADR 0042 decision 9).
	MaxServiceRecords = 1024
)

// Frame prefixes: one byte per verb, then length-prefixed frames.
// Presence and mailbox wire verbs (exported: the navi-side client speaks
// the same wire the relay serves).
const (
	// presence verbs.
	VerbAssert byte = 0x01
	VerbQuery  byte = 0x02
	// mailbox verbs.
	VerbDeliver byte = 0x01
	VerbFetch   byte = 0x02
	VerbAck     byte = 0x03
)

// Option adjusts a Relay.
type Option func(*Relay)

// WithNow overrides the clock (tests inject time).
func WithNow(now func() time.Time) Option {
	return func(r *Relay) { r.now = now }
}

// WithPresence installs the declared presence table (NAVI-752; ADR 0042
// decisions 5, 6, 9): who may query, which scopes each caller may be listed,
// and which publishers are withheld. An undeclared table (the zero value)
// filters nothing, which is the pre-NAVI-752 behaviour; a declared one is
// fail-closed. It is the declared-table seam, so the relay stays a label-holder
// and never a policy engine.
func WithPresence(cfg PresenceConfig) Option {
	return func(r *Relay) { r.presence = cfg }
}

// Relay is the relay role's server half: an authenticated libp2p host that
// answers presence queries, holds a mailbox, and holds service registrations.
// It authorizes nothing.
type Relay struct {
	opts []libp2p.Option

	mu       sync.Mutex
	seen     map[string]record         // PeerID string -> latest assertion
	scopes   map[string][]string       // PeerID string -> the scopes its assertion declares
	mail     map[string][]mailboxEntry // PeerID string -> held mail
	services map[string]serviceEntry   // PeerID string -> latest service registration
	now      func() time.Time
	presence PresenceConfig // the declared presence table (NAVI-752); zero = no filtering

	h host.Host
}

type record struct {
	assertion []byte
	expires   time.Time
}

// serviceEntry is one stored service registration: the OPAQUE signed blob the
// publisher made, plus the labels it declared in the clear BESIDE the blob —
// the service name, the scope list, and an expiry. The relay indexes by those
// labels and never parses the record (ADR 0061 decision 3).
type serviceEntry struct {
	record  []byte
	name    string
	scopes  []string
	expires time.Time
}

type mailboxEntry struct {
	id      string
	from    peer.ID
	body    []byte
	at      time.Time
	expires time.Time
	seen    bool // fetched at least once (held until ack: at-least-once)
}

// New builds a Relay. The libp2p options carry the listen addresses; the
// relay enables QUIC + TCP and (optionally, via a relayv2 service in the
// command) the circuit relay v2 service so peers behind NAT can reserve a
// hop. opts adjusts relay behavior (the injected clock).
func New(libp2pOpts []libp2p.Option, opts ...Option) (*Relay, error) {
	r := &Relay{
		seen:     map[string]record{},
		scopes:   map[string][]string{},
		mail:     map[string][]mailboxEntry{},
		services: map[string]serviceEntry{},
		now:      time.Now,
	}
	for _, o := range opts {
		if o != nil {
			o(r)
		}
	}
	base := append([]libp2p.Option{
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
	}, libp2pOpts...)
	h, err := libp2p.New(base...)
	if err != nil {
		return nil, fmt.Errorf("relay: host: %w", err)
	}
	r.h = h
	return r, nil
}

// Host reports the relay's libp2p host (its PeerID and addresses).
func (r *Relay) Host() host.Host { return r.h }

// Start serves the presence, mailbox, and service-rendezvous protocols until
// the host closes (Stop, or the process's own context).
func (r *Relay) Start() {
	r.h.SetStreamHandler(ProtocolPresence, func(s network.Stream) { r.servePresence(s) })
	r.h.SetStreamHandler(ProtocolMailbox, func(s network.Stream) { r.serveMailbox(s) })
	r.h.SetStreamHandler(ProtocolService, func(s network.Stream) { r.serveService(s) })
}

// Stop stops the relay and discards its ephemeral state.
func (r *Relay) Stop() {
	_ = r.h.Close()
}

// ── presence (ADR 0042 decisions 1-2, 5, 6, 9) ──────────────────────────

// servePresence answers one presence stream. The wire is a one-byte verb
// followed by length-prefixed frames:
//
//	assert: 0x01 <u16 scopeCount>{<scope>} <u32 ttlSecs> <assertion>
//	query:  0x02 <scope>
//	        … each matching assertion as one frame, then an empty frame
//
// An assert stores the caller's assertion under ITS PeerID with the TTL the
// frame declares. The relay never parses the assertion; the SCOPE LIST it
// stores beside the blob is the publisher's own declared pairing, stored
// opaquely — the relay holds a label, not a rule (ADR 0042 decision 6). A
// query answers with the unexpired assertions the caller may see (the declared
// presence table decides that; ADR 0042 decisions 5, 6, 9) whose declared
// scope list matches; verifying them is the querier's job, against keys it
// already pins.
//
// A `*` (or empty) query asks for EVERYTHING the calling principal may see; a
// named scope asks for that scope. Either way the relay — not the querier —
// decides the listing: the caller's identity is the transport's own
// (s.Conn().RemotePeer()), and the table is matched against it and against the
// labels the relay already holds. The relay never resolves a principal and
// never verifies an assertion (ADR 0024 decision 5).
func (r *Relay) servePresence(s network.Stream) {
	defer s.Close()
	who := s.Conn().RemotePeer().String()

	verb := make([]byte, 1)
	for {
		if _, err := io.ReadFull(s, verb); err != nil {
			return
		}
		switch verb[0] {
		case VerbAssert:
			scopes, err := readStringList(s)
			if err != nil {
				return
			}
			var ttlSecs [4]byte
			if _, err := io.ReadFull(s, ttlSecs[:]); err != nil {
				return
			}
			ttl := time.Duration(binary.BigEndian.Uint32(ttlSecs[:])) * time.Second
			assertion, err := readFrame(s)
			if err != nil || len(assertion) == 0 || len(assertion) > MaxAssertionSize {
				return
			}
			if ttl < MinAssertionTTL || ttl > MaxAssertionTTL {
				return
			}
			r.mu.Lock()
			r.seen[who] = record{assertion: assertion, expires: r.now().Add(ttl)}
			r.scopes[who] = scopes
			r.mu.Unlock()
			// Submit ack: the push is synchronous, so the publisher knows its
			// assertion is stored. 0x01 = ok.
			_ = writeFrame(s, []byte{0x01})
		case VerbQuery:
			scope, err := readString(s)
			if err != nil {
				return
			}
			for _, assertion := range r.assertionsFor(who, scope) {
				if err := writeFrame(s, assertion); err != nil {
					return
				}
			}
			if err := writeFrame(s, nil); err != nil { // end marker
				return
			}
		default:
			return
		}
	}
}

// assertionsFor returns the unexpired assertions the CALLER (its
// transport-authenticated PeerID) may be listed for the query `scope`, after
// the declared presence table's access validation and withholding (ADR 0042
// decisions 5, 6, 9).
//
// The caller is answered nothing when the table declares an allow list that
// does not name it: a declared table is fail-closed. An undeclared table
// filters nothing (the pre-NAVI-752 behaviour). Withheld publishers are
// filtered from every answer, whatever the caller. A `*` or empty query lists
// everything the caller may see — the publishers whose declared scopes overlap
// the caller's grant — while a named query lists that scope, and only when the
// caller's grant covers it. A publisher that declared no scopes answers only a
// `*`/empty query that its caller is allowed to make — its publisher chose to
// be listed to nobody (ADR 0031 decision 3) — never a named scope.
func (r *Relay) assertionsFor(caller, scope string) [][]byte {
	restricted, allowed, granted := r.presence.caller(caller)
	if restricted && !allowed {
		return [][]byte{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := [][]byte{}
	for id, rec := range r.seen {
		if now.After(rec.expires) {
			delete(r.seen, id)
			delete(r.scopes, id)
			continue
		}
		if r.presence.withholds(id) {
			continue // the operator refuses to list this publisher (ADR 0042 d9)
		}
		published := r.scopes[id]
		// An undeclared table grants everything; a declared one grants exactly
		// what the caller's allow entry names.
		effective := granted
		if !restricted {
			effective = nil
		}
		if !presenceAnswer(effective, published, scope) {
			continue
		}
		out = append(out, rec.assertion)
	}
	return out
}

func scopeAnswers(published []string, want string) bool {
	if want == "" {
		return true
	}
	for _, s := range published {
		if s == want {
			return true
		}
	}
	return false
}

// ── mailbox (ADR 0031 decision 8) ───────────────────────────────────────

// serveMailbox answers one mailbox stream. The wire is a one-byte verb with
// length-prefixed frames:
//
//	deliver: 0x01 <to-peerID-utf8> <entry>
//	fetch:   0x02   … each pending entry as one frame, then an empty frame
//	ack:     0x03 <envelope-id-utf8>
//
// An entry is <u16 idLen><id><u64 expiryUnixSecs><sealed-envelope>: the relay
// parses exactly those three fields and treats the rest as opaque — it cannot
// decrypt, so it cannot do more (ADR 0042 decision 4). Deliveries are
// at-least-once: a fetched entry is held until its ack, and a repeated
// deliver of the same envelope id is deduped, so a sender retry after a
// dropped ack cannot double-store.
func (r *Relay) serveMailbox(s network.Stream) {
	defer s.Close()
	who := s.Conn().RemotePeer().String()

	verb := make([]byte, 1)
	for {
		if _, err := io.ReadFull(s, verb); err != nil {
			return
		}
		switch verb[0] {
		case VerbDeliver:
			to, err := readString(s)
			if err != nil || to == "" {
				return
			}
			entry, err := readFrame(s)
			if err != nil || len(entry) == 0 || len(entry) > MaxMailboxMessage {
				return
			}
			id, body, expires, err := decodeMailboxEntry(entry)
			if err != nil || id == "" {
				return
			}
			r.mu.Lock()
			box := r.mail[to]
			if len(box) >= MaxMailboxMessages {
				r.mu.Unlock()
				return // the mailbox is full; the sender retries later
			}
			for _, e := range box {
				if e.id == id {
					r.mu.Unlock()
					// Already stored: still a submit ack, so a sender retry
					// after a lost ack does not read a closed stream.
					_ = writeFrame(s, []byte{0x01})
					return
				}
			}
			box = append(box, mailboxEntry{
				id:      id,
				from:    s.Conn().RemotePeer(),
				body:    body,
				at:      r.now(),
				expires: expires,
			})
			r.mail[to] = box
			r.mu.Unlock()
			// Submit ack: 0x01 = stored, 0x00 = refused (the sender retries).
			_ = writeFrame(s, []byte{0x01})
		case VerbFetch:
			for _, body := range r.fetch(string(who)) {
				if err := writeFrame(s, body); err != nil {
					return
				}
			}
			if err := writeFrame(s, nil); err != nil { // end marker
				return
			}
		case VerbAck:
			id, err := readString(s)
			if err != nil || id == "" {
				return
			}
			r.ack(string(who), id)
		default:
			return
		}
	}
}

// fetch returns the caller's unexpired mail, oldest first, and marks the
// entries seen (held until ack: at-least-once). Expired entries are dropped.
func (r *Relay) fetch(who string) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	box := r.mail[who]
	now := r.now()
	kept := box[:0]
	out := make([][]byte, 0, len(box))
	for _, e := range box {
		if now.After(e.expires) {
			continue // expired: dropped silently
		}
		e.seen = true
		kept = append(kept, e)
		out = append(out, e.body)
	}
	r.mail[who] = kept
	return out
}

// ack deletes one acked entry. An ack for an unknown id is not an error: the
// entry may have expired or the mail may have been delivered twice.
func (r *Relay) ack(who, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	box := r.mail[who]
	for i, e := range box {
		if e.id == id {
			box = append(box[:i], box[i+1:]...)
			break
		}
	}
	if len(box) == 0 {
		delete(r.mail, who)
	} else {
		r.mail[who] = box
	}
}

// decodeMailboxEntry splits the framed entry: the envelope id, an absolute
// expiry, and the sealed blob.
func decodeMailboxEntry(entry []byte) (id string, blob []byte, expires time.Time, err error) {
	// wire: <u16 idLen><id><u64 expiryUnixSecs><sealed-envelope>
	if len(entry) < 2+8 {
		return "", nil, time.Time{}, fmt.Errorf("short entry")
	}
	idLen := int(binary.BigEndian.Uint16(entry[:2]))
	if idLen == 0 || 2+idLen+8 > len(entry) {
		return "", nil, time.Time{}, fmt.Errorf("bad entry id")
	}
	id = string(entry[2 : 2+idLen])
	expires = time.Unix(int64(binary.BigEndian.Uint64(entry[2+idLen:2+idLen+8])), 0).UTC()
	blob = entry[2+idLen+8:]
	return id, blob, expires, nil
}

// ── service rendezvous (ADR 0061 decisions 1, 3, 5) ─────────────────────

// serveService answers one rendezvous stream. The wire is a one-byte verb
// followed by length-prefixed frames — the codec is service/rendezvous, the
// same bytes a provider SDK and a navi client speak:
//
//	register: 0x01 <u16 scopeCount>{<scope>} <u32 ttlSecs> <name> <record>
//	          → submit ack: one frame, [0x01] = stored, [0x00] = refused
//	query:    0x02 <scope> <name>
//	          → each matching record as one frame, then an empty frame (end)
//
// A registration is stored under the CALLER's PeerID with the TTL the frame
// declares, indexed by the service name and the scope list the publisher
// declared in the clear beside the blob. The relay NEVER parses the record: it
// holds a label, not a rule (ADR 0042 decision 6, ADR 0061 decision 3). A query
// answers with the unexpired blobs whose declared labels match; verifying them
// is the querier's job, against keys it already pins.
//
// A registration the relay cannot hold — an oversize record, a TTL outside the
// bounds, more scopes than allowed — is answered with a refusal ack and the
// stream closed, because the frame is unreadable at that point and the stream
// is desynchronized. A refusal a publisher can act on beats a dropped
// connection it cannot see.
func (r *Relay) serveService(s network.Stream) {
	defer s.Close()
	who := s.Conn().RemotePeer().String()

	verb := make([]byte, 1)
	for {
		if _, err := io.ReadFull(s, verb); err != nil {
			return
		}
		switch verb[0] {
		case rendezvous.VerbRegister:
			reg, err := rendezvous.ReadRegisterBody(s)
			if err != nil {
				_ = rendezvous.WriteAck(s, false)
				return
			}
			r.mu.Lock()
			_, known := r.services[who]
			if !known && len(r.services) >= MaxServiceRecords {
				r.mu.Unlock()
				_ = rendezvous.WriteAck(s, false)
				return
			}
			r.services[who] = serviceEntry{
				record:  append([]byte(nil), reg.Record...),
				name:    strings.TrimSpace(reg.Name),
				scopes:  append([]string(nil), reg.Scopes...),
				expires: r.now().Add(reg.TTL),
			}
			r.mu.Unlock()
			// Submit ack: the push is synchronous, so the publisher knows at
			// once whether it is listed.
			_ = rendezvous.WriteAck(s, true)
		case rendezvous.VerbQuery:
			scope, name, err := rendezvous.ReadQueryBody(s)
			if err != nil {
				return
			}
			for _, blob := range r.servicesFor(scope, name) {
				if err := rendezvous.WriteFrame(s, blob); err != nil {
					return
				}
			}
			if err := rendezvous.WriteEnd(s); err != nil { // end marker
				return
			}
		default:
			return
		}
	}
}

// servicesFor returns the unexpired records whose publisher-declared labels
// match. An empty name matches every name in the scope; an empty scope matches
// everything the relay holds. A record registered to no scope is listed to
// nobody — the publisher's own discoverability decision (ADR 0042 decision 6).
//
// The blobs come back byte for byte as they were stored: the relay never
// re-signs, edits, or interprets a record, so what a querier verifies is what
// the publisher signed (ADR 0061 decision 3).
func (r *Relay) servicesFor(scope, name string) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	want := strings.TrimSpace(name)
	out := [][]byte{}
	for id, entry := range r.services {
		if now.After(entry.expires) {
			delete(r.services, id)
			continue
		}
		if want != "" && entry.name != want {
			continue
		}
		if !scopeAnswers(entry.scopes, scope) {
			continue
		}
		out = append(out, entry.record)
	}
	return out
}

// ── frame helpers ───────────────────────────────────────────────────────

func writeFrame(s network.Stream, b []byte) error {
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(b)))
	if _, err := s.Write(head[:]); err != nil {
		return err
	}
	if len(b) == 0 {
		return nil
	}
	_, err := s.Write(b)
	return err
}

func readFrame(s network.Stream) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(s, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n > MaxMailboxMessage+MaxAssertionSize {
		return nil, fmt.Errorf("relay: frame too large")
	}
	if n == 0 {
		return nil, nil
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(s, b); err != nil {
		return nil, err
	}
	return b, nil
}

func readString(s network.Stream) (string, error) {
	b, err := readFrame(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// readStringList reads a u16-prefixed list of frames.
func readStringList(s network.Stream) ([]string, error) {
	var n [2]byte
	if _, err := io.ReadFull(s, n[:]); err != nil {
		return nil, err
	}
	count := int(binary.BigEndian.Uint16(n[:]))
	if count > 64 {
		return nil, fmt.Errorf("relay: too many scopes")
	}
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		v, err := readString(s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
