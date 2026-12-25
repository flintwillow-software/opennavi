package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flintwillow-software/opennavi/hub"
)

// TestPortalTargetPeerResolution pins that `--peer` resolves the endpoint from
// the hub's peers.yaml ($NAVI_PEERS, ADR 0058 decision 5), and refuses a relay
// peer (a relay is a discovery source, not a gateway endpoint).
func TestPortalTargetPeerResolution(t *testing.T) {
	dir := t.TempDir()
	peersPath := filepath.Join(dir, "peers.yaml")
	doc := `peers:
  - name: bastilli
    url: 10.0.0.51:8090
  - name: home-relay
    kind: relay
    url: https://relay.example
    scopes: ["*"]
`
	if err := os.WriteFile(peersPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hub.EnvPeers, peersPath)
	t.Setenv("NAVI_PORTAL", "")

	def := PortalDef{Name: "tui"}
	got, err := resolvePortalTarget(def, "", "bastilli", "")
	if err != nil {
		t.Fatalf("resolvePortalTarget(--peer bastilli): %v", err)
	}
	if got != "http://10.0.0.51:8090" {
		t.Fatalf("endpoint = %q, want http://10.0.0.51:8090", got)
	}

	// --url wins over --peer.
	got, err = resolvePortalTarget(def, "127.0.0.1:9999", "bastilli", "")
	if err != nil || got != "http://127.0.0.1:9999" {
		t.Fatalf("--url must win over --peer: %q (%v)", got, err)
	}

	// A relay peer is not a gateway endpoint.
	if _, err := resolvePortalTarget(def, "", "home-relay", ""); err == nil {
		t.Fatal("a relay peer must be refused as a portal endpoint")
	}

	// Unknown peer is a clear error naming the file.
	if _, err := resolvePortalTarget(def, "", "nope", ""); err == nil {
		t.Fatal("an unknown peer must be refused")
	}
}
