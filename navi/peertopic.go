package navi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/crypto/nacl/secretbox"
)

// This file is GROUP ADDRESSING AT THE PUBSUB LAYER (NAVI-761; ADR 0070,
// amending ADR 0059 decision 6 and ADR 0031 decisions 6-7): the topic channel,
// where one message reaches a declared GROUP instead of one peer.
//
// The pairwise path (peermsg.go, peerlink.go) is unchanged and remains the
// GUARANTEED path: per-recipient acks, a durable outbox, per-sender ordering.
// The topic channel is the honest BEST-EFFORT sibling: floodsub, no ack, no
// outbox, no ordering, and a peer that is offline misses the message entirely
// (ADR 0031 decision 8 already says pubsub is best-effort). Two delivery
// classes on one group, chosen by the caller, is the design — not two
// subsystems, and never a silent demotion of work delivery to best-effort.
//
// Four decisions compose here, and each reuses machinery that already exists:
//
//   - The BUS is libp2p floodsub over the navi's ONE host (peerhost.go's
//     documented seam), built with message signing and STRICT signature
//     verification. ADR 0031 decision 6 chose floodsub first and explicitly
//     not gossipsub; the choice stays behind `topicTransport` so swapping the
//     router is one function and a new ADR.
//   - StrictSign binds each message to the sender's PeerID — which IS its
//     Ed25519 principal key (ADR 0031 decision 2) — so msg.GetFrom() is a
//     VERIFIED identity, never a claim. It gives authenticity, not
//     confidentiality and not the ACL: a group member can read every message
//     (it holds the group key) but cannot forge another's identity.
//   - The ACLs are the EXISTING permission engine (ADR 0031 decisions 5 and
//     7), reused verbatim: a topic is a NAME UNDER A DECLARED SCOPE, so
//     `pub:team/alpha` already covers `team/alpha/notices` and no new verb,
//     target kind or declaration is invented. Enforcement happens at both
//     points, each by the party that can enforce it (ADR 0042 decision 5):
//     the PUBLISHER consults its own compiled ceiling before a byte leaves,
//     and the RECEIVER re-checks `sub:<topic>` for the SENDER's principal
//     against its own policy before accepting — a peer's grants are not
//     visible to other navis, so the receiver's own decision is the
//     fail-closed direction.
//   - The SEAL is end-to-end for the group (ADR 0042 decision 4): the signed
//     envelope is encrypted with nacl/secretbox under the group key instead
//     of nacl/box to one recipient. The two paths do NOT nest — a group
//     message is never pairwise-sealed (that would be the fan-out) and a
//     pairwise message is never published to a topic. What they share is
//     exactly two things: SignPeerEnvelope's canonical encoding, and the
//     PeerID <-> pinned-key binding. So pairwise confidentiality is untouched,
//     and group confidentiality is a NEW property: it equals "everyone holding
//     the group key", which is the membership the operator declared.
//
// Group keys are DECLARED, never carried (workspace_workflow: credentials are
// references to the environment, never values in a file). A key is referenced
// by NAME — the reference IS the key id that rides the wire in the clear — and
// resolved from the environment at Start. Distribution is out of band, the
// same way principal keys are pinned (ADR 0042 decision 3: pinned trust store,
// TOFU or operator provisioning, and explicitly NO certificate authority);
// in-band distribution would need exactly the authority the design excludes.
// A group topic with no declared key is REFUSED at Validate — a declaration
// error, never a silently-plaintext channel. That is the one place ADR 0031
// decision 7's "optional confidentiality layer" is narrowed, and ADR 0070
// records it: decision 4 of ADR 0042 (later, and the decision NAVI-761 cites)
// rejects shipping an unencrypted group channel, and the two are reconciled by
// making the key mandatory for a group topic.

// topicPolicyGate is the ACL seam the topic channel consults, satisfied by *Navi (the navi
// owns the compiled policy; the channel carries no second engine). Kept as an interface so a
// test can drive the channel without a compiled policy.
type topicPolicyGate interface {
	topicPubGate(topic string) error
	topicSubGate(from principal.Ref, topic string) error
	// peerSendGate is the point-to-point half of the same ACL: a navi
	// consults it before a message leaves for a peer (U4, ADR 0060
	// decision 2). It rides this seam so the link carries no second
	// engine, exactly as the topic gates do.
	peerSendGate(to principal.Ref) error
}

// topicSubBuffer bounds a subscription's delivery buffer. A slow reader drops
// its own messages — which is what best-effort means — rather than stalling
// the bus.
const topicSubBuffer = 64

// peerKindGroup classifies an envelope addressed to a GROUP: its `To` names
// the TOPIC (the group address the ACL names), not a navi. A group message
// carries no single recipient, so `To` carries the group's name and is signed
// with the rest — a message replayed onto another topic fails the check.
const peerKindGroup peerEnvelopeKind = "group"

// groupEnvelope is the wire form a topic message carries: the signed envelope
// encrypted under a group key with nacl/secretbox. The topic and the key id
// ride in the CLEAR (routing metadata, like the relay's envelope id) — the
// group key itself never does. The key id is what makes rotation possible: the
// receiver looks it up in its own keyring and refuses an unknown one, so a
// rotated key and its predecessor overlap without a flag day.
type groupEnvelope struct {
	Version int    `json:"v"`
	Topic   string `json:"topic"`
	KeyID   string `json:"key_id"`
	Nonce   []byte `json:"nonce"`
	Box     []byte `json:"box"`
}

// topicKeyRef is a DECLARED group key: the topic it belongs to and the
// environment variable whose value is the key material. The reference is the
// key ID on the wire; the value is the secret and is never written anywhere.
type topicKeyRef struct {
	topic string
	ref   string
}

// topicKeyring is the declared group keys, RESOLVED: topic -> key id -> key.
// It is a keyring rather than a single key per topic so rotation is a
// declaration (declare a new id; the old one stays until the operator drops
// it) and never a flag day — the same shape the trust store's key-set rotation
// already has.
type topicKeyring map[string]map[string]*[32]byte

// key looks up the key for a topic and key id. An unknown id is a refusal, not
// a fallback to "whatever key we have": that is what makes a rotated key's
// overlap honest and a stale one's replay impossible.
func (k topicKeyring) key(topic, keyID string) (*[32]byte, bool) {
	byID, ok := k[topic]
	if !ok {
		return nil, false
	}
	key, ok := byID[keyID]
	return key, ok
}

// resolveTopicKeys resolves every declared group key from the environment. A
// declared key whose environment variable is unset, empty, or not 32 base64
// bytes of key material is a START failure, not a warning: a topic that cannot
// be sealed must not become a plaintext channel by omission.
func resolveTopicKeys(refs []topicKeyRef) (topicKeyring, error) {
	ring := make(topicKeyring, len(refs))
	for _, r := range refs {
		raw := strings.TrimSpace(os.Getenv(r.ref))
		if raw == "" {
			return nil, fmt.Errorf("navi: group key %q for topic %q is not set in the environment (a group key is a reference, never a value)", r.ref, r.topic)
		}
		key, err := decodeGroupKey(raw)
		if err != nil {
			return nil, fmt.Errorf("navi: group key %q for topic %q: %w", r.ref, r.topic, err)
		}
		if ring[r.topic] == nil {
			ring[r.topic] = map[string]*[32]byte{}
		}
		if _, dup := ring[r.topic][r.ref]; dup {
			continue
		}
		ring[r.topic][r.ref] = key
	}
	return ring, nil
}

// decodeGroupKey decodes a group key's environment value: 32 bytes, base64
// (standard encoding). One format, stated, so an operator knows what to put in
// the variable and a wrong length fails loudly rather than becoming a short
// key.
func decodeGroupKey(raw string) (*[32]byte, error) {
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("not valid base64: %w", err)
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("is %d bytes, want 32", len(b))
	}
	var key [32]byte
	copy(key[:], b)
	return &key, nil
}

// ── the seal (ADR 0042 decision 4, for a group) ─────────────────────────

// sealGroupMessage seals a signed envelope under a group key. The signature is
// REUSED unchanged (SignPeerEnvelope binds the sender's Ed25519 identity and
// its X25519 agreement key); only the seal differs — secretbox under a shared
// key instead of box to one recipient.
func sealGroupMessage(topic, keyID string, signed *signedPeerEnvelope, key *[32]byte) ([]byte, error) {
	if signed == nil || key == nil {
		return nil, fmt.Errorf("group envelope: sealing needs a signed envelope and a group key")
	}
	plaintext, err := json.Marshal(signed)
	if err != nil {
		return nil, fmt.Errorf("group envelope: encode signed form: %w", err)
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("group envelope: nonce: %w", err)
	}
	box := secretbox.Seal(nil, plaintext, &nonce, key)
	out, err := json.Marshal(groupEnvelope{
		Version: PeerEnvelopeVersion,
		Topic:   topic,
		KeyID:   keyID,
		Nonce:   nonce[:],
		Box:     box,
	})
	if err != nil {
		return nil, fmt.Errorf("group envelope: encode sealed form: %w", err)
	}
	return out, nil
}

// openGroupMessage opens and verifies a topic message, in order: the wire
// version is spoken; the key id is one this navi holds FOR THAT TOPIC (an
// unknown id is refused, never guessed at); the box opens under that key (only
// a key holder can read it, and a tampered box fails); the signature verifies
// against the sender's PINNED key (never a key the message carried, ADR 0042
// decision 2); the envelope is a group envelope for the topic it arrived on;
// and the timestamp window holds. It returns the verified envelope, the
// sender's agreement key (learned, so a pairwise reply can be sealed to it),
// and the topic.
func openGroupMessage(data []byte, ring topicKeyring, now time.Time, verify PeerVerifyFunc) (*Envelope, []byte, string, error) {
	if verify == nil {
		return nil, nil, "", fmt.Errorf("group envelope: opening needs a trust check (a key that arrives in the message proves nothing)")
	}
	var wire groupEnvelope
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, nil, "", fmt.Errorf("group envelope: decode sealed form: %w", err)
	}
	if wire.Version != PeerEnvelopeVersion {
		return nil, nil, "", fmt.Errorf("group envelope: version %d is not spoken (want %d)", wire.Version, PeerEnvelopeVersion)
	}
	key, ok := ring.key(wire.Topic, wire.KeyID)
	if !ok {
		return nil, nil, "", fmt.Errorf("group envelope: topic %q: unknown key id %q (a rotated key overlaps only where both ids are declared)", wire.Topic, wire.KeyID)
	}
	if len(wire.Nonce) != 24 {
		return nil, nil, "", fmt.Errorf("group envelope: sealed form is malformed")
	}
	plaintext, ok := secretbox.Open(nil, wire.Box, (*[24]byte)(wire.Nonce), key)
	if !ok {
		return nil, nil, "", fmt.Errorf("group envelope: open failed (not a key holder, or tampered)")
	}
	var s signedPeerEnvelope
	if err := json.Unmarshal(plaintext, &s); err != nil {
		return nil, nil, "", fmt.Errorf("group envelope: decode signed form: %w", err)
	}
	from, err := principal.Parse(s.Envelope.From)
	if err != nil {
		return nil, nil, "", fmt.Errorf("group envelope: sender reference: %w", err)
	}
	payload, err := signingPayload(&s.Envelope, s.FromKey, s.XKey)
	if err != nil {
		return nil, nil, "", fmt.Errorf("group envelope: encode: %w", err)
	}
	if err := verify(from, payload, s.Sig); err != nil {
		return nil, nil, "", fmt.Errorf("group envelope: sender %s: %w", from, err)
	}
	if s.Envelope.Kind != peerKindGroup {
		return nil, nil, "", fmt.Errorf("group envelope: kind %q is not a group message", s.Envelope.Kind)
	}
	// The signed To names the topic: a message lifted onto another topic does
	// not verify against the topic it arrived on.
	if s.Envelope.To != wire.Topic {
		return nil, nil, "", fmt.Errorf("group envelope: signed topic %q does not match the topic it arrived on (%q)", s.Envelope.To, wire.Topic)
	}
	env := s.Envelope
	if env.ID == "" {
		return nil, nil, "", fmt.Errorf("group envelope: message has no id")
	}
	if !now.IsZero() {
		if env.SentAt.After(now.Add(ClockSkew)) {
			return nil, nil, "", fmt.Errorf("group envelope: timestamp %s is more than %s in the future", env.SentAt, ClockSkew)
		}
		if !env.ExpiresAt.IsZero() && env.ExpiresAt.Before(now) {
			return nil, nil, "", fmt.Errorf("group envelope: expired %s", env.ExpiresAt)
		}
	}
	return &env, append([]byte(nil), s.XKey...), wire.Topic, nil
}

// ── the bus seam (design (f)) ───────────────────────────────────────────

// topicSubscription is one topic's message stream.
type topicSubscription interface {
	Next(ctx context.Context) (*pubsub.Message, error)
	Cancel()
}

// topicTransport is the pubsub router behind an unexported seam: floodsub
// today (ADR 0031 decision 6 — gossipsub is for large, geodistributed networks
// and explicitly not recommended for small ones, and ADR 0031 decision 5 keeps
// the broadcast domain small by tiers). Swapping to gossipsub, or to a
// tier-bridging relay role, is a new value for newTopicTransport and a new
// ADR — not a rewrite of the channel.
type topicTransport interface {
	Publish(ctx context.Context, topic string, data []byte) error
	Subscribe(topic string, buf int) (topicSubscription, error)
	Peers(topic string) []peer.ID
	Close() error
}

// newTopicTransport builds the bus a peer link speaks on. It is a variable so
// a test can substitute a transport without a network, and so the router
// choice is one line.
var newTopicTransport = newFloodSubTransport

// floodSubTransport is the floodsub router: libp2p's floodsub with message
// signing and STRICT signature verification, so every delivered message names
// a verified sender PeerID.
type floodSubTransport struct {
	ps     *pubsub.PubSub
	cancel context.CancelFunc
}

// newFloodSubTransport builds the floodsub bus on the navi's own host.
func newFloodSubTransport(ctx context.Context, h host.Host) (topicTransport, error) {
	if h == nil {
		return nil, fmt.Errorf("peer topic: no libp2p host to speak the topic channel on")
	}
	busCtx, cancel := context.WithCancel(ctx)
	ps, err := pubsub.NewFloodSub(busCtx, h,
		pubsub.WithMessageSigning(true),
		pubsub.WithStrictSignatureVerification(true),
	)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("peer topic: floodsub: %w", err)
	}
	return &floodSubTransport{ps: ps, cancel: cancel}, nil
}

func (t *floodSubTransport) Publish(ctx context.Context, topic string, data []byte) error {
	return t.ps.Publish(topic, data)
}

func (t *floodSubTransport) Subscribe(topic string, buf int) (topicSubscription, error) {
	return t.ps.Subscribe(topic, pubsub.WithBufferSize(buf))
}

func (t *floodSubTransport) Peers(topic string) []peer.ID { return t.ps.ListPeers(topic) }

func (t *floodSubTransport) Close() error {
	// pubsub has no Close: it stops when the context it was built with is
	// cancelled, which is the run context Stop cancels.
	if t.cancel != nil {
		t.cancel()
	}
	return nil
}

// ── declarations ────────────────────────────────────────────────────────

// WithTopics declares the group topics THIS navi joins (NAVI-761, ADR 0070):
// the pubsub topics it subscribes to and may publish on. A topic is a NAME
// UNDER A DECLARED SCOPE — `team/alpha/notices` under `team/alpha` — so the
// existing `pub:`/`sub:` vocabulary covers it with no new declaration kind,
// and the topic list exists purely so the navi knows which topics to JOIN,
// which is a runtime need rather than a capability namespace.
//
// A declared topic must fall under a scope the navi already publishes to
// (WithPeerScopes): a topic outside every declared scope stays outside the
// derived ceiling, which is what keeps discoverability a capability rather
// than an ambient property (ADR 0042 open question 5).
func WithTopics(topics ...string) Option {
	return func(n *Navi) { n.peerTopics = append(n.peerTopics, cleanList(topics)...) }
}

// WithGroupKey declares the group key for a topic (NAVI-761, ADR 0070). keyRef
// is the NAME of an environment variable whose value is the key material (32
// bytes, base64) — a reference, never a value, exactly as every credential in
// this workspace is. The reference IS the key id that rides the wire in the
// clear beside the box.
//
// Declaring a SECOND key for the same topic is ROTATION, not a conflict: the
// first declared is the current key for publishing, and the older ids stay in
// the keyring so a message sealed under the previous key still opens during
// the overlap window. Distribution is out of band (ADR 0042 decision 3); there
// is no key authority, by construction.
func WithGroupKey(topic, keyRef string) Option {
	return func(n *Navi) {
		n.peerKeys = append(n.peerKeys, topicKeyRef{
			topic: strings.TrimSpace(topic),
			ref:   strings.TrimSpace(keyRef),
		})
	}
}

// validateTopics checks the topic declarations (NAVI-761, ADR 0070). Every
// declared topic must be a well-formed scope name under a scope this navi
// declares, must have at least one group key, and every declared group key
// must name a declared topic. It is fail-closed in both directions: a topic
// with no key would be a plaintext group channel, and a key for an undeclared
// topic is a typo that would silently never be used.
func (n *Navi) validateTopics() error {
	if len(n.peerTopics) == 0 && len(n.peerKeys) == 0 {
		return nil
	}
	declared := make(map[string]struct{}, len(n.peerTopics))
	for _, topic := range n.peerTopics {
		if err := ValidateScope(topic); err != nil {
			return fmt.Errorf("%w: topic %q: %w", ErrInvalid, topic, err)
		}
		covered := false
		for _, scope := range n.peerScopeList {
			if ScopeMatches(scope, topic) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("%w: topic %q falls under no declared scope (WithPeerScopes): a topic outside every declared scope is outside the ceiling (ADR 0042 decision 6)", ErrInvalid, topic)
		}
		declared[topic] = struct{}{}
	}
	keyed := make(map[string]int, len(n.peerKeys))
	for _, k := range n.peerKeys {
		if k.topic == "" || k.ref == "" {
			return fmt.Errorf("%w: a group key names an empty topic or reference (WithGroupKey)", ErrInvalid)
		}
		if _, ok := declared[k.topic]; !ok {
			return fmt.Errorf("%w: a group key names topic %q, which WithTopics does not declare", ErrInvalid, k.topic)
		}
		keyed[k.topic]++
	}
	for _, topic := range n.peerTopics {
		if keyed[topic] == 0 {
			return fmt.Errorf("%w: topic %q declares no group key (WithGroupKey): an unencrypted group channel is refused (ADR 0042 decision 4, ADR 0070)", ErrInvalid, topic)
		}
	}
	return nil
}

// topicKeyRefsFor returns the declared key refs for one topic, in declaration
// order (the first is the current key for publishing).
func (n *Navi) topicKeyRefsFor(topic string) []topicKeyRef {
	var out []topicKeyRef
	for _, k := range n.peerKeys {
		if k.topic == topic {
			out = append(out, k)
		}
	}
	return out
}

// TopicCapabilities returns the pub:/sub: capabilities a navi's declared
// topics contribute to its derived ceiling (ADR 0021 decision 11, ADR 0031
// decision 7). A topic the navi declares to JOIN is a topic it may publish on
// and subscribe to; a topic it does not declare contributes nothing, so the
// referential rule holds by construction exactly as it does for a peer's
// scopes.
func TopicCapabilities(topics []string) []Capability {
	out := make([]Capability, 0, len(topics)*2)
	for _, t := range topics {
		out = append(out, Pub(t), Sub(t))
	}
	return out
}

// ── the navi's policy seam for the topic channel ────────────────────────

// topicPubGate is the PUBLISHER's half of the ACL (ADR 0042 decision 5): the
// navi's own compiled ceiling is consulted for pub:<topic> before a byte
// leaves, with the same default-deny and intersect-the-ceiling rules every
// other capability obeys (ADR 0021 decision 11). Outside the ceiling = the
// message never leaves.
func (n *Navi) topicPubGate(topic string) error {
	if n.policy == nil {
		return fmt.Errorf("%w: the navi has no compiled policy", ErrInvalid)
	}
	cap := Pub(topic)
	ctx := RequestContext{
		Now:       time.Now(),
		Transport: "libp2p",
		Channel:   "topic",
	}
	// The publisher is the navi acting as ITSELF, so it decides through the
	// EGRESS seam: a runtime document must be able to refuse the navi's own
	// publishing (NAVI-952), and with no document declared the compiled
	// ceiling alone bounds it, so a topic outside the declared scopes
	// cannot be published on (NAVI-761, ADR 0070).
	self, err := NewPrincipal(n.serviceRef())
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalid, cap, err)
	}
	if d := n.decide(self, cap, ctx, nil); !d.Allowed {
		return fmt.Errorf("%w: %s: %s", ErrInvalid, cap, d.Reason)
	}
	return nil
}

// topicSubGate is the RECEIVER's half of the ACL (ADR 0042 decision 5): before
// accepting an inbound topic message, the navi re-checks sub:<topic> FOR THE
// SENDER'S PRINCIPAL against its OWN policy. A peer's grants are not visible
// to other navis — there is no policy engine at the relay (ADR 0059 open
// question 1) — so the receiver's own decision is the fail-closed direction: a
// sender this navi has not granted sub: cannot deliver to that topic even if
// it published.
func (n *Navi) topicSubGate(from principal.Ref, topic string) error {
	if n.policy == nil {
		return fmt.Errorf("%w: the navi has no compiled policy", ErrInvalid)
	}
	who, err := n.principalFor(from)
	if err != nil {
		return err
	}
	cap := Sub(topic)
	ctx := RequestContext{
		Principal: who,
		Now:       time.Now(),
		Transport: "libp2p",
		Channel:   "topic",
	}
	// The sender is a distinct principal, so it decides through the one
	// seam: the document when one is declared, the compiled roles and
	// groups otherwise.
	d := n.decide(who, cap, ctx, nil)
	if !d.Allowed {
		return fmt.Errorf("%w: %s: %s", ErrInvalid, cap, d.Reason)
	}
	return nil
}

// peerSendGate is the point-to-point ACL (U4, ADR 0060 decision 2): before a
// message leaves for a peer, the navi consults send:<peer>. The sender is the
// navi acting as ITSELF — a navi-to-navi message is the navi's own egress,
// not a principal's request — so it decides through the EGRESS seam: with a
// document declared the document's statements decide send:<peer>, and with
// none the compiled ceiling alone does. A peer outside the declared roster
// never reaches here (the link refuses it first); this is the permission gate
// on top of reachability.
func (n *Navi) peerSendGate(to principal.Ref) error {
	if n.policy == nil {
		return fmt.Errorf("%w: the navi has no compiled policy", ErrInvalid)
	}
	cap := Send(to.String())
	ctx := RequestContext{
		Now:       time.Now(),
		Transport: "libp2p",
		Channel:   "peer",
	}
	self, err := NewPrincipal(n.serviceRef())
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalid, cap, err)
	}
	if d := n.decideEgress(self, cap, ctx); !d.Allowed {
		return fmt.Errorf("%w: %s: %s", ErrInvalid, cap, d.Reason)
	}
	return nil
}

// ── the link's topic channel (NAVI-761, ADR 0070) ───────────────────────

// peerTopic is the peer link's topic channel: the bus, the resolved keyring,
// and the topics it has joined. It is built in peerLink.Start and torn down in
// Stop. Nothing here is exported — the channel is reached through the navi, and
// the egress tool (navi_broadcast) is a later stage's seam.
type peerTopic struct {
	bus     topicTransport
	keys    topicKeyring
	refs    []topicKeyRef // declaration order, per topic (first = current)
	topics  []string      // joined topics, declaration order
	subs    map[string]topicSubscription
	onMsg   func(*pubsub.Message)
	onErr   func(string, error)
	cancel  context.CancelFunc
	closeMu sync.Mutex
	closed  bool
}

// startTopicChannel builds the bus, resolves the group keys, joins every
// declared topic, and starts one reader goroutine per topic. It is a no-op
// when the navi declares no topics. A key that cannot be resolved is a START
// failure (a topic that cannot be sealed must not become a plaintext channel).
func (l *peerLink) startTopicChannel(ctx context.Context) error {
	if len(l.topics) == 0 {
		return nil
	}
	ring, err := resolveTopicKeys(l.keyRefs)
	if err != nil {
		return err
	}
	bus, err := newTopicTransport(ctx, l.h)
	if err != nil {
		return err
	}
	tc := &peerTopic{
		bus:    bus,
		keys:   ring,
		refs:   l.keyRefs,
		topics: append([]string(nil), l.topics...),
		subs:   map[string]topicSubscription{},
	}
	run, cancel := context.WithCancel(ctx)
	tc.cancel = cancel
	tc.onMsg = l.acceptTopicMessage
	tc.onErr = func(topic string, err error) {
		if l.deps.Log != nil {
			l.deps.Log.Warn("peer-link: topic message refused", "topic", topic, "err", err)
		}
	}
	for _, topic := range tc.topics {
		sub, err := bus.Subscribe(topic, topicSubBuffer)
		if err != nil {
			_ = bus.Close()
			cancel()
			return fmt.Errorf("peer-link: subscribe to topic %q: %w", topic, err)
		}
		tc.subs[topic] = sub
	}
	l.topic = tc
	for _, topic := range tc.topics {
		go tc.readLoop(run, topic, tc.subs[topic])
	}
	return nil
}

// readLoop drains one subscription until the run context is cancelled.
func (tc *peerTopic) readLoop(ctx context.Context, topic string, sub topicSubscription) {
	for {
		msg, err := sub.Next(ctx)
		if err != nil {
			return // context cancelled, or the subscription closed
		}
		if msg == nil {
			continue
		}
		tc.onMsg(msg)
	}
}

// stop tears the bus down: cancel the readers, cancel every subscription, and
// close the router.
func (tc *peerTopic) stop() {
	if tc == nil {
		return
	}
	tc.closeMu.Lock()
	defer tc.closeMu.Unlock()
	if tc.closed {
		return
	}
	tc.closed = true
	if tc.cancel != nil {
		tc.cancel()
	}
	for _, sub := range tc.subs {
		sub.Cancel()
	}
	if tc.bus != nil {
		_ = tc.bus.Close()
	}
}

// currentKeyID returns the topic's CURRENT key id — the first declared for it,
// which is the rotation order: declare the new key first and the older ids stay
// in the keyring for the overlap window.
func (tc *peerTopic) currentKeyID(topic string) (string, *[32]byte, bool) {
	for _, r := range tc.refs {
		if r.topic != topic {
			continue
		}
		if key, ok := tc.keys.key(topic, r.ref); ok {
			return r.ref, key, true
		}
	}
	return "", nil, false
}

// publish seals a signed group envelope under the topic's current key and
// publishes it on the bus. The PUBLISHER's ACL is checked FIRST (topicPubGate,
// on the navi), so a topic outside the ceiling never reaches here.
func (tc *peerTopic) publish(ctx context.Context, topic string, signed *signedPeerEnvelope) error {
	keyID, key, ok := tc.currentKeyID(topic)
	if !ok {
		return fmt.Errorf("peer-link: topic %q has no group key to seal with", topic)
	}
	sealed, err := sealGroupMessage(topic, keyID, signed, key)
	if err != nil {
		return err
	}
	return tc.bus.Publish(ctx, topic, sealed)
}

// buildGroupEnvelope mints and signs a group envelope addressed to a topic:
// Kind group, To the topic, and a fresh id. It reuses NewPeerEnvelope's shape
// through the same signing path (SignPeerEnvelope), so a group message is
// signed exactly as a pairwise one is — only the seal differs.
func (l *peerLink) buildGroupEnvelope(topic, text, re string) (*signedPeerEnvelope, *Envelope, error) {
	env := &Envelope{
		Version: PeerEnvelopeVersion,
		Kind:    peerKindGroup,
		ID:      newPeerEnvelopeID(),
		From:    l.id.Ref().String(),
		To:      topic, // a group address, not a navi
		Re:      re,
		SentAt:  l.now().UTC(),
		Body:    []byte(text),
	}
	env.ExpiresAt = l.now().Add(DefaultEnvelopeTTL)
	signed, err := SignPeerEnvelope(env, l.id)
	if err != nil {
		return nil, nil, err
	}
	return signed, env, nil
}

// acceptTopicMessage is the topic channel's inbound half: it decodes the group
// envelope, verifies the sender's pinned signature, applies the receiver's ACL
// for the SENDER's principal, dedups by id, and turns the message into a
// thought attributed to the sender with Channel "topic" — the SAME path the
// pairwise inbound uses (ADR 0059 decision 3's dedup rule, unchanged).
func (l *peerLink) acceptTopicMessage(msg *pubsub.Message) {
	tc := l.topic
	if tc == nil {
		return
	}
	topic := msg.GetTopic()
	env, senderXKey, _, err := openGroupMessage(msg.GetData(), tc.keys, l.now(), l.verifySender)
	if err != nil {
		tc.onErr(topic, err)
		return
	}
	from, err := principal.Parse(env.From)
	if err != nil {
		tc.onErr(topic, err)
		return
	}
	// floodsub delivers a locally published message back to the publisher's
	// own subscription; a navi does not process its own message.
	if from == l.id.Ref() {
		return
	}
	// The sender must be a DECLARED peer (ADR 0042 decision 5, third layer):
	// only declared peers deliver, exactly as on the pairwise path.
	if l.rosterPeer(from) == nil {
		tc.onErr(topic, fmt.Errorf("%s is not in the declared peer roster", from))
		return
	}
	// The receiver's ACL for the SENDER's principal (ADR 0042 decision 5).
	if err := l.topicSubGate(from, topic); err != nil {
		tc.onErr(topic, err)
		return
	}
	// Learn the sender's agreement key: the verified signature vouched for it,
	// so a pairwise reply can be sealed without a relay round trip.
	l.mu.Lock()
	l.xkeys[env.From] = append([]byte(nil), senderXKey...)
	l.seen[env.From] = l.now()
	if l.seenIDs[env.ID] {
		l.mu.Unlock()
		return // already processed; best-effort redelivery is harmless
	}
	l.seenIDs[env.ID] = true
	l.mu.Unlock()
	l.inboundTopic(env, topic)
}

// inboundTopic turns a verified group message into a thought attributed to the
// sender's principal. It reuses the same deterministic id rule as the pairwise
// path (peer-<from>-<envelope id>) so a redelivery collides on the queue, and
// records the topic in the thought's metadata.
func (l *peerLink) inboundTopic(env *Envelope, topic string) {
	from, err := principal.Parse(env.From)
	if err != nil {
		return // already parsed once; unreachable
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
			Channel:    "topic",
			RemoteAddr: topic,
			At:         now,
		},
		Priority:  connector.DefaultPriority,
		CreatedAt: now,
		UpdatedAt: now,
		Metadata: map[string]string{
			"connector": "peer",
			"envelope":  env.ID,
			"peer":      env.From,
			"topic":     topic,
		},
	}
	if env.Re != "" {
		t.Metadata["re"] = env.Re
	}
	if l.deps.ThoughtSystem != nil {
		if err := l.deps.ThoughtSystem.Enqueue(t); err != nil {
			if l.deps.Log != nil {
				l.deps.Log.Error("peer-link: inbound topic message could not be enqueued",
					"from", env.From, "envelope", env.ID, "topic", topic, "err", err)
			}
		}
	}
}

// topicSubGate is the peer link's receiver-side ACL hook. It delegates to the
// navi's compiled policy (the gate the navi owns), so the channel does not
// carry a second policy engine.
func (l *peerLink) topicSubGate(from principal.Ref, topic string) error {
	if l.policyGate == nil {
		return fmt.Errorf("peer-link: no policy gate wired for the topic channel")
	}
	return l.policyGate.topicSubGate(from, topic)
}

// topicPubGate is the peer link's publisher-side ACL hook.
func (l *peerLink) topicPubGate(topic string) error {
	if l.policyGate == nil {
		return fmt.Errorf("peer-link: no policy gate wired for the topic channel")
	}
	return l.policyGate.topicPubGate(topic)
}

// peerSendGate is the peer link's point-to-point ACL hook (U4, ADR 0060
// decision 2). It delegates to the navi's one decision seam, so the link
// carries no second policy engine and a send is refused before anything is
// built or signed. A link with no gate wired (a bare test link) sends
// nothing: fail closed.
func (l *peerLink) peerSendGate(to principal.Ref) error {
	if l.policyGate == nil {
		return fmt.Errorf("peer-link: no policy gate wired for peer send")
	}
	return l.policyGate.peerSendGate(to)
}

// publishGroup is the link's group egress: it checks the PUBLISHER's ACL, mints
// and signs a group envelope for the topic, seals it under the topic's current
// key, and publishes it on the bus. It is best-effort by construction — no ack,
// no outbox, no ordering — which is the honest cost of multicast (ADR 0070).
// The navi_broadcast tool (a later stage) is a thin wrapper over this; the
// guaranteed fan-out loop is its own, separate path.
func (l *peerLink) publishGroup(ctx context.Context, topic, text, re string) (string, error) {
	tc := l.topic
	if tc == nil {
		return "", fmt.Errorf("peer-link: no topic channel is running (declare WithTopics)")
	}
	joined := false
	for _, t := range tc.topics {
		if t == topic {
			joined = true
			break
		}
	}
	if !joined {
		return "", fmt.Errorf("peer-link: topic %q is not declared (WithTopics)", topic)
	}
	if err := l.topicPubGate(topic); err != nil {
		return "", err
	}
	signed, env, err := l.buildGroupEnvelope(topic, text, re)
	if err != nil {
		return "", err
	}
	if err := tc.publish(ctx, topic, signed); err != nil {
		return "", err
	}
	l.mu.Lock()
	l.lastMsg[env.To] = l.now()
	l.mu.Unlock()
	return env.ID, nil
}
