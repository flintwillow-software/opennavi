package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// ── signed-request path pinning (NAVI-756) ───────────────────────────────
//
// thoughtList calls gatewayGet(endpoint, "/thought"+query, creds) with a
// query-bearing path ("/thought?filter=pending"), and signRequest used to sign
// that whole string — query included. The gateway verifies only r.URL.Path
// (portal/gateway/auth.go: canonicalRequest(method, r.URL.Path, ...)), so the
// signed bytes never matched and `opennavi thought list --status` always 401'd.
// These tests pin the fix end-to-end against the real gateway: a signed GET
// carrying a query authenticates, and the signature covers the path only.

// gatewayVerifyAuth is the authenticator the gateway hands the credential to.
// The gateway itself already rebuilt the signed message from its own
// r.URL.Path (that is the contract under test); this just verifies the proof
// over that message against the CLI's public key and refuses anything else.
func gatewayVerifyAuth(pub ed25519.PublicKey, who principal.Ref) portal.Authenticator {
	return portal.AuthenticatorFunc(func(_ context.Context, cred portal.Credential) (principal.Ref, error) {
		if cred.Scheme != portal.SchemeEd25519 || cred.Principal != who || cred.KeyID != "k1" {
			return principal.Ref{}, fmt.Errorf("%w: refused", portal.ErrUnauthenticated)
		}
		if !ed25519.Verify(pub, cred.Message, cred.Proof) {
			return principal.Ref{}, fmt.Errorf("%w: refused", portal.ErrUnauthenticated)
		}
		return who, nil
	})
}

// signedGateway starts a real gateway over an empty queue with the given
// authenticator and returns its base URL.
func signedGateway(t *testing.T, auth portal.Authenticator) string {
	t.Helper()
	q, err := thought.NewQueue(
		thought.Config{MaxConcurrent: 2, SlotExhaustion: thought.PolicyQueue},
		thought.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	hub := portal.NewControl(allowAllAuth{})
	if err := hub.Start(context.Background(), portal.Deps{ThoughtSystem: q, Observation: broker}); err != nil {
		t.Fatal(err)
	}

	gw := gateway.New("127.0.0.1:0", hub)
	if err := gw.Start(context.Background(), portal.Deps{
		Observation:   broker,
		Objects:       emptySurface{},
		Authenticator: auth,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Stop() })
	return "http://" + gw.BoundAddr()
}

// emptySurface is a Surface with no types: List answers an empty page, which
// is all the CLI needs to observe a 200 (the point of the test is auth, not
// the objects).
type emptySurface struct{}

func (emptySurface) Types() ([]object.Type, error) { return nil, nil }
func (emptySurface) List(string, object.Query) ([]object.Object, string, error) {
	return nil, "", nil
}
func (emptySurface) Get(string, string) (object.Object, error) {
	return object.Object{}, fmt.Errorf("not found")
}
func (emptySurface) Detail(string, string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", nil
}
func (emptySurface) Act(string, string, string, map[string]any) error { return nil }
func (emptySurface) Watch(int) ([]object.Delta, int, bool, error)     { return nil, 0, false, nil }

// TestGatewayGetWithQueryAuthenticates is the end-to-end pin for NAVI-756: a
// signed GET carrying a query string (the `thought list --status pending`
// call shape) authenticates against the real gateway instead of 401ing.
func TestGatewayGetWithQueryAuthenticates(t *testing.T) {
	who := principal.MustParse("service:cli")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	base := signedGateway(t, gatewayVerifyAuth(pub, who))

	signer, err := gateway.Ed25519Signer(who, "k1", priv)
	if err != nil {
		t.Fatal(err)
	}
	auth := thoughtAuth{cred: signer}

	body, err := gatewayGet(base, "/thought?filter=pending", auth)
	if err != nil {
		t.Fatalf("gatewayGet(/thought?filter=pending) = %v, want a 200 page", err)
	}
	if !strings.Contains(string(body), `"objects"`) {
		t.Fatalf("unexpected body %q", body)
	}

	// And the same call without a query still works (the regression case).
	if _, err := gatewayGet(base, "/thought", auth); err != nil {
		t.Fatalf("gatewayGet(/thought) = %v, want a 200 page", err)
	}
}

// TestSignRequestCoversCanonicalPathNotQuery isolates the message bytes: after
// signing a query-bearing path, the Authorization header verifies over
// canonicalRequest(method, path, ...) for the PATH only, and NOT over the
// query-bearing string (the old, broken behaviour).
func TestSignRequestCoversCanonicalPathNotQuery(t *testing.T) {
	who := principal.MustParse("service:cli")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gateway.Ed25519Signer(who, "k1", priv)
	if err != nil {
		t.Fatal(err)
	}
	auth := thoughtAuth{cred: signer}

	const queryPath = "/thought?filter=pending"
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid"+queryPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := signRequest(req, queryPath, nil, auth); err != nil {
		t.Fatalf("signRequest: %v", err)
	}

	// The query must still ride the wire.
	if req.URL.RawQuery != "filter=pending" || req.URL.Path != "/thought" {
		t.Fatalf("request path=%q query=%q, want /thought?filter=pending", req.URL.Path, req.URL.RawQuery)
	}

	header := req.Header.Get("Authorization")
	fields := strings.Fields(header)
	if len(fields) != 5 || fields[0] != "Navi-Ed25519" {
		t.Fatalf("Authorization = %q, want a Navi-Ed25519 header", header)
	}
	var secs int64
	if _, err := fmt.Sscanf(fields[3], "%d", &secs); err != nil {
		t.Fatalf("signed timestamp %q: %v", fields[3], err)
	}
	proof, err := base64.RawURLEncoding.DecodeString(fields[4])
	if err != nil {
		t.Fatalf("decode proof: %v", err)
	}

	// The gateway verifies over r.URL.Path (no query). The signature must
	// verify there …
	if !ed25519.Verify(pub, canonical("/thought", secs), proof) {
		t.Fatal("CLI signature does not verify over the gateway's canonical request (path only)")
	}
	// … and must NOT verify over the query-bearing string (the pre-fix bug).
	if ed25519.Verify(pub, canonical(queryPath, secs), proof) {
		t.Fatal("signature verifies over the query-bearing path — the fix did not take")
	}
}

// canonical mirrors portal/gateway/auth.go canonicalRequest for the GET path
// (empty body): method \n path \n unixSeconds \n hex(sha256("")).
func canonical(path string, unixSeconds int64) []byte {
	digest := sha256.Sum256(nil)
	return []byte(fmt.Sprintf("%s\n%s\n%d\n%x", http.MethodGet, path, unixSeconds, digest))
}
