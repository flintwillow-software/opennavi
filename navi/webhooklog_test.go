package navi

import (
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/object"
)

// webhookEvent builds one delivery record for the tests.
func webhookEvent(outcome, thoughtID string) connector.WebhookDelivery {
	return connector.WebhookDelivery{
		At:           time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		Provider:     "github",
		Route:        "/github",
		Binding:      "tracker",
		Source:       "203.0.113.9",
		DeliveryID:   "d-1",
		Event:        "issues",
		Verification: "verified",
		Outcome:      outcome,
		Detail:       "ok",
		ThoughtID:    thoughtID,
	}
}

// TestWebhookEventLogIsBounded pins the ring (ADR 0027 shape, NAVI-433): a
// long-lived navi cannot grow an unbounded audit log in memory.
func TestWebhookEventLogIsBounded(t *testing.T) {
	l := NewWebhookEventLog(3)
	for i := 0; i < 5; i++ {
		l.Append(WebhookEvent{WebhookDelivery: webhookEvent("accepted", "")})
	}
	events := l.Events()
	if len(events) != 3 || l.Len() != 3 {
		t.Fatalf("log holds %d events (Len %d), want 3", len(events), l.Len())
	}
}

// TestWebhookEventLogRecordsDeliveryAndProjections pins the persisted form of
// ADR 0029 decision 3: the sink records a delivery, and the read-only
// webhook_event type serves it with the metadata and outcome — no secret, no
// raw body.
func TestWebhookEventLogRecordsDeliveryAndProjections(t *testing.T) {
	n, s := objectNavi(t)
	n.recordWebhookDelivery(webhookEvent("accepted", "thought-123"))

	objs, next, err := s.List(TypeWebhookEvent, object.Query{})
	if err != nil {
		t.Fatalf("List(%s): %v", TypeWebhookEvent, err)
	}
	if next != "" || len(objs) != 1 {
		t.Fatalf("webhook_event list = %d objects (next %q), want 1", len(objs), next)
	}
	f := objs[0].Fields
	for k, want := range map[string]any{
		"provider": "github", "route": "/github", "source": "203.0.113.9",
		"delivery_id": "d-1", "verification": "verified", "outcome": "accepted",
		"thought_id": "thought-123",
	} {
		if f[k] != want {
			t.Errorf("field %q = %v, want %v", k, f[k], want)
		}
	}
	// The type is read-only: no actions, every field ReadOnly.
	types, err := s.Types()
	if err != nil {
		t.Fatalf("Types: %v", err)
	}
	var typ object.Type
	found := false
	for _, tt := range types {
		if tt.Name == TypeWebhookEvent {
			typ, found = tt, true
			break
		}
	}
	if !found {
		t.Fatalf("type %s not registered", TypeWebhookEvent)
	}
	if len(typ.Actions) != 0 {
		t.Errorf("type has %d actions, want none (append-only, never writable)", len(typ.Actions))
	}
	for _, fld := range typ.Fields {
		if !fld.ReadOnly {
			t.Errorf("field %q is not ReadOnly", fld.Name)
		}
	}
}

// TestWebhookEventLogNeverCarriesTheSecretOrBody is the ADR 0029 decision 3
// prohibition: the record holds metadata and outcome — never the secret, not
// the raw payload body.
func TestWebhookEventLogNeverCarriesTheSecretOrBody(t *testing.T) {
	n, s := objectNavi(t)
	n.recordWebhookDelivery(webhookEvent("refused", ""))
	objs, _, err := s.List(TypeWebhookEvent, object.Query{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, o := range objs {
		for k, v := range o.Fields {
			if k == "secret" || k == "body" {
				t.Fatalf("the record carries %q — must never hold the secret or the raw body", k)
			}
			if str, ok := v.(string); ok && str == "s3cret" {
				t.Fatalf("the record carries the secret value in %q", k)
			}
		}
	}
}
