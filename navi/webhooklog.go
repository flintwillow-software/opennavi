package navi

import (
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
)

// The webhook events log (ADR 0029 decision 3, NAVI-433): the persisted,
// browsable form of the record the webhook router's choke point keeps for
// every inbound delivery. It is a bounded, append-only ring — the trust
// ledger's shape (ADR 0027) — exposed as a read-only object type
// (`webhook_event`) so an operator portal can read it rather than grepping
// logs.
//
// The record holds metadata and outcome — NEVER the secret, and not the raw
// payload body by default (a delivery may carry private or untrusted content).
// It is append-only from the router's side and never writable by a connector:
// the type declares no actions and every field is ReadOnly, so reading it is
// the `read:webhook_event` grant and nothing else.

// DefaultWebhookLogCap bounds the webhook events log. It is a ring: the oldest
// event is dropped when the cap is reached, so a long-lived navi cannot grow
// an unbounded audit log in memory (mirroring TrustLedger, ADR 0027
// decision 4).
const DefaultWebhookLogCap = 1024

// WebhookEvent is one recorded inbound webhook delivery. It is the persisted
// projection of connector.WebhookDelivery with a stable display id.
type WebhookEvent struct {
	connector.WebhookDelivery
	// ID is a display handle within the ring, not a durable identity: the log
	// is a ring (the trust ledger's open question 1 shape).
	ID string
}

// WebhookEventLog is an append-only, bounded record of inbound webhook
// deliveries, safe for concurrent use.
type WebhookEventLog struct {
	mu   sync.Mutex
	cap  int
	ring []WebhookEvent
	next int
	full bool
	seq  int
}

// NewWebhookEventLog builds a log with the given capacity (0 selects the
// default). A negative capacity is treated as the default rather than an
// unbounded log.
func NewWebhookEventLog(capacity int) *WebhookEventLog {
	if capacity <= 0 {
		capacity = DefaultWebhookLogCap
	}
	return &WebhookEventLog{cap: capacity, ring: make([]WebhookEvent, capacity)}
}

// Append records one delivery, dropping the oldest when the ring is full.
func (l *WebhookEventLog) Append(ev WebhookEvent) {
	if l == nil {
		return
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	ev.ID = "whe-" + itoa(l.seq)
	l.ring[l.next] = ev
	l.next = (l.next + 1) % l.cap
	if l.next == 0 {
		l.full = true
	}
}

// Events returns a copy of the log, oldest first.
func (l *WebhookEventLog) Events() []WebhookEvent {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.next
	if l.full {
		n = l.cap
	}
	out := make([]WebhookEvent, 0, n)
	if l.full {
		out = append(out, l.ring[l.next:]...)
	}
	out = append(out, l.ring[:l.next]...)
	return out
}

// Len reports how many events the log holds.
func (l *WebhookEventLog) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.full {
		return l.cap
	}
	return l.next
}

// itoa is a tiny integer formatter so this file needs no strconv import for
// an id that is only a display handle.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// WebhookEventLog returns the webhook events log. It is always present: a navi
// with no webhook listener has an empty log rather than a nil one, so the
// read-only type reads uniformly.
func (n *Navi) WebhookEventLog() *WebhookEventLog {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.webhookLog == nil {
		n.webhookLog = NewWebhookEventLog(0)
	}
	return n.webhookLog
}

// recordWebhookDelivery is the connector.Deps.WebhookEvents sink: it appends a
// delivery to the log. The navi supplies it to connectors through Deps, so the
// router stays the choke point (ADR 0029 decision 3) and the connector never
// owns the record.
func (n *Navi) recordWebhookDelivery(d connector.WebhookDelivery) {
	n.WebhookEventLog().Append(WebhookEvent{WebhookDelivery: d})
}
