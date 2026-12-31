package navi

import (
	"context"
	"encoding/binary"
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
// The wire is the one internal/relay serves: a VerbQuery verb, one frame
// carrying the scope, then assertion frames until an EMPTY frame ends the
// answer. The relay never re-signs, never edits, and never verifies; it
// forwards what a navi pushed (ADR 0024 decision 5).
//
// A frame is either a BARE assertion blob or a TAGGED one (ADR 0075 D4) — a
// frame beginning with the relay's AnswerTag carries the ORIGIN label the
// record is filed under and the forwarding relay that pushed it, then the blob
// byte-for-byte. The tag is 0x00 and an assertion is JSON beginning with '{',
// so the two shapes cannot be confused. The provenance is CARRIED, never
// believed: the blob is verified against the publisher's own pinned key exactly
// as a direct answer is, and the tag can therefore only ever mislabel a row,
// never forge a peer (ADR 0042 decision 9 — a relay may withhold or lie, so
// being listed is a hint and never permission).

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
	answers, err := QueryPresenceWithProvenance(ctx, h, relayAddr, scope, resolve, now, log)
	if err != nil {
		return nil, err
	}
	out := make([]*PresenceAssertion, 0, len(answers))
	for _, a := range answers {
		out = append(out, a.Assertion)
	}
	return out, nil
}

// PresenceAnswer is one VERIFIED assertion plus the PROVENANCE the answering
// relay attached to it (ADR 0075 D4): the origin label the relay filed the
// record under, and the forwarding relay that pushed it, empty when the
// answering relay holds the publisher's own assertion directly.
//
// Neither field is an authority — both are labels the RELAY supplied, and the
// assertion beside them was verified against the querier's own pins. Origin is
// carried so a caller can show WHICH relay's tier a listing came from; it is
// never used to accept or refuse the assertion (a relay that mislabelled a blob
// could only make a row's provenance wrong, never make an unpinned navi
// verified).
type PresenceAnswer struct {
	// Assertion is the verified assertion.
	Assertion *PresenceAssertion
	// Origin is the origin PeerID label the answering relay filed the record
	// under, empty when the answer was untagged.
	Origin string
	// Forwarded is the PeerID of the relay that pushed the record to the
	// answering relay, empty for a direct answer.
	Forwarded string
}

// QueryPresenceWithProvenance is QueryPresence carrying the relay's provenance
// labels beside each verified assertion (ADR 0075 D4). QueryPresence is the
// shape every existing caller wants; this is the one a caller that wants to
// show a multi-tier listing's origin wants.
func QueryPresenceWithProvenance(
	ctx context.Context,
	h host.Host,
	relayAddr, scope string,
	resolve func(principal.Ref) (*Principal, error),
	now time.Time,
	log *slog.Logger,
) ([]PresenceAnswer, error) {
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
	var out []PresenceAnswer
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
		origin, forwarded := "", ""
		if blob[0] == relay.AnswerTag {
			origin, forwarded, blob, err = splitTaggedAnswer(blob)
			if err != nil {
				// A malformed tagged frame is dropped, not fatal: one bad
				// answer from an untrusted relay must not poison the good ones
				// beside it (ADR 0042 decision 9).
				log.Warn("presence: tagged answer refused", "relay", relayAddr, "err", err)
				continue
			}
		}
		a, err := VerifyPresenceAssertion(blob, now, resolve)
		if err != nil {
			log.Warn("presence: assertion refused", "relay", relayAddr, "err", err)
			continue
		}
		// The SCOPE the query named must be among the publisher's SIGNED
		// scopes (ADR 0075 D8). The relay's scope label sits in the clear,
		// outside the signature, so a lying pusher can relabel a navi into a
		// scope it never published; the verified assertion carries the navi's
		// own `Scopes`, so the querier can refuse that for one comparison —
		// the check VerifyPresenceAssertion's own comment claims.
		if scope != "" && scope != "*" && !assertionAnswers(a, scope) {
			log.Warn("presence: assertion refused", "relay", relayAddr, "ref", a.Ref,
				"scope", scope, "err", "the requested scope is not among the assertion's signed scopes")
			continue
		}
		out = append(out, PresenceAnswer{Assertion: a, Origin: origin, Forwarded: forwarded})
	}
}

// assertionAnswers reports whether the requested scope is among the verified
// assertion's SIGNED scopes (ADR 0075 D8). A `*`/empty query asks for
// everything the querier may see and names no scope to check.
func assertionAnswers(a *PresenceAssertion, scope string) bool {
	for _, s := range a.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// splitTaggedAnswer decodes a tagged answer frame (ADR 0075 D4):
//
//	0x00 <u16 originLen><origin> <u16 fwdLen><forwarder> <blob>
//
// It returns the origin and forwarder labels and the blob, which is passed to
// verification UNTOUCHED — the tag is a label, and nothing about it is trusted
// enough to edit the bytes the publisher signed.
func splitTaggedAnswer(frame []byte) (origin, forwarded string, blob []byte, err error) {
	if len(frame) < 1 {
		return "", "", nil, fmt.Errorf("empty frame")
	}
	rest := frame[1:]
	origin, rest, err = takeLabel(rest)
	if err != nil {
		return "", "", nil, fmt.Errorf("origin: %w", err)
	}
	forwarded, rest, err = takeLabel(rest)
	if err != nil {
		return "", "", nil, fmt.Errorf("forwarder: %w", err)
	}
	if len(rest) == 0 {
		return "", "", nil, fmt.Errorf("no assertion after the tag")
	}
	return origin, forwarded, rest, nil
}

// takeLabel reads one u16-length-prefixed label off the front of b.
func takeLabel(b []byte) (string, []byte, error) {
	if len(b) < 2 {
		return "", nil, fmt.Errorf("short label")
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	if 2+n > len(b) {
		return "", nil, fmt.Errorf("label runs past the frame")
	}
	return string(b[2 : 2+n]), b[2+n:], nil
}
