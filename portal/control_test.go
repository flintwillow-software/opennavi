package portal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the NAVI-667 gate for the portal-bound conversation gestures
// (ADR 0050 decision 10; operator ruling 2026-12-16): the explicit end of an
// awaiting conversation (Control.EndConversation) and the active-cancel / stop
// of a running turn (Control.StopTurn), authorized fail-closed through the
// portal's Authorizer.

func controlQueue(t *testing.T) *thought.Queue {
	t.Helper()
	q, err := thought.NewQueue(thought.Config{
		MaxConcurrent:  2,
		SlotExhaustion: thought.PolicyQueue,
		FlushInterval:  -1,
	}, thought.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func awaitingConv(t *testing.T, q *thought.Queue, id string) {
	t.Helper()
	if err := q.Enqueue(&thought.Thought{
		ID: id, Prompt: "conversation " + id, Priority: 4,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	if err := q.EndTurn(id, "first answer"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
}

func startedControl(t *testing.T, q thought.ThoughtSystem, auth Authorizer) *Control {
	t.Helper()
	c := NewControl(auth)
	if err := c.Start(context.Background(), Deps{ThoughtSystem: q}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return c
}

var operatorActor = Actor{Who: principal.MustParse("user:operator")}

// TestControlEndConversationClosesAwaiting: the portal-bound explicit end
// completes an awaiting conversation (never cancelled), stamps closed_by, and
// emits EventCompleted with the closed detail; a non-awaiting thought is
// rejected with the queue's lifecycle error and stays unchanged.
func TestControlEndConversationClosesAwaiting(t *testing.T) {
	q := controlQueue(t)
	awaitingConv(t, q, "conv")

	var events []thought.Event
	q.OnEvent(func(ev thought.Event) { events = append(events, ev) })

	c := startedControl(t, q, AllowAll())
	if err := c.EndConversation(operatorActor, "conv"); err != nil {
		t.Fatalf("EndConversation: %v", err)
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != thought.ThoughtComplete {
		t.Fatalf("status after end = %q, want complete", got.Status)
	}
	if got.Metadata[thought.MetadataClosedBy] != "portal" {
		t.Fatalf("closed_by = %q, want portal", got.Metadata[thought.MetadataClosedBy])
	}
	completed := false
	for _, ev := range events {
		if ev.Kind == thought.EventCompleted && ev.ThoughtID == "conv" && ev.Detail == thought.DetailClosed {
			completed = true
		}
	}
	if !completed {
		t.Fatalf("no EventCompleted(closed) emitted for the end; events=%v", events)
	}

	// Non-awaiting (pending) is refused: the explicit end applies only to
	// awaiting_input, never tears down running/pending work.
	if err := q.Enqueue(&thought.Thought{
		ID: "p", Prompt: "pending", Priority: 4,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatal(err)
	}
	err = c.EndConversation(operatorActor, "p")
	if !errors.Is(err, thought.ErrInvalidTransition) {
		t.Fatalf("EndConversation(pending) = %v, want ErrInvalidTransition", err)
	}
	if got, _ := q.GetThought("p"); got.Status != thought.ThoughtPending {
		t.Fatalf("pending thought mutated by refused end: %q", got.Status)
	}

	if err := c.EndConversation(operatorActor, "ghost"); !errors.Is(err, thought.ErrThoughtNotFound) {
		t.Fatalf("EndConversation(unknown) = %v, want ErrThoughtNotFound", err)
	}
}

// TestControlEndConversationRequiresAuthorization: the end is fail-closed — no
// authorizer refuses, a refusing authorizer refuses, and neither mutates the
// thought; a permitting authorizer is asked about ActionEnd for the verified
// actor and the close proceeds.
func TestControlEndConversationRequiresAuthorization(t *testing.T) {
	q := controlQueue(t)
	awaitingConv(t, q, "conv")

	closed := startedControl(t, q, nil)
	if err := closed.EndConversation(operatorActor, "conv"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("EndConversation with nil authorizer = %v, want ErrUnauthorized", err)
	}
	if got, _ := q.GetThought("conv"); got.Status != thought.ThoughtAwaitingInput {
		t.Fatalf("unauthorized end mutated the thought: %q", got.Status)
	}

	var sawAction Action
	denying := NewControl(AuthorizerFunc(func(action Action, actor Actor) error {
		sawAction = action
		if actor.Who != operatorActor.Who {
			t.Errorf("authorizer saw actor %v, want %v", actor.Who, operatorActor.Who)
		}
		return ErrUnauthorized
	}))
	if err := denying.Start(context.Background(), Deps{ThoughtSystem: q}); err != nil {
		t.Fatal(err)
	}
	if err := denying.EndConversation(operatorActor, "conv"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("EndConversation with denying authorizer = %v, want ErrUnauthorized", err)
	}
	if sawAction != ActionEnd {
		t.Errorf("authorizer asked about %q, want %q", sawAction, ActionEnd)
	}
	if got, _ := q.GetThought("conv"); got.Status != thought.ThoughtAwaitingInput {
		t.Fatalf("denied end mutated the thought: %q", got.Status)
	}

	// A thought system without the close capability is refused loudly rather
	// than failing silently (stubTS is the plain ThoughtSystem surface).
	plain := NewControl(AllowAll())
	if err := plain.Start(context.Background(), Deps{ThoughtSystem: &stubTS{}}); err != nil {
		t.Fatal(err)
	}
	if err := plain.EndConversation(operatorActor, "conv"); err == nil || !strings.Contains(err.Error(), "cannot close") {
		t.Fatalf("EndConversation on a plain ThoughtSystem = %v, want a capability refusal", err)
	}
}

// TestControlStopTurnStopsRunningThought: the active-cancel gesture is
// authorized (fail-closed, ActionStop), reaches the queue's Stop, and refuses
// a thought that is not running or a thought system with no stop capability.
func TestControlStopTurnStopsRunningThought(t *testing.T) {
	q := controlQueue(t)
	if err := q.Enqueue(&thought.Thought{
		ID: "conv", Prompt: "chat", Priority: 4,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	var stopped []string
	q.SetTurnStopper(func(id string) error {
		stopped = append(stopped, id)
		return nil
	})

	// Fail-closed without an authorizer.
	closed := startedControl(t, q, nil)
	if err := closed.StopTurn(operatorActor, "conv"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("StopTurn with nil authorizer = %v, want ErrUnauthorized", err)
	}
	if len(stopped) != 0 {
		t.Fatalf("unauthorized stop reached the stopper: %v", stopped)
	}

	// The action the authorizer sees is ActionStop, for the verified actor.
	var sawAction Action
	deny := NewControl(AuthorizerFunc(func(action Action, actor Actor) error {
		sawAction = action
		if actor.Who != operatorActor.Who {
			t.Errorf("authorizer saw actor %v, want %v", actor.Who, operatorActor.Who)
		}
		return ErrUnauthorized
	}))
	if err := deny.Start(context.Background(), Deps{ThoughtSystem: q}); err != nil {
		t.Fatal(err)
	}
	if err := deny.StopTurn(operatorActor, "conv"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("StopTurn with denying authorizer = %v, want ErrUnauthorized", err)
	}
	if sawAction != ActionStop {
		t.Errorf("authorizer asked about %q, want %q", sawAction, ActionStop)
	}
	if len(stopped) != 0 {
		t.Fatalf("denied stop reached the stopper: %v", stopped)
	}

	// Permitted: the stopper is invoked for the running thought.
	c := startedControl(t, q, AllowAll())
	if err := c.StopTurn(operatorActor, "conv"); err != nil {
		t.Fatalf("StopTurn: %v", err)
	}
	if len(stopped) != 1 || stopped[0] != "conv" {
		t.Fatalf("stopper saw %v, want [conv]", stopped)
	}

	// A thought that is not running is refused by the queue (clear error).
	if err := q.Enqueue(&thought.Thought{ID: "p", Prompt: "pending", Priority: 4}); err != nil {
		t.Fatal(err)
	}
	if err := c.StopTurn(operatorActor, "p"); !errors.Is(err, thought.ErrInvalidTransition) {
		t.Fatalf("StopTurn(pending) = %v, want ErrInvalidTransition", err)
	}
	if len(stopped) != 1 {
		t.Fatalf("stopper called for a non-running thought: %v", stopped)
	}

	// A plain ThoughtSystem cannot stop a turn; refused loudly.
	plain := NewControl(AllowAll())
	if err := plain.Start(context.Background(), Deps{ThoughtSystem: &stubTS{}}); err != nil {
		t.Fatal(err)
	}
	if err := plain.StopTurn(operatorActor, "conv"); err == nil || !strings.Contains(err.Error(), "cannot stop") {
		t.Fatalf("StopTurn on a plain ThoughtSystem = %v, want a capability refusal", err)
	}
}
