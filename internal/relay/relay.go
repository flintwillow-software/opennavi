// Package relay is the navi relay's supporting package (ADR 0024 decision 9):
// the fleet's rendezvous point for peer traffic, implementable as a dedicated
// service (cmd/navi-relay) or embedded in a navi-hosted relay role.
//
// The relay is INFRASTRUCTURE, not an authority (ADR 0024 decision 5, ADR
// 0042): it authenticates connections at the libp2p transport (a peer's key
// IS its PeerID, ADR 0031 decision 2) and routes, but it holds no principal,
// no policy, and no plaintext. Two protocols ride libp2p streams:
//
//   - Presence (/navi/presence/1, ADR 0042 decisions 1-2; ADR 0075): a navi
//     PUSHES a signed presence assertion — an opaque blob the relay stores
//     under the ORIGIN the pusher declares with a TTL and never interprets; a
//     querier asks for a scope and receives the stored assertions back. A
//     DECLARED downstream relay may additionally PUSH UP the assertions it
//     holds (VerbForward), so a navi published to one relay is discoverable
//     through another — the blob travels byte-identically and the origin label
//     travels in the clear beside it, exactly as the scope label does. The
//     relay caches, it does not decide; verification is the querier's job,
//     against keys it already pins, and a forwarded blob is verified against
//     the PUBLISHER's key, never the forwarder's.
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
	"context"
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
	"github.com/multiformats/go-multiaddr"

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
	// DefaultUpstreamInterval is how often a relay with a declared
	// `presence.upstream:` list re-pushes the assertions it holds (ADR 0075
	// D1, D7), so the upstream's copy does not silently expire while the
	// publisher keeps the downstream warm. It is a refresh beat, not a
	// discovery mechanism: the push follows the SAME assertions the relay
	// already holds, and it is the downstream relay's operator who declared
	// where they may travel.
	DefaultUpstreamInterval = 5 * time.Minute
)

// Frame prefixes: one byte per verb, then length-prefixed frames.
// Presence and mailbox wire verbs (exported: the navi-side client speaks
// the same wire the relay serves).
const (
	// presence verbs.
	VerbAssert byte = 0x01
	VerbQuery  byte = 0x02
	// VerbForward is a DECLARED downstream relay pushing the assertions it
	// holds up to this one (ADR 0075 D1). It is a NEW VERB rather than a
	// mutation of VerbAssert because the verb dispatch is this protocol's
	// versioning seam: an old relay refuses an unknown verb by closing the
	// stream (fail-closed) instead of half-honouring it, and a new protocol id
	// would read to an old querier as "this relay speaks nothing".
	VerbForward byte = 0x03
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

// WithUpstreamInterval overrides the upstream re-push cadence (tests inject a
// short one).
func WithUpstreamInterval(d time.Duration) Option {
	return func(r *Relay) { r.upstreamEvery = d }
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
	seen     map[string]record         // ORIGIN PeerID string -> latest assertion (ADR 0075 D4)
	scopes   map[string][]string       // ORIGIN PeerID string -> the scopes its assertion declares
	mail     map[string][]mailboxEntry // PeerID string -> held mail
	services map[string]serviceEntry   // PeerID string -> latest service registration
	now      func() time.Time
	presence PresenceConfig // the declared presence table (NAVI-752); zero = no filtering

	// upstreamEvery is the re-push cadence when the table declares
	// `presence.upstream:` (ADR 0075 D1, D7).
	upstreamEvery time.Duration

	h      host.Host
	stopUp chan struct{}
}

type record struct {
	assertion []byte
	expires   time.Time
	// via is the FORWARDING relay's PeerID when this record arrived by a
	// forward (ADR 0075 D4), and "" when the publisher pushed it itself. The
	// relay records it because it must not parse the blob to learn the origin:
	// the origin is a label the pusher declared in the clear, and the forwarder
	// is the transport fact of who pushed. Both travel to the querier as
	// PROVENANCE only — a hint's provenance, never an authority (ADR 0042 d9).
	via peer.ID
}

// answer is one stored assertion as the query loop hands it back: the origin
// label the record is filed under, the forwarding relay (empty when the
// publisher pushed it itself), and the blob byte-for-byte.
type answer struct {
	origin peer.ID
	via    peer.ID
	blob   []byte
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
		seen:          map[string]record{},
		scopes:        map[string][]string{},
		mail:          map[string][]mailboxEntry{},
		services:      map[string]serviceEntry{},
		now:           time.Now,
		upstreamEvery: DefaultUpstreamInterval,
		stopUp:        make(chan struct{}),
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
	// A relay that declared where its held assertions may travel keeps pushing
	// them up, so the upstream's copy stays as warm as this relay's own
	// (ADR 0075 D1, D7). No declaration, no loop, no dial.
	if len(r.presence.Upstream) > 0 {
		go r.upstreamLoop()
	}
}

// Stop stops the relay and discards its ephemeral state.
func (r *Relay) Stop() {
	select {
	case <-r.stopUp:
	default:
		close(r.stopUp)
	}
	_ = r.h.Close()
}

// upstreamLoop pushes the held assertions once at once and then on the declared
// cadence, until the relay stops. The immediate push matters: a relay that
// starts empty still learns its publishers moments later, and the next beat is
// a whole interval away.
func (r *Relay) upstreamLoop() {
	t := time.NewTicker(r.upstreamEvery)
	defer t.Stop()
	r.PushUpstream(context.Background())
	for {
		select {
		case <-r.stopUp:
			return
		case <-t.C:
			r.PushUpstream(context.Background())
		}
	}
}

// PushUpstream pushes every assertion this relay holds DIRECTLY to each
// declared upstream relay (ADR 0075 D1, D4, D7). It is the downstream half of
// the chained-relay declaration: the blob travels byte-identically, and the
// origin label the downstream relay already holds for it travels in the clear
// beside it, so the upstream never parses the blob to learn whose it is.
//
// Two deliberate bounds:
//
//   - Only records held DIRECTLY (via == "") are pushed. A record this relay
//     itself received by a forward belongs to the tier that pushed it, and
//     re-forwarding it would let a chain walk further than any operator
//     declared — and could cycle. A three-tier path is therefore declared
//     hop by hop, each relay pushing up what its own publishers handed it.
//   - The TTL pushed is the REMAINING lifetime, clamped to the relay's own
//     bounds, so a forwarded record cannot outlive the publisher's own copy by
//     being handed a fresh full TTL at every hop.
//
// A push that fails is logged nowhere and retried on the next beat: a relay
// that is briefly unreachable costs warmth, never correctness, and the next
// push or the publisher's own refresh restores it (ADR 0042, "the relay is
// disposable").
func (r *Relay) PushUpstream(ctx context.Context) {
	ups := make([]string, 0, len(r.presence.Upstream))
	for _, u := range r.presence.Upstream {
		if u = strings.TrimSpace(u); u != "" {
			ups = append(ups, u)
		}
	}
	if len(ups) == 0 {
		return
	}
	r.mu.Lock()
	now := r.now()
	pushes := make([]forwardRecord, 0, len(r.seen))
	for id, rec := range r.seen {
		if now.After(rec.expires) || rec.via != "" {
			continue
		}
		// Withholding happens where the label lives (ADR 0075 D5): the
		// downstream relay holds the publisher's origin label, so a withheld
		// publisher is filtered from the feed it pushes up exactly as it is
		// filtered from its own answers. An upstream relay cannot make that
		// choice — it holds a forwarded blob's origin and nothing else.
		if r.presence.withholds(id) {
			continue
		}
		origin, err := peer.Decode(id)
		if err != nil {
			continue
		}
		ttl := rec.expires.Sub(now)
		if ttl > MaxAssertionTTL {
			ttl = MaxAssertionTTL
		}
		pushes = append(pushes, forwardRecord{
			origin: origin,
			scopes: append([]string(nil), r.scopes[id]...),
			ttl:    ttl,
			blob:   append([]byte(nil), rec.assertion...),
		})
	}
	r.mu.Unlock()
	if len(pushes) == 0 {
		return
	}
	for _, addr := range ups {
		r.pushToUpstream(ctx, addr, pushes)
	}
}

// pushToUpstream dials one declared upstream relay and forwards the given
// assertions to it, one VerbForward frame each, waiting for each submit ack so
// a push that was refused is not silently assumed stored. A refusal is the
// upstream's own declaration doing its work (its `presence.forward:` list does
// not name this relay) and is not retried differently from any other failure:
// the operator sees it in the relay's own logs, not here.
func (r *Relay) pushToUpstream(ctx context.Context, addr string, pushes []forwardRecord) {
	ma, err := multiaddr.NewMultiaddr(addr)
	if err != nil {
		return
	}
	ai, err := peer.AddrInfoFromP2pAddr(ma)
	if err != nil {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := r.h.Connect(dialCtx, *ai); err != nil {
		return
	}
	for _, p := range pushes {
		s, err := r.h.NewStream(dialCtx, ai.ID, ProtocolPresence)
		if err != nil {
			return
		}
		err = writeForward(s, p.origin, p.scopes, p.ttl, p.blob)
		if err == nil {
			// The submit ack: 0x01 = stored. A closed stream (an upstream that
			// does not accept this relay's feed) is a failure like any other.
			ack, aerr := readFrame(s)
			err = aerr
			if err == nil && (len(ack) != 1 || ack[0] != 0x01) {
				err = fmt.Errorf("relay: upstream refused the forward")
			}
		}
		_ = s.Close()
		if err != nil {
			return
		}
	}
}

// forwardRecord is one assertion queued to be pushed upstream: the origin label
// it is filed under here, the scopes the publisher declared, the REMAINING TTL,
// and the blob byte-for-byte.
type forwardRecord struct {
	origin peer.ID
	scopes []string
	ttl    time.Duration
	blob   []byte
}

// writeForward writes one VerbForward frame:
//
//	0x03 <origin-peerID-utf8> <u16 scopeCount>{<scope>} <u32 ttlSecs> <assertion>
func writeForward(s network.Stream, origin peer.ID, scopes []string, ttl time.Duration, blob []byte) error {
	if _, err := s.Write([]byte{VerbForward}); err != nil {
		return err
	}
	if err := writeString(s, origin.String()); err != nil {
		return err
	}
	if err := writeScopeList(s, scopes); err != nil {
		return err
	}
	var t [4]byte
	binary.BigEndian.PutUint32(t[:], uint32(ttl/time.Second))
	if _, err := s.Write(t[:]); err != nil {
		return err
	}
	return writeFrame(s, blob)
}

// ── presence (ADR 0042 decisions 1-2, 5, 6, 9) ──────────────────────────

// servePresence answers one presence stream. The wire is a one-byte verb
// followed by length-prefixed frames:
//
//	assert:  0x01 <u16 scopeCount>{<scope>} <u32 ttlSecs> <assertion>
//	forward: 0x03 <origin-peerID-utf8> <u16 scopeCount>{<scope>} <u32 ttlSecs>
//	         <assertion>   (accepted only from a relay `presence.forward:` names)
//	query:   0x02 <scope>
//	         … each matching assertion as one frame, then an empty frame
//
// An assert stores the caller's assertion under ITS OWN PeerID — the degenerate
// case of an origin label, where the publisher is the pusher — with the TTL the
// frame declares. A FORWARD stores it under the ORIGIN the pusher declares and
// records the pusher as the forwarding relay (ADR 0075 D4): a downstream relay
// holds the publisher's own PeerID in its own store, so the label is a fact it
// already has, and the relay still never parses the blob. The SCOPE LIST stored
// beside it is the pusher's declared pairing, held opaquely — the relay holds a
// label, not a rule (ADR 0042 decision 6).
//
// A query answers with the unexpired assertions the caller may see (the
// declared presence table decides that; ADR 0042 decisions 5, 6, 9) whose
// declared scope list matches; verifying them is the querier's job, against keys
// it already pins. A record that arrived by a forward is answered as a TAGGED
// frame carrying its origin and forwarder (ADR 0075 D4); a record the answering
// relay holds directly is answered as a BARE assertion frame, exactly as before,
// so an older querier is never handed a frame it would misread as an assertion.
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
		case VerbForward:
			// A relay-to-relay push (ADR 0075 D1, D4). It is accepted only
			// from a relay the declared table's `forward:` list names, and an
			// undeclared table names none — so an undeclared relay is not an
			// open sink for another relay's feed (D5). The refusal is a CLOSED
			// stream, never a partial store: a pusher that is not allowed
			// learns nothing about this relay's state.
			if !r.presence.forwards(who) {
				return
			}
			origin, err := readString(s)
			if err != nil || origin == "" {
				return
			}
			if _, err := peer.Decode(origin); err != nil {
				return // the origin label is a PeerID; a non-PeerID is refused
			}
			scopes, err := readStringList(s)
			if err != nil {
				return
			}
			var fttl [4]byte
			if _, err := io.ReadFull(s, fttl[:]); err != nil {
				return
			}
			ttl := time.Duration(binary.BigEndian.Uint32(fttl[:])) * time.Second
			assertion, err := readFrame(s)
			if err != nil || len(assertion) == 0 || len(assertion) > MaxAssertionSize {
				return
			}
			if ttl < MinAssertionTTL || ttl > MaxAssertionTTL {
				return
			}
			r.mu.Lock()
			r.seen[origin] = record{assertion: assertion, expires: r.now().Add(ttl), via: s.Conn().RemotePeer()}
			r.scopes[origin] = scopes
			r.mu.Unlock()
			// Submit ack: 0x01 = stored, so the forwarding relay knows its push
			// landed rather than retrying blindly.
			_ = writeFrame(s, []byte{0x01})
		case VerbQuery:
			scope, err := readString(s)
			if err != nil {
				return
			}
			for _, a := range r.answersFor(who, scope) {
				if err := writeAnswer(s, a); err != nil {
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

// answersFor returns the unexpired assertions the CALLER (its
// transport-authenticated PeerID) may be listed for the query `scope`, after
// the declared presence table's access validation and withholding (ADR 0042
// decisions 5, 6, 9). Each answer carries the ORIGIN label its record is filed
// under and the forwarder that pushed it, so a querier can tell a direct answer
// from a forwarded one (ADR 0075 D4) — provenance only, never an authority.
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
func (r *Relay) answersFor(caller, scope string) []answer {
	restricted, allowed, granted := r.presence.caller(caller)
	if restricted && !allowed {
		return []answer{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := []answer{}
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
		origin, err := peer.Decode(id)
		if err != nil {
			continue // an unparseable origin label is not a listing
		}
		out = append(out, answer{origin: origin, via: rec.via, blob: rec.assertion})
	}
	return out
}

// AnswerTag is the first byte of a TAGGED query answer frame (ADR 0075 D4). A
// tagged frame is `0x00 <u16 originLen><origin> <u16 fwdLen><forwarder> <blob>`
// inside ONE length-prefixed frame; an untagged answer is the bare assertion
// blob, the shape every deployed querier already reads. The tag is 0x00 so it
// can never be confused with an assertion: an assertion is JSON and its first
// byte is '{'.
const AnswerTag byte = 0x00

// writeAnswer writes one query answer frame (ADR 0075 D4). A record the
// answering relay holds DIRECTLY is a bare assertion frame — the shape every
// deployed querier already reads, unchanged. A record that arrived by a
// FORWARD is a tagged frame carrying its origin and its forwarder, because that
// provenance is exactly what a bare frame cannot express, and a querier that
// assumed one shape would misread the other's tag byte as JSON.
func writeAnswer(s network.Stream, a answer) error {
	if a.via == "" {
		return writeFrame(s, a.blob)
	}
	// The labels are written in their BASE58 TEXT form (peer.ID.String()), not
	// their raw multihash bytes: a label is a label, and the text form is what
	// an operator sees in a log and what a querier can print. peer.ID is a
	// string whose bytes ARE the multihash, so `[]byte(id)` would put binary
	// on the wire and a reader would have to re-encode it to say anything.
	origin, via := a.origin.String(), a.via.String()
	buf := make([]byte, 0, 1+2+len(origin)+2+len(via)+len(a.blob))
	buf = append(buf, AnswerTag)
	var head [2]byte
	binary.BigEndian.PutUint16(head[:], uint16(len(origin)))
	buf = append(buf, head[:]...)
	buf = append(buf, origin...)
	binary.BigEndian.PutUint16(head[:], uint16(len(via)))
	buf = append(buf, head[:]...)
	buf = append(buf, via...)
	buf = append(buf, a.blob...)
	return writeFrame(s, buf)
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

// writeScopeList writes a u16-prefixed list of length-prefixed scope frames —
// the same shape readStringList reads, and the same shape a publisher's own
// VerbAssert carries.
func writeScopeList(s network.Stream, list []string) error {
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

// writeString writes one length-prefixed frame carrying a string.
func writeString(s network.Stream, v string) error {
	return writeFrame(s, []byte(v))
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
