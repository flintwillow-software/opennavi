package navi

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// This file is the REUSABLE half of a presence query (NAVI-752; ADR 0042
// decisions 1-2, ADR 0059 decision 5): ask ONE relay for the assertions in a
// scope and verify each answer against a pinned trust store.
//
// It is separated from the peer link because it has a second caller with no
// peer link at all — the operator hub (hub/discovery.go) queries a relay to
// learn which navis are out there, and it must verify the answers with exactly
// the discipline the link uses. Copying the loop would let the two drift, and
// the discipline is the security property: a relay's answer is a HINT, and the
// key it is verified against comes from the QUERIER's own pins, never from the
// relay (ADR 0042 decision 2 — a relay that could supply both the key and the
// assertion would prove nothing).
//
// The wire is the one internal/relay serves, unchanged: a VerbQuery verb, one
// frame carrying the scope, then assertion frames until an EMPTY frame ends
// the answer. The relay never re-signs, never edits, and never verifies; it
// forwards what a navi pushed (ADR 0024 decision 5).

// QueryPresence asks one relay for the presence assertions in a scope and
// returns the ones that VERIFY against resolve.
//
// resolve is the querier's own pinned trust store: an assertion naming a
// principal it does not carry — or carrying a signature that principal's pinned
// key does not make — is dropped, never accepted on the relay's say-so. A nil
// resolve is refused rather than treated as "trust everything": there is no
// mode in which a relay's answer is believed.
//
// The returned error reports that the CALL could not be made (a bad relay
// address, a refused stream, a truncated answer). An assertion that fails
// verification is NOT an error: it is logged and skipped, because one bad
// answer from an untrusted relay is expected traffic and must not poison the
// good answers beside it (ADR 0042 decision 9 — the relay may withhold or lie).
// A caller may therefore use the assertions AND the error together when a
// stream died mid-answer.
func QueryPresence(
	ctx context.Context,
	h host.Host,
	relayAddr, scope string,
	resolve func(principal.Ref) (*Principal, error),
	now time.Time,
	log *slog.Logger,
) ([]*PresenceAssertion, error) {
	if h == nil {
		return nil, fmt.Errorf("presence: no peer host to query on")
	}
	if resolve == nil {
		return nil, fmt.Errorf("presence: a pinned trust resolver is required (a relay's answer is a hint, never trusted)")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(relayAddr))
	if err != nil {
		return nil, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
	}
	if err := h.Connect(ctx, *ai); err != nil {
		return nil, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
	}
	s, err := h.NewStream(ctx, ai.ID, relay.ProtocolPresence)
	if err != nil {
		return nil, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
	}
	defer s.Close()

	if _, err := s.Write([]byte{relay.VerbQuery}); err != nil {
		return nil, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
	}
	if err := writeFrame(s, []byte(scope)); err != nil {
		return nil, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
	}
	var out []*PresenceAssertion
	for {
		blob, err := readFrame(s)
		if err != nil {
			// Partial answers are returned WITH the error: what verified still
			// verified, and the caller decides what a truncated answer is worth.
			return out, fmt.Errorf("presence: relay %s: %w", relayAddr, err)
		}
		if len(blob) == 0 {
			return out, nil // end marker
		}
		a, err := VerifyPresenceAssertion(blob, now, resolve)
		if err != nil {
			log.Warn("presence: assertion refused", "relay", relayAddr, "err", err)
			continue
		}
		out = append(out, a)
	}
}
