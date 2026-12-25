package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/connector/service"
	"github.com/flintwillow-software/opennavi/principal"
	svc "github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool"
)

// testIdentity is a structural navi.Identity for the tests (ADR 0004 rule 2:
// the connector's Identity interface is satisfied structurally).
type testIdentity struct {
	ref  principal.Ref
	priv ed25519.PrivateKey
}

func newTestIdentity(t *testing.T) testIdentity {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindNavi, "bastilli")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	return testIdentity{ref: ref, priv: priv}
}

func (i testIdentity) Ref() principal.Ref           { return i.ref }
func (i testIdentity) PublicKey() ed25519.PublicKey { return i.priv.Public().(ed25519.PublicKey) }
func (i testIdentity) Sign(m []byte) []byte         { return ed25519.Sign(i.priv, m) }

func testDeclaration(t *testing.T) svc.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return svc.Declaration{
		Name:    "demo",
		Version: "1.2.3",
		Operations: []svc.Operation{{
			Name: "search",
			Def: tool.Def{
				Name:         "demo_search",
				Description:  "Search the demo service.",
				InputSchema:  schema,
				OutputFormat: "text",
				Access:       tool.AccessReadOnly,
				Recovery:     "none",
			},
		}},
	}
}

// TestSendToolsMapsDeclaredOperations pins ADR 0032 decision 1/2: one tool per
// declared operation, named by the operation's Def.Name, so the consumer's tool
// name and schema are exactly the provider's — one schema, not two.
func TestSendToolsMapsDeclaredOperations(t *testing.T) {
	c := service.New(service.Config{
		Declaration: testDeclaration(t),
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    newTestIdentity(t),
	})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(tools))
	}
	if tools[0].Def.Name != "demo_search" {
		t.Fatalf("tool name = %q, want demo_search", tools[0].Def.Name)
	}
	if string(tools[0].Def.InputSchema.Raw()) == "" {
		t.Fatal("tool lost its input schema")
	}
}

// TestToolRefusesBeforeStart pins ADR 0014's lifecycle gate: a tool bound at
// authoring time is a clean error, never a nil dereference, while the connector
// is not serving.
func TestToolRefusesBeforeStart(t *testing.T) {
	c := service.New(service.Config{
		Declaration: testDeclaration(t),
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    newTestIdentity(t),
	})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	if _, err := tools[0].Handler(context.Background(), map[string]any{"q": "x"}); err == nil {
		t.Fatal("a tool call before Start must fail")
	}
}

// TestStartIsUnimplementedInStage1 pins that the scaffold fails loudly rather
// than pretending to serve. Stage 2 replaces this test with the real wire test.
func TestStartIsUnimplementedInStage1(t *testing.T) {
	c := service.New(service.Config{
		Declaration: testDeclaration(t),
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    newTestIdentity(t),
	})
	if err := c.Start(context.Background(), connector.Deps{}); err == nil {
		t.Fatal("Start must fail in the stage-1 scaffold")
	}
}
