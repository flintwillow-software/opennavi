package navi

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// This file is the peer link (NAVI-412; ADR 0059 decisions 3-5, 7): the
// navi-to-navi protocol connector. It is built by the navi — like peerHost,
// it serves the navi's PEER transport rather than work of its own, and an
// author never adds it to n.Connectors — and it runs the four halves of the
// peer protocol:
//
//   - Presence: push a signed assertion to each declared relay and refresh it
//     at half the TTL; answer a pull query for a scope's peers (ADR 0059
//     decision 5 — pull, mirroring the remote-pi mesh; nothing is woken).
//   - Delivery: DIRECT by default — dial the peer, open a delivery stream,
//     and wait for the synchronous ack. When the peer is unreachable, hand
//     the sealed envelope to the relay's mailbox (store-and-forward).
//     At-least-once with ack-gated cleanup: the receiver dedups by envelope
//     id and orders by the sender's per-peer sequence (ADR 0059 decisions
//     3-4).
//   - Inbound: a verified peer message becomes a THOUGHT attributed to the
//     peer principal, with a deterministic id so a redelivery collides on
//     the queue rather than spawning a second thought.
//   - Outbox: undelivered messages are retried on the send cadence, and the
//     queue is DURABLE (ADR 0059 decision 3, ADR 0046 decision 7): each
//     message is written to the datastore's peer_outbox aggregate under its
//     own key, so a restart reloads the pending mail and resends it rather
//     than discarding it. An entry leaves the outbox only when its ACK
//     envelope arrives, and it is given up when it passes its sender-set
//     ExpiresAt (ADR 0046 decision 6) — expiry is the outer bound that keeps
//     the outbox finite. A navi with no datastore bound keeps the older
//     memory-only behaviour (ADR 0011).
//
// Only ROSTER peers may deliver to this navi: a delivery from a principal
// the navi did not declare (and whose key its trust store does not pin) is
// refused — ADR 0042 decision 5's authorization layer, owned by the
// receiving navi. The relay is not trusted to decide (or even to know) who
// may send.

// ProtocolDeliver is direct peer-to-peer delivery (relay-independent).
const ProtocolDeliver = "/navi/deliver/1"

// Defaults for the link's cadences.
const (
	// DefaultMailboxPoll is how often the link asks each relay for held mail.
	DefaultMailboxPoll = 30 * time.Second
	// DefaultSendRetry is the outbox's retry cadence.
	DefaultSendRetry = 30 * time.Second
	// DefaultAckTimeout bounds how long a direct delivery waits for the
	// synchronous ack before the mailbox path takes over.
	DefaultAckTimeout = 10 * time.Second
	// DefaultEnvelopeTTL is the expiry an outgoing envelope gets when the
	// sender named none: long enough for an offline peer to return, short
	// enough that abandoned mail dies at the relay.
	DefaultEnvelopeTTL = 7 * 24 * time.Hour
	// inboxBuffer bounds the reorder buffer per sender: an envelope whose
	// sequence is ahead of a gap is held here until the gap fills, so
	// at-least-once retries cannot reorder a conversation (ADR 0059
	// decision 4).
	inboxBuffer = 64
)

// peerLink is the peer protocol connector.
type peerLink struct {
	relays     []string // relay multiaddrs, each naming its PeerID (/p2p/<id>)
	selfScopes []string // the scopes THIS navi publishes to (its assertion)
	id         *Identity
	trust      *TrustSources
	roster     *Collection[*Peer]

	// Cadences and TTLs, overridable in tests.
	mailboxPoll time.Duration
	sendRetry   time.Duration
	ackTimeout  time.Duration
	assertTTL   time.Duration
	now         func() time.Time

	h host.Host

	mu      sync.Mutex
	xkeys   map[string][]byte   // principal ref -> learned agreement key
	addrs   map[string][]string // principal ref -> learned dial addresses
	peerids map[string]peer.ID  // principal ref -> learned PeerID
	seq     map[string]uint64   // per-peer last-sent sequence
	outbox  []datastore.PeerOutboxRecord
	seenIDs map[string]bool
	order   map[string]uint64 // per-sender last-delivered seq
	buffer  map[string][]*Envelope
	// seen / lastMsg are the LIVE presence facts the peer_state object type
	// projects (NAVI-594): when this navi last heard from a peer (a verified
	// presence assertion, or an inbound envelope) and when it last exchanged a
	// message with one in either direction. They are stamped as the transport
	// works and are the only time facts the link keeps — nothing is stored on
	// the declaration, because presence is runtime state, not a declaration.
	seen    map[string]time.Time
	lastMsg map[string]time.Time
	// lastPublished is when THIS navi last pushed its own presence assertion to
	// a relay (NAVI-954): the presence object type's last_seen, the one time
	// fact about the navi's own presence the link owns. Guarded by mu; zero
	// until the first successful push.
	lastPublished time.Time
	// permissions reports the capability set the assertion ADVERTISES
	// (NAVI-752; ADR 0042 decision 2). It is a LIVE read supplied by the navi
	// (advertisedCapabilities), so a push carries what the navi is NOW —
	// declarations plus the runtime policy document's narrowing — rather than a
	// snapshot taken at assembly. Nil = advertise nothing.
	permissions func() []string
	// surfacePublished is the fingerprint of the advertised set the last
	// successful push carried, so policyRefreshLoop re-pushes only on a change
	// (NAVI-752; ADR 0042 decision 1). Guarded by mu.
	surfacePublished string
	// policyRefresh is how often the loop compares the advertised set against
	// surfacePublished. Default DefaultPresenceRefreshInterval; overridable in
	// tests.
	policyRefresh time.Duration

	live *connector.Live[*peerLink]
	deps connector.Deps
	ds   *datastore.Datastore // the durable outbox's handle; unbound = memory-only

	// Group addressing at the pubsub layer (NAVI-761, ADR 0070): the topics
	// THIS navi joins, the declared group keys, the running channel, and the
	// ACL seam (the navi's compiled policy). A link with no topics runs the
	// pairwise path exactly as before.
	topics     []string
	keyRefs    []topicKeyRef
	topic      *peerTopic
	policyGate topicPolicyGate
	close      context.CancelFunc
}

// peerLinkFor builds the link from the navi's declarations, or nil when the
// navi declared neither relays nor a roster (no peer network to run). It
// requires the peer host — there is no peer protocol without a libp2p host
// to speak it on — the identity (the key IS the PeerID), and a trust source
// (a sender's key must be pinned before its message verifies).
func (n *Navi) peerLinkFor() (*peerLink, error) {
	if len(n.peerRelays) == 0 && n.peerList.Len() == 0 && len(n.peerTopics) == 0 {
		return nil, nil
	}
	if n.peerHost == nil || n.peerHost.Host() == nil {
		return nil, fmt.Errorf("%w: peer relays/roster require WithPeerHost (the link has no host to speak on)", ErrInvalid)
	}
	if n.identity == nil {
		return nil, fmt.Errorf("%w: peer relays/roster require WithIdentity (the navi's key is its PeerID)", ErrNoIdentity)
	}
	if n.trust == nil {
		return nil, fmt.Errorf("%w: peer relays/roster require a trust source (a sender's key must be pinned to verify it)", ErrInvalid)
	}
	// The egress gate is the navi's (PeerSendTool hands it out at
	// composition); the link flips it at Start/Stop.
	if n.peerSendLive == nil {
		n.peerSendLive = connector.NewLive[*peerLink]()
	}
	return &peerLink{
		relays:        append([]string(nil), n.peerRelays...),
		selfScopes:    append([]string(nil), n.peerScopeList...),
		id:            n.identity,
		trust:         n.trust,
		roster:        n.peerList,
		h:             n.peerHost.Host(),
		mailboxPoll:   DefaultMailboxPoll,
		sendRetry:     DefaultSendRetry,
		ackTimeout:    DefaultAckTimeout,
		assertTTL:     DefaultAssertionTTL,
		now:           time.Now,
		xkeys:         map[string][]byte{},
		addrs:         map[string][]string{},
		peerids:       map[string]peer.ID{},
		seq:           map[string]uint64{},
		seenIDs:       map[string]bool{},
		order:         map[string]uint64{},
		buffer:        map[string][]*Envelope{},
		seen:          map[string]time.Time{},
		lastMsg:       map[string]time.Time{},
		topics:        append([]string(nil), n.peerTopics...),
		keyRefs:       append([]topicKeyRef(nil), n.peerKeys...),
		policyGate:    n,
		permissions:   n.advertisedCapabilities,
		policyRefresh: DefaultPresenceRefreshInterval,
		live:          n.peerSendLive,
		// The handle is NOT claimed here: a peer link may run without a
		// datastore (ADR 0011), and claiming would make assembly refuse a
		// navi that declares peers but no datastore candidate. The handle
		// level outbox helpers read the bound backend, so an unbound handle
		// simply leaves the outbox memory-only.
		ds: n.Datastores.Handle(),
	}, nil
}

// Name identifies the link in diagnostics and the health view.
func (l *peerLink) Name() string { return "peer-link" }

// Start runs the link until ctx is cancelled.
func (l *peerLink) Start(ctx context.Context, deps connector.Deps) error {
	if l.h == nil {
		return fmt.Errorf("peer-link: no libp2p host")
	}
	run, cancel := context.WithCancel(ctx)
	l.close = cancel
	l.deps = deps

	// Direct delivery: a peer dials US and pushes a sealed envelope; the ack
	// rides the same stream back.
	l.h.SetStreamHandler(ProtocolDeliver, func(s network.Stream) { l.serveDeliver(s) })

	// The topic channel (NAVI-761, ADR 0070): build the floodsub bus, resolve
	// the declared group keys, and join the declared topics. A key that cannot
	// be resolved is a Start failure 2014 a topic that cannot be sealed must not
	// become a plaintext channel. A link with no topics runs pairwise only.
	if err := l.startTopicChannel(run); err != nil {
		cancel()
		return err
	}

	// Register presence with each relay, then keep it warm. A failed first
	// registration is not a Start failure: the refresh loop retries, and a
	// navi whose relay is down still serves its peers directly.
	for _, relayAddr := range l.relays {
		if err := l.connectRelay(run, relayAddr); err != nil {
			deps.Log.Warn("peer-link: relay registration failed; the refresh loop retries",
				"relay", relayAddr, "err", err)
		}
	}
	go l.refreshLoop(run)

	// A policy change re-pushes the assertion (NAVI-752; ADR 0042 decision 1):
	// the refresh loop above keeps the registration WARM, this one keeps it
	// TRUE. It runs only when the link can advertise something — a navi with
	// no declared surface has nothing that can change.
	if l.permissions != nil {
		go l.policyRefreshLoop(run)
	}

	// Pull for held mail on the poll cadence.
	if len(l.relays) > 0 {
		go l.mailboxLoop(run)
	}

	// Reload the durable outbox BEFORE the retry loop runs: the messages a
	// previous process staged and never had acknowledged are pending work,
	// not lost mail.
	l.loadOutbox()

	// Restore the durable INBOX before any envelope can be accepted: the
	// per-sender ordering high-water and the seen-id set a previous process
	// persisted, so a restart RESUMES ordering instead of resetting it — the
	// next envelope from a peer is delivered, not buffered as a permanent gap
	// (ADR 0071 decision 5).
	l.loadInbox()

	// Drain the outbox on the retry cadence.
	go l.outboxLoop(run)

	l.live.Set(l)
	return nil
}

// Stop stops the link and clears the egress gate. The learned keys are
// discarded with it; the OUTBOX is not — its pending messages are durable
// (ADR 0059 decision 3), and the next process reloads and resends them.
func (l *peerLink) Stop() error {
	if l.topic != nil {
		l.topic.stop()
	}
	if l.close != nil {
		l.close()
	}
	l.live.Clear()
	return nil
}

// ── sending ─────────────────────────────────────────────────────────────

// Send delivers text to a peer navi: direct with a synchronous ack when the
// peer is reachable, store-and-forward through the relays' mailboxes when it
// is not. Either way the outbox holds the message until an ACK envelope for
// it comes back, so delivery is at-least-once end to end (ADR 0059 decision
// 3). re names the envelope this message replies to. The returned id is the
// envelope's — the correlation handle a reply names in its `re`.
func (l *peerLink) Send(ctx context.Context, to principal.Ref, text string, re string) (string, error) {
	if to.Kind() != principal.KindNavi {
		return "", fmt.Errorf("peer-link: %s is not a navi", to)
	}
	if l.rosterPeer(to) == nil {
		return "", fmt.Errorf("peer-link: %s is not in the declared peer roster (a peer is declared, not discovered)", to)
	}
	// The permission gate (U4, ADR 0060 decision 2): reachability is not
	// permission. A navi that has not granted send:<peer> — in the compiled
	// ceiling, or in its runtime document — does not send, and the refusal
	// comes BEFORE the envelope is built or signed, so nothing leaves.
	if err := l.peerSendGate(to); err != nil {
		return "", err
	}
	env, err := NewPeerEnvelope(l.id.Ref(), to, re, l.nextSeq(to), []byte(text), l.now())
	if err != nil {
		return "", err
	}
	env.ExpiresAt = l.now().Add(DefaultEnvelopeTTL)
	signed, err := SignPeerEnvelope(env, l.id)
	if err != nil {
		return "", err
	}
	return env.ID, l.deliver(ctx, signed, env)
}

// deliver sends a signed envelope: direct first (synchronous ack), then the
// relay mailboxes, and the outbox holds the copy until the ACK envelope
// comes back. The only errors a caller sees are hard failures (an unknown
// agreement key, a misdeclared peer): a message that could not be delivered
// YET is staged and retried, which is not an error.
func (l *peerLink) deliver(ctx context.Context, signed *signedPeerEnvelope, env *Envelope) error {
	// Sending is message activity with the peer, whether it lands direct or
	// goes to a relay's mailbox (NAVI-594).
	l.mu.Lock()
	l.lastMsg[env.To] = l.now()
	l.mu.Unlock()
	sealed, err := l.sealTo(signed, env)
	if err != nil {
		return err
	}
	if err := l.deliverDirect(ctx, env, sealed); err == nil {
		return nil // delivered and acked
	}
	mailed := false
	for _, relayAddr := range l.relays {
		if err := l.mailboxPut(ctx, relayAddr, env, sealed); err == nil {
			mailed = true
		}
	}
	l.stage(env, sealed) // held until the ack envelope returns
	if !mailed {
		return fmt.Errorf("peer-link: %s: no relay accepted the mail; queued for retry", env.To)
	}
	return nil
}

// deliverDirect dials the peer and pushes the sealed envelope on a delivery
// stream, waiting for the synchronous ack.
func (l *peerLink) deliverDirect(ctx context.Context, env *Envelope, sealed []byte) error {
	target, addrs, err := l.reach(env.To)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if err := l.tryDial(ctx, target, a, sealed, env); err == nil {
			return nil
		}
	}
	return fmt.Errorf("peer-link: no reachable address for %s", env.To)
}

// reach resolves a peer's address facts: the PeerID to dial (a trust fact —
// only what a verified presence assertion taught) and the addresses to try
// (learned addresses first, then the roster's declared ones).
func (l *peerLink) reach(toRef string) (peer.ID, []string, error) {
	to, err := principal.Parse(toRef)
	if err != nil {
		return "", nil, fmt.Errorf("peer-link: %w", err)
	}
	l.mu.Lock()
	target := l.peerids[toRef]
	learned := append([]string(nil), l.addrs[toRef]...)
	l.mu.Unlock()

	if p := l.rosterPeer(to); p != nil {
		for _, a := range p.Addrs() {
			ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(a))
			if err != nil {
				continue // a malformed declared address is skipped, not fatal
			}
			if target == "" {
				target = ai.ID // a declared address names its PeerID (/p2p/...)
			}
			for _, ma := range ai.Addrs {
				learned = append(learned, ma.String())
			}
		}
	}
	if target == "" {
		return "", nil, fmt.Errorf("peer-link: %s: no PeerID known (its presence assertion has not been seen)", toRef)
	}
	return target, learned, nil
}

// tryDial dials one address (or bare, on an established connection) and
// pushes the sealed envelope, waiting for the ack.
func (l *peerLink) tryDial(ctx context.Context, target peer.ID, addr string, sealed []byte, env *Envelope) error {
	dctx, cancel := context.WithTimeout(ctx, l.ackTimeout)
	defer cancel()

	infos := []peer.AddrInfo{{ID: target}}
	if addr != "" {
		if ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(addr)); err == nil {
			// The address named its own /p2p/<id>; the ID is overridden with
			// the trust fact.
			ai.ID = target
			infos = append([]peer.AddrInfo{*ai}, infos...)
		} else if maddr := multiaddr.StringCast(addr); maddr != nil {
			// A bare transport address (a presence assertion's): dial it
			// with the trusted ID.
			infos = append([]peer.AddrInfo{{ID: target, Addrs: []multiaddr.Multiaddr{maddr}}}, infos...)
		}
	}

	for _, ai := range infos {
		if err := l.h.Connect(dctx, ai); err != nil {
			continue
		}
		s, err := l.h.NewStream(dctx, target, ProtocolDeliver)
		if err != nil {
			continue
		}
		err = func() error {
			defer s.Close()
			if err := writeFrame(s, sealed); err != nil {
				return err
			}
			rep, err := readFrame(s)
			if err != nil {
				return err
			}
			if string(rep) != env.ID {
				return fmt.Errorf("peer-link: ack mismatch: %q", string(rep))
			}
			return nil
		}()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("peer-link: dial %s failed", target)
}

// mailboxPut hands a sealed envelope to one relay's mailbox for its
// recipient. The mailbox KEY is the recipient's PeerID — a fact learned from
// its verified presence assertion, so store-and-forward requires the peer to
// have published presence at least once (ADR 0059 decision 5).
func (l *peerLink) mailboxPut(ctx context.Context, relayAddr string, env *Envelope, sealed []byte) error {
	rp, err := l.dialRelay(ctx, relayAddr)
	if err != nil {
		return err
	}
	s, err := l.h.NewStream(ctx, rp, relay.ProtocolMailbox)
	if err != nil {
		return err
	}
	defer s.Close()
	l.mu.Lock()
	to := l.peerids[env.To]
	l.mu.Unlock()
	if to == "" {
		return fmt.Errorf("peer-link: %s: recipient PeerID unknown (no presence assertion seen)", env.To)
	}
	if _, err := s.Write([]byte{relay.VerbDeliver}); err != nil {
		return err
	}
	if err := writeFrame(s, []byte(to.String())); err != nil {
		return err
	}
	if err := writeFrame(s, mailboxEntryBytes(env.ID, env.ExpiresAt, sealed)); err != nil {
		return err
	}
	// The relay's submit ack: the mail is held (or refused — the outbox
	// retries either way).
	rep, err := readFrame(s)
	if err != nil {
		return err
	}
	if len(rep) != 1 || rep[0] != 0x01 {
		return fmt.Errorf("peer-link: mailbox put refused")
	}
	return nil
}

// dialRelay connects to a declared relay (its address names the /p2p/<id>).
func (l *peerLink) dialRelay(ctx context.Context, relayAddr string) (peer.ID, error) {
	ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(relayAddr))
	if err != nil {
		return "", fmt.Errorf("peer-link: relay %s: %w", relayAddr, err)
	}
	if err := l.h.Connect(ctx, *ai); err != nil {
		return "", fmt.Errorf("peer-link: relay %s: %w", relayAddr, err)
	}
	return ai.ID, nil
}

// connectRelay dials a relay and pushes this navi's presence assertion.
func (l *peerLink) connectRelay(ctx context.Context, relayAddr string) error {
	rp, err := l.dialRelay(ctx, relayAddr)
	if err != nil {
		return err
	}
	return l.pushAssertion(ctx, rp)
}

// pushAssertion publishes the navi's signed presence assertion to one relay
// (ADR 0042 decision 1: the push keeps the common path warm). The assertion
// is composed by presenceAssertion, so the advertised permissions travel with
// every push (NAVI-752).
func (l *peerLink) pushAssertion(ctx context.Context, rp peer.ID) error {
	assertion, err := l.presenceAssertion()
	if err != nil {
		return err
	}
	s, err := l.h.NewStream(ctx, rp, relay.ProtocolPresence)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.Write([]byte{relay.VerbAssert}); err != nil {
		return err
	}
	if err := writeStringList(s, l.selfScopes); err != nil {
		return err
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(l.assertTTL/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		return err
	}
	if err := writeFrame(s, assertion); err != nil {
		return err
	}
	// The relay's submit ack: the assertion is stored (or the stream dies
	// trying).
	rep, err := readFrame(s)
	if err != nil {
		return err
	}
	if len(rep) != 1 || rep[0] != 0x01 {
		return fmt.Errorf("peer-link: presence push refused")
	}
	// The relay stored it, so this navi's own presence was just asserted
	// (NAVI-954): stamp the time the presence object type reports as last_seen.
	// Remember the advertised set too, so policyRefreshLoop re-pushes only when
	// it changes (NAVI-752).
	var fp string
	if l.permissions != nil {
		fp = presenceFingerprint(l.permissions())
	}
	l.mu.Lock()
	l.lastPublished = l.now()
	if l.permissions != nil {
		l.surfacePublished = fp
	}
	l.mu.Unlock()
	return nil
}

// PresencePeers answers "who is out there" (ADR 0059 decision 5): a pull
// query to each relay for a scope's peers. Every returned assertion is
// verified against this navi's own pinned keys — the relay's answer is a
// hint, and verification is the querier's job (ADR 0042 decision 2). A
// verified assertion teaches the link the peer's agreement key, addresses,
// and PeerID, which is what later sends seal and dial with.
func (l *peerLink) PresencePeers(ctx context.Context, scope string) ([]*PresenceAssertion, error) {
	var out []*PresenceAssertion
	var firstErr error
	for _, relayAddr := range l.relays {
		rp, err := l.dialRelay(ctx, relayAddr)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s, err := l.h.NewStream(ctx, rp, relay.ProtocolPresence)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		err = func() error {
			defer s.Close()
			if _, err := s.Write([]byte{relay.VerbQuery}); err != nil {
				return err
			}
			if err := writeFrame(s, []byte(scope)); err != nil {
				return err
			}
			for {
				blob, err := readFrame(s)
				if err != nil {
					return err
				}
				if len(blob) == 0 {
					return nil // end marker
				}
				a, err := VerifyPresenceAssertion(blob, l.now(), l.trust.Resolve)
				if err != nil {
					// One bad answer does not poison the rest; it is
					// reported, not swallowed.
					l.deps.Log.Warn("peer-link: presence assertion refused", "err", err)
					continue
				}
				if a.Ref == l.id.Ref().String() {
					continue // our own assertion echoes back; not a peer
				}
				l.learn(a)
				out = append(out, a)
			}
		}()
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// learn records a verified assertion's facts: the agreement key (what sends
// seal to), the addresses (what sends dial), and the PeerID (the identity
// the address facts belong to).
func (l *peerLink) learn(a *PresenceAssertion) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.xkeys[a.Ref] = append([]byte(nil), a.XKey...)
	l.addrs[a.Ref] = append([]string(nil), a.Addrs...)
	if id, err := peer.Decode(a.PeerID); err == nil {
		l.peerids[a.Ref] = id
	}
	// A verified assertion is hearing from the peer (NAVI-594): the presence
	// fact the object surface reports.
	l.seen[a.Ref] = l.now()
}

// sealTo seals a signed envelope to its recipient's learned agreement key.
func (l *peerLink) sealTo(signed *signedPeerEnvelope, env *Envelope) ([]byte, error) {
	l.mu.Lock()
	xKey := l.xkeys[env.To]
	l.mu.Unlock()
	if xKey == nil {
		return nil, fmt.Errorf("peer-link: %s: no agreement key known (its presence assertion or a received message teaches it; nothing is sealed to an unverified key)", env.To)
	}
	return SealPeerEnvelope(signed, l.id, xKey)
}

// nextSeq hands out the per-peer sequence number.
func (l *peerLink) nextSeq(to principal.Ref) uint64 {
	l.mu.Lock()
	l.seq[to.String()]++
	seq := l.seq[to.String()]
	l.mu.Unlock()
	// Persist the high-water mark so a restart resumes numbering here rather
	// than reusing a sequence the receiver has already seen.
	l.persistOutboxSeq(to, seq)
	return seq
}

// stage records an undelivered message for the retry loop — in memory, and
// in the durable outbox under the message's own key (ADR 0046 decision 7:
// per-message keys are what keep distinct messages from coalescing into the
// last one written). The sealed envelope is stored VERBATIM: a resend reuses
// the same bytes, id and sequence, so the receiver's dedup and ordering still
// recognise it.
func (l *peerLink) stage(env *Envelope, sealed []byte) {
	to, err := principal.Parse(env.To)
	if err != nil {
		l.deps.Log.Error("peer-link: undelivered envelope could not be staged",
			"envelope", env.ID, "err", err)
		return
	}
	rec := datastore.PeerOutboxRecord{
		ID:        env.ID,
		To:        to,
		Sealed:    sealed,
		Seq:       env.Seq,
		SentAt:    l.now(),
		ExpiresAt: env.ExpiresAt,
	}
	l.mu.Lock()
	for _, e := range l.outbox {
		if e.ID == env.ID {
			l.mu.Unlock()
			return
		}
	}
	l.outbox = append(l.outbox, rec)
	l.mu.Unlock()
	l.persistOutboxRecord(rec)
}

// rosterPeer returns the declared peer for ref, or nil.
func (l *peerLink) rosterPeer(ref principal.Ref) *Peer {
	for _, p := range l.roster.All() {
		if p.Ref() == ref {
			return p
		}
	}
	return nil
}

// ── receiving ───────────────────────────────────────────────────────────

// serveDeliver answers one direct delivery stream: open the sealed envelope,
// accept it, and answer with the accepted id — the synchronous ack.
func (l *peerLink) serveDeliver(s network.Stream) {
	defer s.Close()
	sealed, err := readFrame(s)
	if err != nil {
		return
	}
	env, err := l.accept(sealed, "direct")
	if err != nil {
		_ = writeFrame(s, []byte("error: "+err.Error()))
		return
	}
	_ = writeFrame(s, []byte(env.ID))
}

// accept is the receiving half: verify, dedup, order, and turn the message
// into a thought attributed to the peer principal (ADR 0059 decisions 3-4).
// A refused envelope is not acked; a duplicate IS (the sender is waiting on
// the ack, and idempotent re-ack is what at-least-once means).
func (l *peerLink) accept(sealed []byte, via string) (*Envelope, error) {
	now := l.now()
	env, senderXKey, err := OpenPeerEnvelope(sealed, l.id, now, l.verifySender)
	if err != nil {
		return nil, err
	}
	from, err := principal.Parse(env.From)
	if err != nil {
		return nil, fmt.Errorf("peer-link: %w", err)
	}
	if l.rosterPeer(from) == nil {
		return nil, fmt.Errorf("%s is not in the declared peer roster", from)
	}
	// Learn the sender's agreement key: the verified signature vouched for
	// it, so a reply can be sealed to it without a relay round trip.
	l.mu.Lock()
	l.xkeys[env.From] = append([]byte(nil), senderXKey...)
	l.seen[env.From] = now
	if env.Kind == peerKindAck {
		l.mu.Unlock()
		l.acked(env.Re)
		return env, nil
	}
	// Dedup by id, then order per sender.
	if l.seenIDs[env.ID] {
		l.mu.Unlock()
		return env, nil // already processed; acking again is harmless
	}
	expected := l.order[env.From] + 1
	switch {
	case env.Seq == expected:
		l.order[env.From] = env.Seq
		l.seenIDs[env.ID] = true
		l.mu.Unlock()
		// The mark and the seen id are persisted at DELIVERY and nowhere else
		// (ADR 0071 decision 6): the mark is a FLOOR, never a claim, so a
		// genuine gap stays un-marked and still buffers after a restart. An
		// envelope that is only BUFFERED is deliberately NOT recorded as seen —
		// the buffer itself is memory-resident (open question 1), so marking an
		// undelivered id seen would make its post-restart redelivery collide on
		// the id dedup and be silently dropped.
		l.persistInboxOrder(from, env.Seq)
		l.persistInboxSeen(from, env)
		l.inbound(env, via)
		l.drainBuffer(env.From)
	case env.Seq > expected:
		// A gap: hold until the missing sequences arrive (at-least-once
		// retries and mailboxes reorder; the conversation must not). Nothing is
		// persisted here — the envelope has not been delivered, so it is not
		// marked (decision 6) and it is not recorded seen, so a redelivery after
		// a restart buffers exactly as it would have before the crash.
		if len(l.buffer[env.From]) < inboxBuffer {
			l.buffer[env.From] = append(l.buffer[env.From], env)
		}
		l.mu.Unlock()
	default:
		// An already-delivered sequence: the id dedup caught the common
		// case; a buffered duplicate lands here.
		l.mu.Unlock()
	}
	return env, nil
}

// drainBuffer delivers buffered envelopes whose sequence has come due.
func (l *peerLink) drainBuffer(from string) {
	for {
		l.mu.Lock()
		buf := l.buffer[from]
		next := l.order[from] + 1
		idx := -1
		for i, e := range buf {
			if e.Seq == next {
				idx = i
				break
			}
		}
		if idx < 0 {
			l.mu.Unlock()
			return // the gap has not filled yet
		}
		e := buf[idx]
		l.order[from] = e.Seq
		l.seenIDs[e.ID] = true
		l.buffer[from] = append(buf[:idx], buf[idx+1:]...)
		l.mu.Unlock()
		if ref, err := principal.Parse(from); err == nil {
			// The drained envelope is now DELIVERED: advance the mark to its
			// sequence and record the seen id, exactly as the in-order arm does
			// (ADR 0071 decision 6 — the mark is written only at delivery).
			l.persistInboxOrder(ref, e.Seq)
			l.persistInboxSeen(ref, e)
		}
		l.inbound(e, "reordered")
	}
}

// inbound turns a verified peer message into a thought attributed to the
// peer principal (ADR 0014: an inbound integration; ADR 0021 decision 10:
// the peer is a principal). The id is deterministic from the sender and the
// envelope id, so a redelivery that slips past dedup collides on the queue
// rather than spawning a second thought.
func (l *peerLink) inbound(env *Envelope, via string) {
	from, err := principal.Parse(env.From)
	if err != nil {
		return // already parsed once in accept; unreachable
	}
	now := l.now()
	l.mu.Lock()
	l.seen[env.From] = now
	l.lastMsg[env.From] = now
	l.mu.Unlock()
	t := &thought.Thought{
		ID:     fmt.Sprintf("peer-%s-%s", from.Name(), env.ID),
		Prompt: string(env.Body),
		Status: thought.ThoughtPending,
		Origin: from,
		OriginInfo: thought.OriginInfo{
			Transport:  "libp2p",
			Channel:    "peer",
			RemoteAddr: via,
			At:         now,
		},
		Priority:  connector.DefaultPriority,
		CreatedAt: now,
		UpdatedAt: now,
		Metadata: map[string]string{
			"connector": "peer",
			"envelope":  env.ID,
			"peer":      env.From,
		},
	}
	if env.Re != "" {
		t.Metadata["re"] = env.Re
	}
	if l.deps.ThoughtSystem != nil {
		if err := l.deps.ThoughtSystem.Enqueue(t); err != nil {
			l.deps.Log.Error("peer-link: inbound message could not be enqueued",
				"from", env.From, "envelope", env.ID, "err", err)
		}
	}
}

// verifySender verifies an envelope's signature against the key the trust
// store pins for the claimed sender (ADR 0042 decision 2: the carried key
// identifies, the pin decides).
func (l *peerLink) verifySender(from principal.Ref, payload, sig []byte) error {
	p, err := l.trust.Resolve(from)
	if err != nil {
		return fmt.Errorf("sender is not pinned in the trust store: %w", err)
	}
	return p.Verify(payload, sig, l.now())
}

// acked drops an outbox entry whose ACK envelope came back (ADR 0059
// decision 3: the sender's copy is cleared on ack, and not before).
func (l *peerLink) acked(id string) {
	l.mu.Lock()
	kept := l.outbox[:0]
	for _, e := range l.outbox {
		if e.ID != id {
			kept = append(kept, e)
		} else {
			// An ack is the peer answering: it is message activity with the
			// recipient (NAVI-594).
			l.lastMsg[e.To.String()] = l.now()
		}
	}
	l.outbox = kept
	l.mu.Unlock()
	l.removeOutboxRecord(id)
}

// ── durable outbox (ADR 0059 decision 3, ADR 0046 decisions 6-7) ─────────
//
// The in-memory slice above is the retry queue; these helpers are the
// persistence beneath it. A navi with no datastore bound (ADR 0011) runs
// memory-only, which is the older behaviour — the helpers no-op.

// outboxAvailable reports whether the durable outbox can be reached.
func (l *peerLink) outboxAvailable() bool {
	return l.ds != nil && l.ds.Bound()
}

// persistOutboxRecord writes one pending message durably. It is the
// SYNCHRONOUS path: the loss of this write loses a message the sender's Send
// already returned an id for, and Send is a tool call, not the run loop.
func (l *peerLink) persistOutboxRecord(rec datastore.PeerOutboxRecord) {
	if !l.outboxAvailable() {
		return
	}
	if err := l.ds.SaveOutboxRecord(l.id.Ref(), rec); err != nil {
		l.deps.Log.Error("peer-link: pending message could not be persisted; retry is memory-only",
			"envelope", rec.ID, "err", err)
	}
}

// removeOutboxRecord drops a pending message durably (the ack path, and
// expiry). It is asynchronous: a lost removal costs a redelivery the receiver
// dedupes by id.
func (l *peerLink) removeOutboxRecord(id string) {
	if !l.outboxAvailable() {
		return
	}
	l.ds.DeleteOutboxRecord(l.id.Ref(), id)
}

// persistOutboxSeq stages the per-peer sequence high-water mark. The key is
// per peer, where replace semantics is correct (latest wins).
func (l *peerLink) persistOutboxSeq(peer principal.Ref, seq uint64) {
	if !l.outboxAvailable() {
		return
	}
	l.ds.StageOutboxSeq(l.id.Ref(), peer, seq)
}

// loadOutbox restores the pending messages a previous process staged. It runs
// at Start, before the retry loop. Messages already past their ExpiresAt are
// given up on here (ADR 0046 decision 6) rather than carried forward and
// retried; the per-peer sequence high-water mark is restored too, recovering
// a mark lost in the writer's unflushed tail from the messages themselves.
func (l *peerLink) loadOutbox() {
	if !l.outboxAvailable() {
		l.deps.Log.Info("peer-link: no datastore bound; the outbox is memory-only (ADR 0011)")
		return
	}
	recs, err := l.ds.LoadOutbox(l.id.Ref())
	if err != nil {
		l.deps.Log.Error("peer-link: durable outbox could not be loaded", "err", err)
		return
	}
	seqs, err := l.ds.LoadOutboxSeqs(l.id.Ref())
	if err != nil {
		l.deps.Log.Error("peer-link: outbox sequence marks could not be loaded", "err", err)
	}
	now := l.now()
	var restored, dropped int
	l.mu.Lock()
	for _, rec := range recs {
		if !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now) {
			dropped++
			l.mu.Unlock()
			l.removeOutboxRecord(rec.ID)
			l.deps.Log.Info("peer-link: outbox message expired on load; given up", "envelope", rec.ID)
			l.mu.Lock()
			continue
		}
		l.outbox = append(l.outbox, rec)
		restored++
	}
	// The high-water mark is the max of the persisted mark and the highest
	// sequence among the restored messages, so a mark lost in the unflushed
	// tail cannot make the next send reuse a sequence the receiver has seen.
	for peer, seq := range seqs {
		if seq > l.seq[peer] {
			l.seq[peer] = seq
		}
	}
	for _, rec := range l.outbox {
		if key := rec.To.String(); rec.Seq > l.seq[key] {
			l.seq[key] = rec.Seq
		}
	}
	l.mu.Unlock()
	if restored > 0 || dropped > 0 {
		l.deps.Log.Info("peer-link: durable outbox restored", "restored", restored, "expired", dropped)
	}
}

// ── durable inbox (ADR 0071) ─────────────────────────────────────────────
//
// The in-memory maps above are the hot path; these helpers are the restart
// seam beneath them, mirroring the durable-outbox helpers. A navi with no
// datastore bound (ADR 0011) runs memory-only — a restart then resets
// ordering, which is the older behaviour (ADR 0071 decision 7).

// persistInboxOrder writes the receiver's per-sender ordering high-water mark
// durably. It is the SYNCHRONOUS path: the mark is what makes a restart resume
// ordering rather than buffer the next envelope as a permanent gap, so the one
// write the defect turns on is not left to the writer's unflushed tail. It is
// called only at delivery (ADR 0071 decision 6), never when an envelope is
// merely buffered.
func (l *peerLink) persistInboxOrder(from principal.Ref, seq uint64) {
	if !l.outboxAvailable() {
		return
	}
	if err := l.ds.SaveInboxOrder(l.id.Ref(), from, seq); err != nil {
		l.deps.Log.Error("peer-link: inbox ordering mark could not be persisted; a restart may re-buffer",
			"peer", from, "seq", seq, "err", err)
	}
}

// persistInboxSeen stages one DELIVERED envelope id on the ordered writer. It
// is asynchronous: a lost write costs a redelivery, and the deterministic
// inbound id (peer-<from>-<envelope id>) makes that redelivery collide on the
// queue rather than duplicate a thought (ADR 0071 decision 3). Only a
// delivered envelope is ever recorded seen — an undelivered (buffered) one is
// not, so its redelivery after a restart is not swallowed by the id dedup.
func (l *peerLink) persistInboxSeen(from principal.Ref, env *Envelope) {
	if !l.outboxAvailable() {
		return
	}
	l.ds.StageInboxSeen(l.id.Ref(), datastore.SeenID{ID: env.ID, From: from, Seq: env.Seq})
}

// removeInboxSeen drops one seen id durably (the load-time prune). It is
// asynchronous: a lost removal costs at most a stale entry the next load
// prunes again.
func (l *peerLink) removeInboxSeen(id string) {
	if !l.outboxAvailable() {
		return
	}
	l.ds.DeleteInboxSeen(l.id.Ref(), id)
}

// loadInbox restores the receiver state a previous process persisted. It runs
// at Start, before the receive path can see an envelope:
//
//   - order[from] is restored from the per-sender high-water, so a peer's next
//     envelope resumes at mark+1 instead of buffering as a gap;
//   - the seen set is restored, so a redelivery collides on the deterministic
//     inbound id rather than duplicating a thought;
//   - a seen entry at or below its sender's mark is PRUNED (and removed from
//     the store): the monotone sequence means the mark alone catches a
//     redelivery at or below it, so what the set adds is the belt-and-braces
//     case where the mark write was lost in the writer's unflushed tail while
//     the seen write landed (ADR 0071 decision 4).
func (l *peerLink) loadInbox() {
	if !l.outboxAvailable() {
		return
	}
	marks, err := l.ds.LoadInboxOrder(l.id.Ref())
	if err != nil {
		l.deps.Log.Error("peer-link: inbox ordering marks could not be loaded", "err", err)
	}
	seen, err := l.ds.LoadInboxSeen(l.id.Ref())
	if err != nil {
		l.deps.Log.Error("peer-link: inbox seen ids could not be loaded", "err", err)
	}
	var restored, pruned int
	l.mu.Lock()
	for peer, seq := range marks {
		if seq > l.order[peer] {
			l.order[peer] = seq
			restored++
		}
	}
	for _, rec := range seen {
		// Prune what the sender's mark already covers: a redelivery at or
		// below the mark is caught by the mark, so the id is redundant.
		if mark, ok := l.order[rec.From.String()]; ok && rec.Seq <= mark {
			pruned++
			l.mu.Unlock()
			l.removeInboxSeen(rec.ID)
			l.mu.Lock()
			continue
		}
		l.seenIDs[rec.ID] = true
	}
	l.mu.Unlock()
	if restored > 0 || pruned > 0 {
		l.deps.Log.Info("peer-link: durable inbox restored",
			"peers", restored, "seen", len(seen)-pruned, "pruned", pruned)
	}
}

// ── loops ───────────────────────────────────────────────────────────────

// refreshLoop re-pushes the presence assertion at half the TTL, so the relay
// never holds a stale registration for longer than the publisher's own
// refresh (ADR 0042 decision 1). A failed registration retries on a short
// backoff instead of waiting out the whole cadence — a navi whose first
// registration failed should not sit undiscovered for half a TTL.
func (l *peerLink) refreshLoop(ctx context.Context) {
	if l.assertTTL/2 <= 0 {
		return
	}
	oK := false
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			ok := true
			for _, relayAddr := range l.relays {
				rctx, cancel := context.WithTimeout(ctx, l.ackTimeout)
				if err := l.connectRelay(rctx, relayAddr); err != nil {
					ok = false
					l.deps.Log.Warn("peer-link: presence refresh failed; retrying",
						"relay", relayAddr, "err", err)
				}
				cancel()
			}
			oK = ok
			next := l.assertTTL / 2
			if !oK {
				next = 5 * time.Second
			}
			timer.Reset(next)
		}
	}
}

// mailboxLoop pulls each relay for held mail on the poll cadence (ADR 0059
// decision 5: pull, not push — a navi is not woken when mail arrives).
func (l *peerLink) mailboxLoop(ctx context.Context) {
	t := time.NewTicker(l.mailboxPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, relayAddr := range l.relays {
				l.fetchMailbox(ctx, relayAddr)
			}
		}
	}
}

// fetchMailbox pulls one relay: everything pending is accepted (dedup and
// ordering make repeats harmless), each processed envelope is acked to the
// RELAY on the stream (clearing its copy), and an ACK envelope goes back to
// the SENDER (clearing the sender's outbox copy).
func (l *peerLink) fetchMailbox(ctx context.Context, relayAddr string) {
	rp, err := l.dialRelay(ctx, relayAddr)
	if err != nil {
		return
	}
	s, err := l.h.NewStream(ctx, rp, relay.ProtocolMailbox)
	if err != nil {
		return
	}
	defer s.Close()

	if _, err := s.Write([]byte{relay.VerbFetch}); err != nil {
		return
	}
	type pendingAck struct {
		sealed []byte
		env    *Envelope
	}
	var acks []pendingAck // sealed ack envelopes + their routing, delivered after the fetch
	for {
		sealed, err := readFrame(s)
		if err != nil {
			return
		}
		if len(sealed) == 0 {
			break // end marker
		}
		env, err := l.accept(sealed, "mailbox")
		if err != nil {
			l.deps.Log.Warn("peer-link: mailbox message refused",
				"relay", relayAddr, "err", err)
			continue // refused mail is not acked; the relay expires it
		}
		// Relay-side ack: the relay deletes its copy.
		if _, err := s.Write([]byte{relay.VerbAck}); err != nil {
			return
		}
		if err := writeFrame(s, []byte(env.ID)); err != nil {
			return
		}
		// Sender-side ack: a sealed ACK envelope back to the peer, so its
		// outbox copy clears. Skipped when the ack envelope cannot be
		// sealed (unknown agreement key) — the sender's retries continue,
		// and the relay's dedup absorbs them.
		if ack, ackEnv, err := l.ackEnvelope(env); err == nil {
			acks = append(acks, pendingAck{sealed: ack, env: ackEnv})
		} else {
			l.deps.Log.Warn("peer-link: ack envelope could not be sealed; the sender will retry",
				"envelope", env.ID, "err", err)
		}
	}
	s.Close()

	// Deliver the ack envelopes through the relay mailboxes (a new stream —
	// the fetch stream is done).
	for _, pa := range acks {
		if err := l.putAck(ctx, relayAddr, pa.sealed, pa.env); err != nil {
			l.deps.Log.Warn("peer-link: ack envelope not delivered", "err", err)
		}
	}
}

// ackEnvelope builds the sealed ACK envelope for a processed message.
func (l *peerLink) ackEnvelope(env *Envelope) ([]byte, *Envelope, error) {
	from, err := principal.Parse(env.From)
	if err != nil {
		return nil, nil, err
	}
	ack, err := NewPeerEnvelope(l.id.Ref(), from, env.ID, 0, nil, l.now())
	if err != nil {
		return nil, nil, err
	}
	// The ack carries the message's id in Re; the kind is what the sender's
	// accept treats as the outbox-clearing signal.
	ack.Kind = peerKindAck
	ack.Body = nil
	// An ack needs no expiry beyond the sender's retry horizon: the default
	// envelope TTL applies (NewPeerEnvelope leaves ExpiresAt to the caller).
	ack.ExpiresAt = l.now().Add(DefaultEnvelopeTTL)
	signed, err := SignPeerEnvelope(ack, l.id)
	if err != nil {
		return nil, nil, err
	}
	sealed, err := l.sealTo(signed, ack)
	return sealed, ack, err
}

// putAck delivers one sealed ack envelope to its recipient through one
// relay's mailbox. The recipient is the SENDER of the acked message, whose
// PeerID the link learned from its verified presence or a prior message.
func (l *peerLink) putAck(ctx context.Context, relayAddr string, sealed []byte, ack *Envelope) error {
	l.mu.Lock()
	to := l.peerids[ack.To]
	l.mu.Unlock()
	if to == "" {
		// The PeerID is learned from the peer's verified presence assertion;
		// a restarted link pulls once rather than failing the ack.
		if _, err := l.PresencePeers(ctx, ""); err != nil {
			return fmt.Errorf("peer-link: %s: PeerID unknown: %w", ack.To, err)
		}
		l.mu.Lock()
		to = l.peerids[ack.To]
		l.mu.Unlock()
		if to == "" {
			return fmt.Errorf("peer-link: %s: PeerID unknown", ack.To)
		}
	}
	rp, err := l.dialRelay(ctx, relayAddr)
	if err != nil {
		return err
	}
	s, err := l.h.NewStream(ctx, rp, relay.ProtocolMailbox)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.Write([]byte{relay.VerbDeliver}); err != nil {
		return err
	}
	if err := writeFrame(s, []byte(to.String())); err != nil {
		return err
	}
	return writeFrame(s, mailboxEntryBytes(ack.ID, ack.ExpiresAt, sealed))
}

// outboxLoop retries undelivered messages on the send cadence: direct again
// (the peer may be reachable now), else the relay mailboxes again (the relay
// dedups by id, so a retry after a lost ack cannot double-store). An entry
// leaves the outbox only when its ACK envelope arrives.
func (l *peerLink) outboxLoop(ctx context.Context) {
	t := time.NewTicker(l.sendRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.drainOutbox(ctx)
		}
	}
}

func (l *peerLink) drainOutbox(ctx context.Context) {
	l.mu.Lock()
	now := l.now()
	kept := l.outbox[:0]
	var expired []string
	for _, e := range l.outbox {
		if !e.ExpiresAt.IsZero() && !e.ExpiresAt.After(now) {
			expired = append(expired, e.ID)
			continue
		}
		kept = append(kept, e)
	}
	l.outbox = kept
	pending := append([]datastore.PeerOutboxRecord(nil), l.outbox...)
	l.mu.Unlock()
	// Expiry is the outer bound (ADR 0046 decision 6): a message past its
	// ExpiresAt is given up on, not retried forever.
	for _, id := range expired {
		l.removeOutboxRecord(id)
		l.deps.Log.Info("peer-link: outbox message expired; given up", "envelope", id)
	}
	for _, e := range pending {
		// The retry carries the record's own id and expiry: the relay
		// bounds its mailbox entry by the same instant the sender does.
		env := &Envelope{ID: e.ID, To: e.To.String(), ExpiresAt: e.ExpiresAt}
		if err := l.deliverDirect(ctx, env, e.Sealed); err == nil {
			// Direct-delivered: the synchronous ack came back on the stream.
			// The outbox entry is cleared by the ACK envelope too; nothing
			// to do here but note the delivery worked.
			continue
		}
		for _, relayAddr := range l.relays {
			rctx, cancel := context.WithTimeout(ctx, l.ackTimeout)
			err := l.mailboxPut(rctx, relayAddr, env, e.Sealed)
			cancel()
			if err == nil {
				break // one relay holding it is enough for now
			}
		}
	}
}

// ── wire helpers (the same framing internal/relay serves) ───────────────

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
	if _, err := s.Read(head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n > relay.MaxMailboxMessage+relay.MaxAssertionSize {
		return nil, fmt.Errorf("peer-link: frame too large")
	}
	if n == 0 {
		return nil, nil
	}
	b := make([]byte, n)
	if err := ioReadFull(s, b); err != nil {
		return nil, err
	}
	return b, nil
}

func ioReadFull(s network.Stream, b []byte) error {
	total := 0
	for total < len(b) {
		n, err := s.Read(b[total:])
		total += n
		if err != nil {
			return err
		}
	}
	return nil
}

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

// mailboxEntryBytes frames one mailbox entry: the relay parses exactly the
// envelope id, the expiry, and the sealed blob (ADR 0042 decision 4: it sees
// ciphertext and routing metadata only).
func mailboxEntryBytes(id string, expires time.Time, sealed []byte) []byte {
	idb := []byte(id)
	out := make([]byte, 2+len(idb)+8+len(sealed))
	binary.BigEndian.PutUint16(out[:2], uint16(len(idb)))
	copy(out[2:], idb)
	binary.BigEndian.PutUint64(out[2+len(idb):2+len(idb)+8], uint64(expires.Unix()))
	copy(out[2+len(idb)+8:], sealed)
	return out
}

// peerState is one peer's live transport facts, snapshotted under the link's
// lock so the object surface (NAVI-594) reads a consistent view rather than
// reaching into the maps. It is READ-ONLY state the transport actually
// maintains: the learned PeerID and dial addresses, the last time this navi
// heard from the peer, and the last message time in either direction.
type peerState struct {
	Ref     string
	PeerID  string
	Addrs   []string
	Seen    time.Time
	LastMsg time.Time
}

// PeerStates snapshots every peer the transport has learned anything about,
// keyed by principal reference. It is the peer_state object type's source
// (NAVI-594): the link's own live state, taken under its lock, so a read
// never races the transport. An empty map means the link has learned nobody —
// which the surface renders as an empty list, not an error.
func (l *peerLink) PeerStates() map[string]peerState {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]peerState, len(l.peerids)+len(l.addrs)+len(l.seen))
	note := func(ref string) {
		if _, ok := out[ref]; ok {
			return
		}
		out[ref] = peerState{
			Ref:     ref,
			PeerID:  l.peerids[ref].String(),
			Addrs:   append([]string(nil), l.addrs[ref]...),
			Seen:    l.seen[ref],
			LastMsg: l.lastMsg[ref],
		}
	}
	for ref := range l.peerids {
		note(ref)
	}
	for ref := range l.addrs {
		note(ref)
	}
	for ref := range l.seen {
		note(ref)
	}
	return out
}

// LastPublished reports when this navi last pushed its own presence assertion
// to a relay, or the zero time when it never has (NAVI-954). It is the
// presence object type's last_seen: the one time fact the link owns about the
// navi's OWN presence.
func (l *peerLink) LastPublished() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastPublished
}

// targetPeerIDString returns the learned PeerID for a principal ref, or "".
func (l *peerLink) targetPeerIDString(ref string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if id := l.peerids[ref]; id != "" {
		return id.String()
	}
	return ""
}

// ── compile-time check ──────────────────────────────────────────────────

var _ connector.Connector = (*peerLink)(nil)

// setPeerLink / runningPeerLink guard the link field: serve writes it from
// the run goroutine while a test (or a diagnostic) may read it concurrently.
func (n *Navi) setPeerLink(l *peerLink) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.peerLink = l
}

func (n *Navi) runningPeerLink() *peerLink {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.peerLink
}

// setPeerHost / runningPeerHost guard the host field the same way
// setPeerLink does: serve assigns it from the run goroutine.
func (n *Navi) setPeerHost(ph *peerHost) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.peerHost = ph
}

func (n *Navi) runningPeerHost() *peerHost {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.peerHost
}
