package navi

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
)

// The egress tool's composition-time properties (ADR 0020): it is a
// namespaced tool with provenance, it refuses before the peer link serves
// (the lifecycle gate, ErrNotStarted), and it refuses a peer outside the
// roster once serving.
func TestPeerSendToolShape(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")

	alpha := buildPeerNaviAt(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, relayAddr)
	send, err := alpha.n.PeerSendTool()
	if err != nil {
		t.Fatalf("PeerSendTool: %v", err)
	}
	if send.Def.Name != "navi_send" {
		t.Fatalf("tool name = %q, want navi_send", send.Def.Name)
	}
	if send.Def.Namespace() == send.Def.Name {
		t.Fatal("navi_send lost its namespace (SendTool requires namespace_action)")
	}
	if send.Def.SourceInfo.Origin.String() == "" {
		t.Fatal("the egress tool carries no provenance")
	}

	// Before the link serves: the lifecycle gate.
	if _, err := send.Handler(context.Background(), map[string]any{
		"peer": "navi:beta", "message": "hi",
	}); !errors.Is(err, connector.ErrNotStarted) {
		t.Fatalf("call before Start = %v, want ErrNotStarted", err)
	}

	// Serving, but the peer is outside the roster: refused. Alpha serves
	// here too — its link is what flips the egress gate.
	beta := buildPeerNaviAt(t, "beta", filepath.Join(t.TempDir(), "beta.pem"), betaID, alphaID, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)
	waitLink(t, alpha.n)
	if _, err := send.Handler(context.Background(), map[string]any{
		"peer": "navi:outsider", "message": "hi",
	}); err == nil {
		t.Fatal("a send to a non-roster peer succeeded")
	}

	// And the real path works through the TOOL, not just the link.
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)
	out, err := send.Handler(context.Background(), map[string]any{
		"peer": "navi:beta", "message": "via the tool",
	})
	if err != nil {
		t.Fatalf("send through the tool: %v", err)
	}
	if out == "" {
		t.Fatal("the tool returned no envelope id")
	}
	// The tool reports "sent <envelope-id> to <peer>"; the thought id is
	// derived from the envelope id.
	fields := strings.Fields(out)
	if len(fields) < 2 {
		t.Fatalf("tool output %q has no envelope id", out)
	}
	waitThought(t, beta.n, "peer-alpha-"+fields[1])
}
