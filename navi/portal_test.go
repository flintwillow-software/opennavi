package navi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// portalServerNavi builds a navi that serves a portal through navi.WithPortal
// (ADR 0058 decision 3), with an allow-all authenticator so the test needs no
// key material. The gateway binds port 0, so the test reads the actual port
// from the portal's BoundAddr.
func portalServerNavi(t *testing.T) *Navi {
	t.Helper()
	n := mockNavi(t, llm.NewMockProvider(streamEvents("pong")),
		WithPlanCloseCheck(false),
		WithPortalAuthenticator(portal.AllowAllAuthenticator(principal.MustParse("navi:mock-navi"))),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:cli")),
		WithPortal("127.0.0.1:0"))
	enqueueThought(t, n, "t1", time.Now().UTC())
	return n
}

// servedPortal returns the portal.navi's portal declaration added by WithPortal.
func servedPortal(t *testing.T, n *Navi) *portalServer {
	t.Helper()
	for _, p := range n.Portals.All() {
		if ps, ok := p.(*portalServer); ok {
			return ps
		}
	}
	t.Fatal("WithPortal added no portalServer to n.Portals")
	return nil
}

// TestWithPortalServesAClient is the slice gate: a navi that composes
// navi.WithPortal serves the unified stream and the typed-object surface to a
// remote gateway client, with no hand-mounted control portal or gateway.
func TestWithPortalServesAClient(t *testing.T) {
	n := portalServerNavi(t)
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	ps := servedPortal(t, n)
	addr := ps.BoundAddr()
	if addr == "" {
		t.Fatal("the served portal reported no bound address")
	}
	c := gateway.NewClient("http://"+addr, nil)
	if err := c.OpenStream(context.Background()); err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer c.Close()

	types, err := c.Types()
	if err != nil {
		t.Fatalf("remote Types: %v", err)
	}
	var sawThought bool
	for _, ty := range types {
		if ty.Name == TypeThought {
			sawThought = true
		}
	}
	if !sawThought {
		t.Fatalf("the served surface did not expose the thought type: %+v", types)
	}

	// A remote control action goes through the navi's compiled policy, exactly
	// as an in-process portal would: WithObjectAuthorizer(AllowAll) lets the
	// test act, and the bump lands on the queue.
	if err := c.Act(TypeThought, "t1", "bump", map[string]any{"priority": 7}); err != nil {
		t.Fatalf("remote Act: %v", err)
	}
	got, err := n.Thoughts.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 7 {
		t.Fatalf("priority after a remote bump = %d, want 7", got.Priority)
	}
}

// TestWithPortalEmptyAddrDeclaresNothing pins the fail-closed default: an empty
// address declares no portal at all, so a navi that does not serve one links no
// gateway.
func TestWithPortalEmptyAddrDeclaresNothing(t *testing.T) {
	n := New("portal-empty", WithPlanCloseCheck(false), WithPortal(""))
	for _, p := range n.Portals.All() {
		if _, ok := p.(*portalServer); ok {
			t.Fatal("WithPortal(\"\") must declare no portal")
		}
	}
}

// TestWithPortalDeclaresPortConflict pins the port-conflict check: two served
// portals claiming one address are refused at Validate, the same rule every
// addressed portal follows.
func TestWithPortalDeclaresPortConflict(t *testing.T) {
	n := New("portal-conflict", WithPlanCloseCheck(false), WithPortal("127.0.0.1:8090"))
	n.Datastores.Handle().Bind(inmem.New())
	if err := n.Portals.Add(&fakeAddressedPortal{addr: "127.0.0.1:8090"}); err != nil {
		t.Fatalf("adding the second portal: %v", err)
	}
	if err := n.Validate(); err == nil || !strings.Contains(err.Error(), "both bind") {
		t.Fatalf("Validate = %v, want a port-conflict refusal", err)
	}
}

// fakeAddressedPortal is a minimal addressed portal used to force a port
// conflict with a WithPortal-served portal.
type fakeAddressedPortal struct{ addr string }

func (f *fakeAddressedPortal) Name() string                             { return "fake" }
func (f *fakeAddressedPortal) Addr() string                             { return f.addr }
func (f *fakeAddressedPortal) Start(context.Context, portal.Deps) error { return nil }
func (f *fakeAddressedPortal) Stop() error                              { return nil }
func (f *fakeAddressedPortal) Attach(portal.Actor) error                { return nil }
func (f *fakeAddressedPortal) Steer(portal.Actor, string, string) error {
	return nil
}
func (f *fakeAddressedPortal) Pause(portal.Actor, string) error  { return nil }
func (f *fakeAddressedPortal) Resume(portal.Actor, string) error { return nil }
func (f *fakeAddressedPortal) Cancel(portal.Actor, string) error { return nil }
func (f *fakeAddressedPortal) BumpPriority(portal.Actor, string, int) error {
	return nil
}
func (f *fakeAddressedPortal) Retry(portal.Actor, string) error { return nil }
func (f *fakeAddressedPortal) Enqueue(portal.Actor, *thought.Thought) error {
	return nil
}

var _ portal.Addressed = (*fakeAddressedPortal)(nil)
