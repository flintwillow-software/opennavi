package thought

import (
	"errors"
	"fmt"
)

// ── Active cancel / stop of a running turn ──────────────────────────────
//
// The portal's active-cancel gesture (ADR 0050 decision 10; operator ruling
// 2026-12-16) stops the running turn's INFERENCE rather than merely recording
// a request for the turn boundary. The queue knows which thought is running
// and owns the refusal for a thought that is not; the runtime owns the
// in-flight agent, so it supplies the abort bridge here the same way it
// supplies the steering bridge (SetSteeringRouter). The runner that aborted
// then parks the thought deliberately with its checkpoint and persists the
// partial output, leaving the thread resumable via Resume.

// ErrTurnStopUnavailable is returned when Stop targets a running thought and
// no turn stopper is registered (the runtime wires the agent abort bridge).
var ErrTurnStopUnavailable = errors.New("no turn stopper registered for running thoughts")

// TurnStopper aborts a running thought's in-flight inference. The queue invokes
// the stopper OUTSIDE q.mu — implementations must not re-enter the queue from
// within (read state via snapshots/GetThought instead). Wired by the runtime.
type TurnStopper func(thoughtID string) error

// SetTurnStopper registers (or replaces) the turn-stop bridge. Passing nil
// unregisters: Stop on a running thought is then refused with
// ErrTurnStopUnavailable.
func (q *Queue) SetTurnStopper(fn TurnStopper) {
	q.mu.Lock()
	q.turnStopper = fn
	q.mu.Unlock()
}

// Stop interrupts a running thought's turn (the portal's active-cancel / stop
// gesture). It validates that the thought is running — a pending, paused,
// awaiting, failed, or terminal thought is refused with a lifecycle error
// naming its state, never a silent no-op — and hands the id to the turn
// stopper outside q.mu.
//
// The stopper aborts the in-flight agent; the runner detects the
// user-initiated abort, snapshots the checkpoint, persists the partial
// conversation, and returns so the worker parks the thought deliberately
// (paused, resumable via Resume). Stop never marks the thought complete,
// cancelled, or failed, and it does not emit a status change of its own — the
// runner's park emits EventPaused.
func (q *Queue) Stop(id string) error {
	q.mu.Lock()
	t, _, _, ok := q.locate(id)
	if !ok {
		q.mu.Unlock()
		return fmt.Errorf("thought: stop %q: %w", id, ErrThoughtNotFound)
	}
	if t.Status != ThoughtRunning {
		status := t.Status
		q.mu.Unlock()
		return fmt.Errorf("%w: thought %s: cannot stop %s (Stop requires running)", ErrInvalidTransition, id, status)
	}
	stopper := q.turnStopper
	q.mu.Unlock()

	if stopper == nil {
		return fmt.Errorf("thought: stop %s: %w", id, ErrTurnStopUnavailable)
	}
	if err := stopper(id); err != nil {
		return fmt.Errorf("thought: stop %s: %w", id, err)
	}
	return nil
}
