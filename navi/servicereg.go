package navi

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// This file is the navi's rendezvous QUERIER (NAVI-563 U3; ADR 0061 decisions
// 4-7): how a navi finds the services its peers and providers publish, and the
// only place in the navi a service record is believed.
//
// It is the read side of the surface internal/relay serves, and it follows
// navi/peerlink.go's discipline rather than inventing a second one:
//
//   - DECLARED RELAYS ONLY. The querier asks the relays the navi's own
//     configuration declares (WithPeerRelays), never a relay a result pointed
//     it at. A relay can withhold or lie about what exists; it can never extend
//     the set of parties this navi trusts (ADR 0061 decision 6).
//   - PINNED-KEY VERIFICATION, per record. Every returned blob is verified
//     against a key this navi's own trust store resolves for the provider the
//     record names — the carried identity identifies WHICH pin to use and never
//     establishes trust (ADR 0042 decision 2). An unpinned provider is
//     dropped, because discovery never onboards trust (ADR 0042 decision 3).
//   - ONE BAD RECORD NEVER POISONS THE REST. Each is verified independently; a
//     refusal is reported through the log and dropped, not swallowed.
//   - NO CA. There is no authority that attests a provider; the pin is the
//     anchor (ADR 0061 decision 6).
//
// What this file deliberately does NOT do is add anything: it returns verified
// records, and adding a service connector stays an operator's act (ADR 0032
// decision 8). Discovery informs; it never widens.

// DefaultServiceQueryTimeout bounds one relay round trip. A relay that has gone
// away must not hold a discovery call open.
const DefaultServiceQueryTimeout = 20 * time.Second

// ServiceProvider is one verified provider of a service: the record the
// publisher signed, and the relay that answered with it. The relay is carried
// so a caller can say WHERE a listing came from — a hint's provenance is worth
// keeping — and never so it can be used as an authority.
type ServiceProvider struct {
	// Record is the VERIFIED record. Everything in it has been checked against
	// a key this navi pins.
	Record *rendezvous.ServiceRecord
	// Relay is the declared relay address that answered with it.
	Relay string
}

// Ref is the provider's principal reference.
func (p ServiceProvider) Ref() string { return p.Record.Provider }

// ServiceRecords queries every DECLARED relay for the records matching a scope
// and a name, verifies each against this navi's pinned trust store, drops
// everything that does not verify, and returns what is left — deduped, so the
// same record answered by two relays (or twice by one) appears once.
//
// An empty name means every name in the scope; an empty scope means everything
// the declared relays hold. A relay that cannot be reached is reported through
// the logger and skipped: one relay being down must not blind a navi to the
// others, and the answer is a hint either way (ADR 0042 decision 9).
//
// The error returned is only for a call that could not be made at all — no
// declared relays, no peer host, no trust source. An empty result is a
// legitimate answer: nothing verified.
func (n *Navi) ServiceRecords(ctx context.Context, scope, name string) ([]ServiceProvider, error) {
	if len(n.peerRelays) == 0 {
		return nil, fmt.Errorf("%w: no peer relays are declared (WithPeerRelays), so there is nothing to ask", ErrInvalid)
	}
	if n.trust == nil {
		return nil, fmt.Errorf("%w: service records are verified against the navi's pinned keys, and no trust source is declared", ErrInvalid)
	}
	ph := n.runningPeerHost()
	if ph == nil || ph.Host() == nil {
		return nil, fmt.Errorf("%w: the rendezvous querier needs the peer host (WithPeerHost)", ErrInvalid)
	}
	now := time.Now()
	seen := map[string]bool{}
	out := []ServiceProvider{}
	for _, relayAddr := range n.peerRelays {
		blobs, err := n.queryRelay(ctx, ph.Host(), relayAddr, scope, name)
		if err != nil {
			n.logger().Warn("service-rendezvous: a declared relay could not be asked",
				"relay", relayAddr, "scope", scope, "name", name, "err", err)
			continue
		}
		for _, blob := range blobs {
			rec, err := rendezvous.VerifyServiceRecord(blob, now, n.serviceKeyResolver())
			if err != nil {
				// One bad record does not poison the rest: it is reported and
				// dropped. The relay is untrusted by construction (ADR 0042
				// decision 2), so a bad answer is expected traffic.
				n.logger().Warn("service-rendezvous: record refused",
					"relay", relayAddr, "err", err)
				continue
			}
			key := rec.Provider + "\x00" + rec.PeerID + "\x00" + rec.Name + "\x00" + string(blob)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, ServiceProvider{Record: rec, Relay: relayAddr})
		}
	}
	return out, nil
}

// serviceKeyResolver resolves a provider's reference to the Ed25519 key this
// navi PINS for it. An unknown principal is an error, which is how "discovery
// never onboards trust" is enforced: the record is dropped rather than the pin
// created (ADR 0042 decision 3).
func (n *Navi) serviceKeyResolver() rendezvous.KeyResolver {
	return func(ref principal.Ref) (ed25519.PublicKey, error) {
		p, err := n.trust.Resolve(ref)
		if err != nil {
			return nil, err
		}
		key := keyOf(p)
		if key == nil {
			return nil, fmt.Errorf("%s holds no Ed25519 key to verify a record against", ref)
		}
		return key, nil
	}
}

// queryRelay asks one declared relay over the navi's own host, using the same
// framing peerlink.go uses and the protocol internal/relay serves.
func (n *Navi) queryRelay(ctx context.Context, h host.Host, relayAddr, scope, name string) ([][]byte, error) {
	ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(relayAddr))
	if err != nil {
		return nil, fmt.Errorf("service-rendezvous: relay %s: %w", relayAddr, err)
	}
	dctx, cancel := context.WithTimeout(ctx, DefaultServiceQueryTimeout)
	defer cancel()
	if err := h.Connect(dctx, *ai); err != nil {
		return nil, fmt.Errorf("service-rendezvous: relay %s: %w", relayAddr, err)
	}
	s, err := h.NewStream(dctx, ai.ID, rendezvous.ProtocolID)
	if err != nil {
		return nil, fmt.Errorf("service-rendezvous: relay %s: %w", relayAddr, err)
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(DefaultServiceQueryTimeout))

	if err := rendezvous.WriteQuery(s, scope, name); err != nil {
		return nil, fmt.Errorf("service-rendezvous: relay %s: %w", relayAddr, err)
	}
	blobs, err := rendezvous.ReadRecords(s)
	if err != nil {
		return nil, fmt.Errorf("service-rendezvous: relay %s: %w", relayAddr, err)
	}
	return blobs, nil
}

// logger returns the navi's logger, or a discarding one before Run has wired
// it: a discovery call from a test or a diagnostic must not panic for want of a
// logger.
func (n *Navi) logger() *slog.Logger {
	if n.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return n.log
}
