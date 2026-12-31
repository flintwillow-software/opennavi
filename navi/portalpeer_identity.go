package navi

import (
	"context"
	"fmt"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/portal/p2p"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the NAVI side of the p2p portal binding's identity seam
// (ADR 0072 decisions 9-10, ADR 0073): who a portal stream is from, and which
// peers the navi will let forward one. The transport binding (portal/p2p)
// owns the stream; the navi owns the decision, because the decision is a
// statement about the navi's own trust sources and its own declared peers.
//
// Two gates, and neither substitutes for the other (ADR 0042 decision 5):
//
//   - The FINE gate verifies the requester's principal EXACTLY as the HTTP
//     gateway does (ADR 0021). It is the SAME portal.Authenticator and the
//     SAME attachment authorization — the verifier calls gateway.Core.Attach,
//     which is the one place a connection's identity is decided — so a p2p
//     client can do nothing an HTTP or in-process caller could not, and the
//     two bindings cannot drift. On a DIRECT dial the transport identity is
//     additionally available (libp2p's own Noise handshake authenticated it),
//     so the navi requires the credential's principal's PeerID to EQUAL the
//     peer it is talking to (ADR 0031 decision 2). HTTP has no such
//     cross-check; this is the strictly-stronger half.
//
//   - The COARSE gate refuses an inbound stream whose remote peer is a relay
//     the navi has not declared, BEFORE the credential is read (ADR 0072
//     decision 10). On a RELAYED dial the transport identity the navi sees is
//     the RELAY, not the client, so without this gate any relay could become a
//     transparent conduit to the navi's portal. The relays the navi DECLARES
//     (WithPeerRelays) are the relays it allows: being listed BY a relay is a
//     hint, never permission (ADR 0042 decision 9).

// portalPeerVerifier builds the fine gate: the HTTP gateway's own credential
// path, plus the PeerID cross-check a direct dial makes possible.
func portalPeerVerifier(core *gateway.Core, trust *TrustSources) p2p.Verifier {
	return func(ctx context.Context, cred portal.Credential, rc p2p.RequestContext) (portal.Actor, error) {
		// The PeerID cross-check (ADR 0072 decision 9) runs FIRST, on the
		// principal the credential NAMES, and applies to a DIRECT dial where
		// the transport identity IS the client. Running it before the
		// credential is verified means a mismatch is refused without a false
		// "authenticated" entry in the trust ledger, and it weakens nothing:
		// the signature must still verify against the pinned key for that
		// principal below. On a relayed dial RemotePeer is the relay, so there
		// is nothing to compare against the credential; the coarse gate has
		// already decided the relay is allowed.
		if !rc.Relayed {
			if err := bindPrincipalToPeer(trust, cred.Principal, rc.RemotePeer); err != nil {
				return portal.Actor{}, err
			}
		}
		// The SAME credential path and the SAME attachment authorization as
		// HTTP (ADR 0022 decision 8): a p2p client can do nothing an HTTP or
		// in-process caller could not, and the labels are the binding's own.
		return core.Attach(ctx, cred, p2p.DefaultTransport, p2p.DefaultChannel, rc.RemoteMultiaddr, time.Now().UTC())
	}
}

// bindPrincipalToPeer requires the named principal's Ed25519 PeerID to equal
// the peer the stream arrived from (ADR 0031 decision 2: a peer's PeerID is a
// fact about its principal key). It is asked about the principal the credential
// NAMES, before the credential is verified. A principal with no Ed25519 key has
// no PeerID to bind — a bearer/OIDC principal is proven by its token, exactly
// as it is over HTTP — so the check does not apply and the credential itself
// stands. An unknown principal is left to the authenticator, which refuses it
// with the reason an operator expects (an unknown principal, not a PeerID
// mismatch).
func bindPrincipalToPeer(trust *TrustSources, who principal.Ref, remote peer.ID) error {
	if trust == nil || who.IsZero() {
		return nil
	}
	p, err := trust.Resolve(who)
	if err != nil {
		return nil
	}
	pub := keyOf(p)
	if len(pub) == 0 {
		// No Ed25519 key: nothing to bind. The credential is the proof, as on
		// HTTP.
		return nil
	}
	derived, err := peerIDFromKey(pub)
	if err != nil {
		return fmt.Errorf("%w: p2p portal: %s: %w", portal.ErrUnauthenticated, who, err)
	}
	if derived != remote {
		return fmt.Errorf("%w: p2p portal: %s presented a credential for PeerID %s but connected as %s",
			portal.ErrUnauthenticated, who, derived, remote)
	}
	return nil
}

// portalPeerAcceptor builds the coarse gate: a relayed stream is refused
// unless the relay it arrived through is one the navi declared. A DIRECT
// stream passes (its peer is the client, decided by the fine gate). A nil or
// empty relay set means no relay is allowed, which is the fail-closed default:
// a navi that declares no relay lets no relay forward to it.
func portalPeerAcceptor(relays []string) p2p.Acceptor {
	allowed := declaredRelayPeers(relays)
	return func(rc p2p.RequestContext) error {
		if !rc.Relayed {
			return nil
		}
		if len(allowed) == 0 {
			return fmt.Errorf("%w: p2p portal: a relayed stream arrived but this navi declares no relay", portal.ErrUnauthorized)
		}
		if _, ok := allowed[rc.RemotePeer]; !ok {
			return fmt.Errorf("%w: p2p portal: relay %s is not a relay this navi declared", portal.ErrUnauthorized, rc.RemotePeer)
		}
		return nil
	}
}

// declaredRelayPeers parses the PeerIDs out of a navi's declared relay
// multiaddresses (WithPeerRelays). A relay address names its PeerID
// (/p2p/<id>), which is the fact the transport gate compares against. A
// malformed address is skipped rather than failing assembly: the peer link
// reports it when it dials, and a bad address must not silently WIDEN the
// gate.
func declaredRelayPeers(relays []string) map[peer.ID]struct{} {
	out := make(map[peer.ID]struct{}, len(relays))
	for _, addr := range relays {
		ma, err := multiaddr.NewMultiaddr(addr)
		if err != nil {
			continue
		}
		ai, err := peer.AddrInfoFromP2pAddr(ma)
		if err != nil {
			continue
		}
		out[ai.ID] = struct{}{}
	}
	return out
}

// portalPeerRelaysFor returns the relays the navi declared, for the coarse
// gate. It is the peer link's own declaration (WithPeerRelays): one
// declaration, one answer to "which relays may forward to this navi".
func (n *Navi) portalPeerRelaysFor() []string {
	return append([]string(nil), n.peerRelays...)
}
