package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the service connector's INBOUND half (ADR 0063 decision 4,
// amending ADR 0032 open question 6). It is the other half of ADR 0014's
// bidirectional connector: the egress half lives in service.go/client.go, and
// this half consumes a DECLARED STREAM operation into thoughts.
//
// # A new SOURCE, not a new component and not a second seam
//
// The stream is a source on the connector's EXISTING inbound path, which is
// connector.Deps.ThoughtSystem — the same handle cron, huly and discord
// enqueue through. It is deliberately NOT a second seam beside
// connector.Deps.Webhooks: a webhook binding registers an HTTP route on the
// navi's shared listener, and a subscription has no route and no listener to
// register — it is an OUTBOUND call whose ANSWER arrives as many frames. Both
// halves of this connector share one Config, one live client, one identity and
// one connection (ADR 0014 decision 1), and Start opens the subscription the
// way the egress tools use the same client.
//
// # Which operations stream is DECLARED, never guessed
//
// A subscription names an operation, and that operation must be DECLARED a
// stream (service.Operation.Streams(), ADR 0063 decision 1). A subscription
// naming a request/response operation is refused at Start — a composition
// error, like every other declaration mismatch (ADR 0032 decision 8) — rather
// than discovered from frames at runtime. The subscription is itself a
// build-time declaration, so what a navi consumes inbound is visible in
// main.go the way its egress tools are.
//
// # Backpressure: the transport's flow control, and a shed chunk is shed
//
// A fast stream against a bounded thought queue behaves as a BUSY WEBHOOK does
// (ADR 0063 decision 4, mirroring ADR 0029 decision 12): the policy is stated
// here rather than invented anew, and the mirror is exact in its shape.
//
// The webhook binding RATE-LIMITS per source and SHEDS (429) — it refuses the
// delivery and it is NOT processed late — because it can answer the provider,
// and the provider retries. A subscription cannot: it is the CONSUMER, there is
// no one to refuse to, and the provider does not retry a chunk it has already
// sent (decision 3 — there is no resumption). So the two halves of the webhook
// policy land here as:
//
//   - The BOUND is the transport's own flow control (decision 2), not a credit
//     or window frame: enqueue happens SYNCHRONOUSLY, before the next frame is
//     read, so a queue that cannot keep up stops this reader, which stops
//     reading the stream, which blocks the provider's write on the libp2p
//     stream's flow control. A fast provider is slowed to the queue's pace
//     rather than buffered into unbounded memory — which is what "sheds load
//     rather than queueing unbounded work" means when the backpressure has
//     somewhere to go.
//   - A chunk that CANNOT be enqueued is SHED, exactly as a rate-limited
//     delivery is: it is logged and dropped, never retried and never processed
//     late. A queue-level refusal (a full lineage, say) is the consumer's own
//     policy, and a subscription that blocked on it would hold the whole
//     stream hostage to one chunk.
//
// The one exception is a DUPLICATE id, which is not a shed but idempotency:
// the thought already exists, so the chunk has been handled and is skipped
// silently (the same reading the webhook gives a queue collision).

// Subscription is one build-time inbound declaration (ADR 0063 decision 4). It
// names a DECLARED STREAM operation and the arguments the subscription call
// carries, and it is declared where the connector is composed — visible in
// main.go, like an egress tool and like a webhook binding.
type Subscription struct {
	// Name uniquely identifies the subscription (also the metadata scope on
	// the thoughts it spawns). REQUIRED.
	Name string
	// Operation is the declared STREAM operation to subscribe to. REQUIRED,
	// and it must be an operation this connector's Declaration declares as a
	// stream (ADR 0063 decision 1) — a request/response operation is refused
	// at Start.
	Operation string
	// Args are the subscription call's arguments, validated by the provider
	// against the operation's declared schema. Nil = no arguments.
	Args map[string]any
	// Principal is the service principal the resulting thoughts act as (ADR
	// 0023 decision 2, ADR 0021 decision 10). The zero Ref selects the
	// connector's own principal, connector:service.
	Principal principal.Ref
	// Prompt is the thought prompt for a chunk. Empty = a generated prompt.
	Prompt string
	// Priority is an ADVISORY priority hint for the thoughts this
	// subscription spawns (ADR 0035 decision 5, ADR 0036 decision 2). Nil
	// (unset) lands at connector.DefaultPriority; a value is used verbatim,
	// including a deliberate 0 for the urgent band. A hint is a starting
	// position, not a verdict: only the running thought can see the queue and
	// revise it.
	Priority connector.PriorityHint
}

// defaultResubscribeBackoff is how long the subscription supervisor waits
// before RE-SUBSCRIBING after a cut. It is deliberately short — a cut is a
// transport event, and the subscription is meant to be live — but not zero, so
// a provider that is refusing every call is not hammered. There is NO resume:
// the re-subscription is a NEW call with a new id (ADR 0063 decision 3), so a
// backoff is the only state the supervisor keeps.
const defaultResubscribeBackoff = time.Second

// validateSubscription rejects a declaration the connector cannot serve, at
// composition time rather than by silently subscribing to nothing at runtime.
// The operation must exist in the declaration AND be declared a stream: the
// declared kind is what decides the shape (ADR 0063 decision 1), so a
// subscription naming a request/response operation is a declaration error, not
// a runtime surprise.
func (c *Connector) validateSubscription(s Subscription) error {
	name := strings.TrimSpace(s.Name)
	if name == "" {
		return fmt.Errorf("service: subscription requires a name")
	}
	if strings.TrimSpace(s.Operation) == "" {
		return fmt.Errorf("service: subscription %q requires an operation", name)
	}
	if s.Priority != nil && !connector.ValidPriority(*s.Priority) {
		return fmt.Errorf("service: subscription %q: priority %d is outside the 0..10 scale", name, *s.Priority)
	}
	op, ok := c.cfg.Declaration.Operation(s.Operation)
	if !ok {
		return fmt.Errorf("service: subscription %q: operation %q is not declared by service %q",
			name, s.Operation, c.cfg.Declaration.ServiceName())
	}
	if !op.Streams() {
		return fmt.Errorf("service: subscription %q: operation %q is declared request/response, not a stream (ADR 0063 decision 1)",
			name, s.Operation)
	}
	return nil
}

// startInbound validates every declared subscription and launches one
// supervisor per subscription. It runs AFTER a successful probe, so the
// connector never subscribes to a provider it could not reach or whose
// declaration it did not verify — a failed Start launches nothing, which is
// what the lifecycle contract requires (Start releases what it acquired).
//
// It requires a thought system, because the whole point of the inbound half is
// to turn chunks into thoughts; a navi composed without one and a connector
// declaring subscriptions is a composition error rather than a silent no-op.
func (c *Connector) startInbound(ctx context.Context, deps connector.Deps) error {
	if len(c.cfg.Subscriptions) == 0 {
		return nil
	}
	if deps.ThoughtSystem == nil {
		return fmt.Errorf("connector/service: %s: inbound subscriptions require a thought system", c.cfg.Declaration.ServiceName())
	}
	seen := map[string]bool{}
	for _, s := range c.cfg.Subscriptions {
		if seen[s.Name] {
			return fmt.Errorf("connector/service: %s: duplicate subscription %q", c.cfg.Declaration.ServiceName(), s.Name)
		}
		seen[s.Name] = true
		if err := c.validateSubscription(s); err != nil {
			return err
		}
	}

	subCtx, cancel := context.WithCancel(ctx)
	c.subCancel = cancel
	for _, s := range c.cfg.Subscriptions {
		c.subWG.Add(1)
		go func(s Subscription) {
			defer c.subWG.Done()
			c.subscribeLoop(subCtx, deps, s)
		}(s)
	}
	return nil
}

// subscribeLoop opens the subscription and reads it until the connector stops,
// RE-SUBSCRIBING after a cut. The re-subscription is a NEW call with a new id
// and carries no cursor (ADR 0063 decision 3): the loop keeps no per-chunk
// state, so there is nothing to resume, and data missed during a gap is
// recovered through the non-streaming request/response operations, not here.
//
// A cut is LOGGED, so the consumer is TOLD rather than left believing the
// subscription finished cleanly (decision 3) — that log line is the signal the
// client's ErrStreamCut makes available.
// subscribeLoop opens the subscription and reads it until the connector stops.
// The two ends are DISTINGUISHED (ADR 0063 decision 3), which is the whole
// point of the explicit end frame:
//
//   - a CLEAN end frame means the provider finished the subscription, so the
//     supervisor stops. It does not resurrect a subscription the provider
//     ended.
//   - a CUT (an error frame, a reset, or an EOF with no end frame) is a FAULT.
//     It is LOGGED — the consumer is TOLD rather than left believing the
//     subscription finished cleanly — and the supervisor RE-SUBSCRIBES: a NEW
//     call with a new id, no cursor, no resume state. Data missed during the
//     gap is recovered through the non-streaming request/response operations,
//     not here.
func (c *Connector) subscribeLoop(ctx context.Context, deps connector.Deps, s Subscription) {
	log := c.logger(deps)
	backoff := c.cfg.ResubscribeBackoff
	if backoff <= 0 {
		backoff = defaultResubscribeBackoff
	}
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.subscribeOnce(ctx, deps, s)
		if ctx.Err() != nil {
			// The connector is stopping: a cut here is this Stop closing the
			// subscription, not a fault, so it is not logged as one.
			return
		}
		if err == nil {
			log.Info("service connector: subscription ended",
				"service", c.cfg.Declaration.ServiceName(),
				"subscription", s.Name, "operation", s.Operation)
			return
		}
		if errors.Is(err, ErrStreamCut) {
			log.Warn("service connector: subscription cut; re-subscribing",
				"service", c.cfg.Declaration.ServiceName(),
				"subscription", s.Name, "operation", s.Operation, "err", err)
		} else {
			log.Error("service connector: subscription failed; re-subscribing",
				"service", c.cfg.Declaration.ServiceName(),
				"subscription", s.Name, "operation", s.Operation, "err", err)
		}
		// Wait before re-subscribing, so a provider that refuses every call is
		// not hammered, and Stop is honoured mid-wait.
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (c *Connector) subscribeOnce(ctx context.Context, deps connector.Deps, s Subscription) error {
	cl, err := c.live.Get()
	if err != nil {
		// Not serving (stopped): nothing to subscribe with.
		return err
	}
	seq := 0
	onChunk := func(callID, chunk string) error {
		seq++
		return c.enqueueChunk(deps, s, callID, seq, chunk)
	}
	return cl.stream(ctx, s.Operation, s.Args, onChunk)
}

// enqueueChunk turns one chunk into a thought and enqueues it (ADR 0063
// decision 4), returning an error ONLY for a shed the caller must not read past
// — which is to say, never for a shed: a queue-level refusal is logged and the
// subscription continues (see the file comment). A duplicate id is idempotency
// and is skipped silently.
//
// The thought id is deterministic from the subscription, the subscription
// call's id, and the chunk's ordinal: one call's chunk N is always the same
// thought, so a frame read twice cannot spawn a second thought. It is keyed on
// the CALL ID because there is no resumption (decision 3) — a re-subscription
// is a new call and legitimately produces new thoughts, and a cursor that
// made chunk ids stable across calls would BE the resume state the decision
// refuses.
func (c *Connector) enqueueChunk(deps connector.Deps, s Subscription, callID string, seq int, chunk string) error {
	prompt := strings.TrimSpace(s.Prompt)
	if prompt == "" {
		prompt = fmt.Sprintf("Service %s: %s", c.cfg.Declaration.ServiceName(), s.Operation)
	}
	actor := s.Principal
	if actor.IsZero() {
		ref, err := principal.New(principal.KindConnector, "service")
		if err != nil {
			return fmt.Errorf("connector/service: default service principal: %w", err)
		}
		actor = ref
	}
	now := time.Now().UTC()
	t := &thought.Thought{
		ID:     fmt.Sprintf("service-%s-%s-%d", s.Name, callID, seq),
		Prompt: prompt,
		// The subscription's hint is the only signal a chunk carries — a
		// stream chunk has no priority of its own (ADR 0035 decision 5).
		// Advisory: the triaging thought may revise it once it has seen the
		// queue.
		Priority:  connector.ResolvePriority(s.Priority),
		Context:   chunk,
		Status:    thought.ThoughtPending,
		CreatedAt: now,
		UpdatedAt: now,
		Metadata: map[string]string{
			"connector":    "service",
			"subscription": s.Name,
			"operation":    s.Operation,
			"call_id":      callID,
			"principal":    actor.String(),
		},
	}
	if err := deps.ThoughtSystem.Enqueue(t); err != nil {
		if errors.Is(err, thought.ErrDuplicateID) {
			// Idempotency, not a shed: the thought already exists, so the
			// chunk has been handled.
			return nil
		}
		// A queue-level refusal is SHED, exactly as a busy webhook's
		// rate-limited delivery is: logged and dropped, never retried and
		// never processed late. The subscription continues rather than holding
		// the whole stream hostage to one chunk.
		c.logger(deps).Warn("service connector: chunk shed (enqueue refused)",
			"service", c.cfg.Declaration.ServiceName(),
			"subscription", s.Name, "operation", s.Operation, "seq", seq, "err", err)
		return nil
	}
	return nil
}

// logger is the connector's logger, resolving Config.Log, then the Deps
// logger, then a discard handler — the same resolution Start applies.
func (c *Connector) logger(deps connector.Deps) *slog.Logger {
	if c.cfg.Log != nil {
		return c.cfg.Log
	}
	if deps.Log != nil {
		return deps.Log
	}
	return slog.New(slog.DiscardHandler)
}

// stopInbound cancels the subscription context and waits for every supervisor
// to return, so a stopped connector leaves no reader, no goroutine and no
// resume state behind (ADR 0063 decision 3/4). It is safe to call when no
// inbound half was started.
func (c *Connector) stopInbound() {
	if c.subCancel != nil {
		c.subCancel()
		c.subCancel = nil
	}
	c.subWG.Wait()
}
