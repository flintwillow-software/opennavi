package navi

import (
	"fmt"
	"sync"

	"github.com/flintwillow-software/opennavi/internal/agent"
)

// inFlightAgents tracks a running thought's agent for the steering bridge
// RouteMessage's running path resolves the thought's agent and
// injects the message at the turn boundary, and for the active-cancel/stop
// gesture (ADR 0050 decision 10) that aborts the agent's inference. The runner
// registers each thought's agent on run start and unregisters it when the run
// returns, so a message or stop routed outside the run window rejects rather
// than vanishing.
//
// This replaces the retired daemon path's tracker; it keeps the same
// routing semantics under the composition root.
type inFlightAgents struct {
	mu      sync.RWMutex
	agents  map[string]*agent.Agent
	stopped map[string]bool // thoughts whose current run was aborted by a user stop
}

func newInFlightAgents() *inFlightAgents {
	return &inFlightAgents{
		agents:  make(map[string]*agent.Agent),
		stopped: make(map[string]bool),
	}
}

// track registers a's agent for thoughtID and returns the unregister
// function the runner defers. A fresh run clears any stale stop mark.
func (t *inFlightAgents) track(thoughtID string, a *agent.Agent) (unregister func()) {
	t.mu.Lock()
	t.agents[thoughtID] = a
	delete(t.stopped, thoughtID)
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		delete(t.agents, thoughtID)
		delete(t.stopped, thoughtID)
		t.mu.Unlock()
	}
}

// steer injects msg into the running thought's agent. It is the
// SteeringRouter the queue calls; an unknown thought means the run has
// finished (or has not started), a clear error rather than a silent drop.
func (t *inFlightAgents) steer(thoughtID, msg string) error {
	t.mu.RLock()
	a, ok := t.agents[thoughtID]
	t.mu.RUnlock()
	if !ok {
		return fmt.Errorf("thought %s has no in-flight agent (already finished or not yet started)", thoughtID)
	}
	a.Steer(msg)
	return nil
}

// abort stops the running thought's inference and records that this run was
// stopped BY THE USER, so the runner can distinguish the active-cancel gesture
// from a run-wide shutdown cancellation (which also cancels ctx and aborts the
// agent). It is the TurnStopper the queue calls; an unknown thought means the
// run has finished (or has not started), a clear error rather than a silent
// drop.
func (t *inFlightAgents) abort(thoughtID string) error {
	t.mu.Lock()
	a, ok := t.agents[thoughtID]
	if !ok {
		t.mu.Unlock()
		return fmt.Errorf("thought %s has no in-flight agent (already finished or not yet started)", thoughtID)
	}
	t.stopped[thoughtID] = true
	t.mu.Unlock()
	a.Abort()
	return nil
}

// isStopped reports whether thoughtID's current run was aborted by a user
// stop, so the runner parks it deliberately instead of treating the return as
// a shutdown interruption.
func (t *inFlightAgents) isStopped(thoughtID string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.stopped[thoughtID]
}
