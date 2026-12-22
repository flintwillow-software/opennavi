package navi

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// syncBuffer is a bytes.Buffer safe to read while the navi's workers write
// to it through the injected logger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// parkRunner parks its own thought mid-turn and then reports success — the
// triage skill's shelve idiom (a thought runs thoughts_update{status:pause}
// on itself and keeps working to the end of its turn).
type parkRunner struct {
	n *Navi
}

func (r *parkRunner) Run(_ context.Context, t *thought.Thought) error {
	// The thought parks itself: it leaves q.running while the runner is
	// still inside its turn, so runOne's turn-end EndTurn misses it.
	_ = r.n.Thoughts.PauseWithCheckpoint(t.ID, nil)
	return nil
}

// waitForLog polls until a log line satisfying want appears.
func waitForLog(t *testing.T, buf *syncBuffer, want func(string) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(buf.String(), "\n") {
			if want(line) {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; log was:\n%s", what, buf.String())
}

// TestRunnerTurnEndParkedThoughtIsBenign logs a turn-end miss at Debug, not
// Error (NAVI-712). A thought that parks itself mid-run is no longer running
// when its turn ends, so EndTurn legitimately returns ErrThoughtNotFound;
// that is a normal path, not a persistence failure, and must not raise an
// ERROR line — while the benign Debug line records what happened.
func TestRunnerTurnEndParkedThoughtIsBenign(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	r := &parkRunner{}
	n := New("turnend-park", WithRunner(r), WithWorkers(1), WithLogger(logger))
	r.n = n

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	stage(t, n, "self-parking")
	if got := waitStatus(t, n, "self-parking", string(thought.ThoughtPaused)); got.Status != thought.ThoughtPaused {
		t.Fatalf("status = %q, want paused", got.Status)
	}

	waitForLog(t, buf, func(line string) bool {
		return strings.Contains(line, "record thought turn end") && strings.Contains(line, "level=DEBUG")
	}, "the benign turn-end Debug line")

	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "level=ERROR") {
			t.Fatalf("a self-parked thought raised an ERROR line: %q", line)
		}
	}
}
