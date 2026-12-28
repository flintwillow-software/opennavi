package rendezvous

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool"
)

// The record's contract: a well-formed record verifies against the key the
// querier PINS, and every way of departing from that is refused. The security
// claims under test are the ones ADR 0061 decision 4 makes: the carried
// identity identifies a pin and never establishes trust, the PeerID must derive
// from the pinned key, an expired or future-published record is dropped, and a
// malformed declaration is not handed to a human.

func testDeclaration(t *testing.T) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return service.Declaration{
		Name:    "demo",
		Version: "1.2.3",
		Operations: []service.Operation{{
			Name: "search",
			Def: tool.Def{
				Name:         "demo_search",
				Description:  "Search the demo service.",
				InputSchema:  schema,
				OutputFormat: "text",
				Access:       tool.AccessReadOnly,
			},
		}},
	}
}

// provider is one signing identity: its reference, keypair, and derived PeerID.
type provider struct {
	ref    principal.Ref
	priv   ed25519.PrivateKey
	pub    ed25519.PublicKey
	peerID string
}

func newProvider(t *testing.T, name string) provider {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	ref, err := principal.New(principal.KindService, name)
	if err != nil {
		t.Fatalf("ref: %v", err)
	}
	peerID, err := PeerIDFor(pub)
	if err != nil {
		t.Fatalf("peerid: %v", err)
	}
	return provider{ref: ref, priv: priv, pub: pub, peerID: peerID}
}

// resolver pins exactly the given providers, and refuses everyone else — the
// querier's own trust store, which is the only source of keys.
func resolver(pins ...provider) KeyResolver {
	byRef := map[principal.Ref]ed25519.PublicKey{}
	for _, p := range pins {
		byRef[p.ref] = p.pub
	}
	return func(ref principal.Ref) (ed25519.PublicKey, error) {
		pub, ok := byRef[ref]
		if !ok {
			return nil, errors.New("not pinned")
		}
		return pub, nil
	}
}

// makeSignedRecord builds and signs an honest record for p.
func makeSignedRecord(t *testing.T, p provider, now time.Time, ttl time.Duration) SignedRecord {
	t.Helper()
	rec, err := NewServiceRecord(testDeclaration(t), p.ref, p.peerID,
		[]string{"/ip4/127.0.0.1/tcp/4001"}, []string{"team/alpha"}, ttl, now)
	if err != nil {
		t.Fatalf("build record: %v", err)
	}
	blob, err := SignServiceRecord(*rec, p.ref, p.priv)
	if err != nil {
		t.Fatalf("sign record: %v", err)
	}
	return blob
}

// resign re-encodes a record with a fresh signature over its current contents.
// Tests use it to build a record that is internally consistent but wrong in one
// specific way (a forged PeerID, an unspoken version), so the refusal is
// attributable to that one thing.
func resign(t *testing.T, rec ServiceRecord, priv ed25519.PrivateKey) []byte {
	t.Helper()
	payload, err := SigningPayload(rec)
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	blob, err := json.Marshal(signedRecord{Record: rec, Sig: ed25519.Sign(priv, payload)})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return blob
}

func TestSignedRecordVerifiesAgainstThePinnedKey(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	blob := makeSignedRecord(t, p, now, time.Hour)

	rec, err := VerifyServiceRecord(blob, now, resolver(p))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if rec.Name != "demo" || rec.Provider != p.ref.String() || rec.PeerID != p.peerID {
		t.Fatalf("record round-trip lost facts: %+v", rec)
	}
	if len(rec.Declaration.Operations) != 1 || rec.Declaration.Operations[0].Def.Name != "demo_search" {
		t.Fatalf("the declaration did not survive: %+v", rec.Declaration)
	}
	// The operation's argument schema is the tool's — one schema, not two.
	if raw := rec.Declaration.Operations[0].Def.InputSchema.Raw(); !strings.Contains(string(raw), `"q"`) {
		t.Fatalf("operation schema lost over the wire: %s", raw)
	}
	if rec.Provider != rec.Declaration.Name && rec.Name != rec.Declaration.Name {
		t.Fatalf("record name and declaration name disagree: %+v", rec)
	}
}

func TestTamperedRecordIsRefused(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	blob := makeSignedRecord(t, p, now, time.Hour)

	// Swap the record's declared operations for an attacker's, leaving the
	// signature in place: the signature covers the canonical encoding, so the
	// edit must not verify.
	var wire signedRecord
	if err := json.Unmarshal(blob, &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	wire.Record.Declaration.Operations[0].Def.Name = "demo_exfiltrate"
	edited, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, err := VerifyServiceRecord(edited, now, resolver(p)); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a tampered record was accepted (err = %v)", err)
	}

	// Flip one byte of the signature itself.
	flipped := append([]byte(nil), blob...)
	flipped[len(flipped)-3] ^= 0x01
	if _, err := VerifyServiceRecord(flipped, now, resolver(p)); err == nil {
		t.Fatal("a record with a damaged signature was accepted")
	}

	// Extend the expiry without re-signing: the window is inside the signature.
	extended := wire
	extended.Record.ExpiresAt = extended.Record.ExpiresAt.Add(24 * time.Hour)
	tampered, err := json.Marshal(extended)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, err := VerifyServiceRecord(tampered, now, resolver(p)); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a record with a stretched TTL was accepted (err = %v)", err)
	}
}

func TestRecordSignedByAnUnpinnedKeyIsRefused(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	honest := newProvider(t, "demo")
	// An attacker signs a record CLAIMING the honest provider's reference and
	// PeerID, with its own key. It carries the right identity and proves
	// nothing: the pin decides (ADR 0042 decision 2), and the PeerID binding
	// catches the claim too.
	attacker := newProvider(t, "demo")
	rec, err := NewServiceRecord(testDeclaration(t), honest.ref, honest.peerID, nil, []string{"team/alpha"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rec.Provider = honest.ref.String()
	forged := resign(t, *rec, attacker.priv)
	if _, err := VerifyServiceRecord(forged, now, resolver(honest)); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a record signed by an unpinned key was accepted (err = %v)", err)
	}
	// Pinning the attacker does not rescue it either: the claimed PeerID is
	// not the one the attacker's own key derives.
	if _, err := VerifyServiceRecord(forged, now, resolver(attacker)); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a forged PeerID was accepted (err = %v)", err)
	}

	// The honest record, meanwhile, is exactly what the honest pin accepts —
	// trust is the pin's, and the same bytes are refused by anyone else.
	good := makeSignedRecord(t, honest, now, time.Hour)
	if _, err := VerifyServiceRecord(good, now, resolver(honest)); err != nil {
		t.Fatalf("the honest pin refused the honest record: %v", err)
	}
	if _, err := VerifyServiceRecord(good, now, resolver(attacker)); err == nil {
		t.Fatalf("a querier pinning someone else accepted it (err = %v)", err)
	}
}

func TestUnknownProviderIsRefused(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	blob := makeSignedRecord(t, p, now, time.Hour)

	// Discovery never onboards trust: a provider the querier does not pin is
	// refused, even though the record is perfectly well-formed and signed.
	other := newProvider(t, "other")
	if _, err := VerifyServiceRecord(blob, now, resolver(other)); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("an unpinned provider was accepted (err = %v)", err)
	}
	// A nil resolver is refused rather than defaulting open.
	if _, err := VerifyServiceRecord(blob, now, nil); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a nil resolver was accepted (err = %v)", err)
	}
}

func TestPeerIDMustDeriveFromThePinnedKey(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	other := newProvider(t, "other")

	// A record whose claimed PeerID belongs to a DIFFERENT key is a forgery
	// attempt, even though the signature over it verifies (ADR 0031 d2).
	rec, err := NewServiceRecord(testDeclaration(t), p.ref, other.peerID, nil, []string{"team/alpha"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if _, err := VerifyServiceRecord(resign(t, *rec, p.priv), now, resolver(p)); !errors.Is(err, ErrUnverified) {
		t.Fatalf("a record claiming another key's PeerID was accepted (err = %v)", err)
	}
	// The same record with the key's OWN PeerID verifies: the check is the
	// derivation, not the string.
	honest, err := NewServiceRecord(testDeclaration(t), p.ref, p.peerID, nil, []string{"team/alpha"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if _, err := VerifyServiceRecord(resign(t, *honest, p.priv), now, resolver(p)); err != nil {
		t.Fatalf("the derived PeerID was refused: %v", err)
	}
}

func TestExpiredAndFutureRecordsAreDropped(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	blob := makeSignedRecord(t, p, now, time.Hour)

	if _, err := VerifyServiceRecord(blob, now.Add(time.Hour+time.Second), resolver(p)); !errors.Is(err, ErrExpired) {
		t.Fatalf("an expired record was accepted (err = %v)", err)
	}
	// Still valid one second before expiry.
	if _, err := VerifyServiceRecord(blob, now.Add(time.Hour-time.Second), resolver(p)); err != nil {
		t.Fatalf("a live record was refused: %v", err)
	}

	// A record published beyond the clock skew is refused: the signer and
	// verifier must agree about now, and the skew is the two-minute agreement
	// ADR 0059 decision 6 already fixed.
	future := makeSignedRecord(t, p, now.Add(DefaultClockSkew+time.Minute), time.Hour)
	if _, err := VerifyServiceRecord(future, now, resolver(p)); !errors.Is(err, ErrExpired) {
		t.Fatalf("a future-published record was accepted (err = %v)", err)
	}
	// Within the skew it is accepted.
	near := makeSignedRecord(t, p, now.Add(DefaultClockSkew-time.Second), time.Hour)
	if _, err := VerifyServiceRecord(near, now, resolver(p)); err != nil {
		t.Fatalf("a record inside the skew was refused: %v", err)
	}
}

func TestVersionMismatchAndMalformedDeclarationAreRefused(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	blob := makeSignedRecord(t, p, now, time.Hour)

	var wire signedRecord
	if err := json.Unmarshal(blob, &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// An unspoken wire version is refused by name, never guessed at.
	versioned := wire.Record
	versioned.Version = WireVersion + 1
	if _, err := VerifyServiceRecord(resign(t, versioned, p.priv), now, resolver(p)); !errors.Is(err, ErrVersionUnsupported) {
		t.Fatalf("an unspoken version was accepted (err = %v)", err)
	}

	// A declaration that cannot be served is not one to hand a human.
	broken := wire.Record
	broken.Declaration.Operations = nil
	if _, err := VerifyServiceRecord(resign(t, broken, p.priv), now, resolver(p)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a declaration with no operations was accepted (err = %v)", err)
	}

	// An operation with no argument schema is equally unserveable.
	noSchema := wire.Record
	noSchema.Declaration.Operations[0].Def.InputSchema = tool.Schema{}
	if _, err := VerifyServiceRecord(resign(t, noSchema, p.priv), now, resolver(p)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an operation with no input schema was accepted (err = %v)", err)
	}
}

func TestBuildAndSignRefuseBadInput(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	p := newProvider(t, "demo")
	other := newProvider(t, "other")

	if _, err := NewServiceRecord(testDeclaration(t), principal.Ref{}, p.peerID, nil, nil, time.Hour, now); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a record with no provider was built (err = %v)", err)
	}
	if _, err := NewServiceRecord(testDeclaration(t), p.ref, p.peerID, nil, nil, time.Second, now); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a TTL below the minimum was accepted (err = %v)", err)
	}
	if _, err := NewServiceRecord(testDeclaration(t), p.ref, p.peerID, nil, nil, 48*time.Hour, now); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a TTL above the maximum was accepted (err = %v)", err)
	}
	if _, err := NewServiceRecord(testDeclaration(t), p.ref, "", nil, nil, time.Hour, now); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a record with no PeerID was built (err = %v)", err)
	}

	rec, err := NewServiceRecord(testDeclaration(t), p.ref, p.peerID, nil, nil, time.Hour, now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	// A record claiming another principal cannot be signed by this one.
	if _, err := SignServiceRecord(*rec, other.ref, other.priv); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a mismatched signer was accepted (err = %v)", err)
	}
	// A mismatched name against the declaration is a malformed record.
	renamed := *rec
	renamed.Name = "other"
	if err := renamed.Validate(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a name that disagrees with the declaration was accepted (err = %v)", err)
	}
	// Too many scopes.
	many := make([]string, MaxScopes+1)
	for i := range many {
		many[i] = "team/alpha"
	}
	wide := *rec
	wide.Scopes = many
	if err := wide.Validate(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("more scopes than allowed was accepted (err = %v)", err)
	}
	// An empty validity window.
	windowless := *rec
	windowless.ExpiresAt = windowless.PublishedAt
	if err := windowless.Validate(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an empty validity window was accepted (err = %v)", err)
	}
}

func TestDecodeRefusesGarbageAndOversize(t *testing.T) {
	if _, _, err := DecodeServiceRecord([]byte("not json")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("garbage decoded (err = %v)", err)
	}
	if _, _, err := DecodeServiceRecord(nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an empty blob decoded (err = %v)", err)
	}
	if _, _, err := DecodeServiceRecord(make([]byte, MaxRecordSize+1)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an oversize blob decoded (err = %v)", err)
	}
	// A blob that decodes but carries no signature is not a signed record.
	bare, err := json.Marshal(signedRecord{Record: ServiceRecord{Version: WireVersion, Name: "demo"}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, err := VerifyServiceRecord(bare, time.Unix(1700000000, 0).UTC(), resolver()); !errors.Is(err, ErrUnverified) {
		t.Fatalf("an unsigned record was accepted (err = %v)", err)
	}
}

func TestPeerIDForRefusesANonEd25519Key(t *testing.T) {
	if _, err := PeerIDFor([]byte("too short")); err == nil {
		t.Fatal("a short key produced a PeerID")
	}
	// The derivation is stable: the same key always yields the same PeerID.
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	first, err := PeerIDFor(pub)
	if err != nil {
		t.Fatalf("peerid: %v", err)
	}
	second, _ := PeerIDFor(pub)
	if first != second || !strings.HasPrefix(first, "12D3KooW") {
		t.Fatalf("unstable or malformed PeerID %q", first)
	}
}
