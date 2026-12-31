package navi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/internal/bridge"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/thought"
)

// Runner executes one thought to a terminal state. It is a seam: the
// shipped AgentRunner runs a real agent loop with a mode-selected tool
// surface; tests inject their own.
//
// A Runner returns nil for success and an error for a failed thought —
// the navi records the terminal state, so a Runner never needs to know
// how the queue represents success or failure.
type Runner interface {
	Run(ctx context.Context, t *thought.Thought) error
}

// WithRunner replaces the default runner. Tests inject one.
func WithRunner(r Runner) Option {
	return func(n *Navi) {
		if r != nil {
			n.runner = r
		}
	}
}

// WithWorkers sets how many thoughts may execute concurrently. The queue's
// own slot policy is the real limiter; extra workers simply find nothing
// claimable.
func WithWorkers(count int) Option {
	return func(n *Navi) {
		if count > 0 {
			n.workers = count
		}
	}
}

// checkpointPrefix is the self-describing magic for the checkpoint blob
// format. The queue treats the blob as opaque; only the runner can detect
// a stale format. It matches the retired daemon runner's format, so
// checkpoints written before the daemon path was removed stay readable.
const checkpointPrefix = "navicp1:"

// errTurnStopped is returned by AgentRunner.Run when the running turn was
// aborted by a user stop (the portal's active-cancel gesture, ADR 0050
// decision 10) rather than by a shutdown context cancellation. The worker
// parks the thought deliberately with the checkpoint the runner snapshotted,
// leaving it paused and resumable rather than failed or complete.
var errTurnStopped = errors.New("navi: thought turn stopped")

// AgentRunner is the real runner: one agent per thought, running the
// agent loop with a tool surface resolved from the thought's mode
// (ADR 0007) and the navi's compiled permission ceiling (ADR 0006).
//
// Checkpoint-on-park: on ctx cancellation or a user stop it snapshots the
// in-flight conversation into the thought's Checkpoint so a later restore
// resumes mid-conversation rather than restarting. Provider resolution is
// per-thought (ADR 0009): an unknown provider fails the thought loudly.
type AgentRunner struct {
	navi *Navi
	log  *slog.Logger
}

// Run executes one thought to completion.
//
// Outcomes:
//   - nil → the worker ends the turn with t.Result (Complete, or EndTurn
//     for a conversation)
//   - user stop → snapshot Checkpoint, persist the partial conversation,
//     and return the stop sentinel; the worker parks the thought paused
//   - ctx cancelled → snapshot Checkpoint and return ctx.Err(); the
//     worker parks the thought (park-not-kill)
//   - any other error → the worker marks the thought failed
func (r *AgentRunner) Run(ctx context.Context, t *thought.Thought) error {
	sel, err := r.navi.resolveForMode(t)
	if err != nil {
		// An unknown provider/mode fails THIS thought, loudly (ADR 0009).
		return err
	}

	// The thought carries the context it was created with (ADR 0013 decision
	// 2): the runner consumes it rather than rebuilding it per turn.
	a := agent.NewAgent(agent.AgentConfig{
		Provider:     sel.provider.Name(),
		Model:        sel.model,
		SystemPrompt: t.Assembled,
		// The budget for THIS thought's model (NAVI-721): the explicit
		// WithThoughtBudget when set, else the window derived for the model
		// the thought resolved to — a per-thought model override brings its
		// own window with it.
		ContextBudget: r.navi.thoughtContextBudget(sel),
		// The round-trip cap (NAVI-662). 0 means the agent's own default; the
		// loop reports remaining turns to the model during the last quarter of
		// them, so this is a handoff cue rather than an invisible wall.
		MaxTurns: r.navi.maxTurns,
		// The same counter the memory budgets and assembly truncation use, so
		// the deferral notice fires at the right size (ADR 0039 decision 3).
		CountText: r.navi.countTokens,
		// Per-model request options (ADR 0034) travel with the selection:
		// they belong to the model actually chosen, so a thought that
		// overrode the model carries that model's options, not the
		// default's.
		Routing:   toAgentRouting(sel.options.Routing),
		Reasoning: toAgentReasoning(sel.options.Reasoning),
	})
	a.Provider = agent.NewProviderAdapter(sel.provider, sel.provider.Name())

	// Registry-first tool surface: the executor is rebuilt from the
	// registry's active set through tool/bridge, narrowed by the
	// thought's mode and the compiled ceiling. This replaces the builtins
	// NewAgent seeded, so the LLM-facing list is exactly the permitted
	// surface.
	if err := r.navi.bindTools(a, t); err != nil {
		return fmt.Errorf("navi: thought %s: %w", t.ID, err)
	}

	// Steering bridge: register the in-flight agent so a
	// message routed to this thought mid-run is injected at the turn
	// boundary. Unregistered when the run returns.
	unregister := r.navi.inflight.track(t.ID, a)
	defer unregister()

	// Observation (NAVI-352): forward the agent's events into the navi's
	// bounded observation fanout, tagged with the thought id. Subscribers
	// are bounded and asynchronous, so this never slows the run. The same
	// events feed the object surface's live path (ADR 0017 decision 6):
	// streaming content becomes an append on the thought's transcript.
	unsubscribe := a.Subscribe(func(ev agent.AgentEvent) {
		r.navi.observation.Publish(agentObservation(t.ID, ev))
		r.navi.objects.observeAgent(t.ID, ev)
	}, false)
	defer unsubscribe()

	// Crash recovery / resume: restore a checkpoint if present and
	// restorable; a stale/corrupt checkpoint degrades to a fresh run
	// rather than wedging the thought.
	if len(t.Checkpoint) > 0 {
		msgs, derr := decodeCheckpoint(t.Checkpoint)
		if derr != nil {
			t.Checkpoint = nil
		} else if lerr := a.LoadState(&agent.AgentState{Status: agent.StatusIdle, Messages: msgs}); lerr != nil {
			t.Checkpoint = nil
		}
	}

	// Bridge the navi ctx to the agent: the agent derives its own context
	// internally, so Abort is the only interrupt path.
	go func() {
		select {
		case <-ctx.Done():
			a.Abort()
		case <-a.Done():
		}
	}()

	if err := a.Prompt(userPrompt(t), nil); err != nil {
		return fmt.Errorf("navi: prompt thought %s: %w", t.ID, err)
	}
	a.WaitForIdle()

	// An interrupted run snapshots its checkpoint and persists what it had
	// generated so far. Two things interrupt it, and they land differently: a
	// user stop (the portal's active-cancel gesture) parks the thought
	// deliberately so Resume continues the thread, while a run-wide ctx
	// cancellation is shutdown and the worker parks it as before. Either way
	// the partial conversation is written to the thought's transcript.
	stopped := r.navi.inflight.isStopped(t.ID)
	if stopped || ctx.Err() != nil {
		if blob, cerr := encodeCheckpoint(a.State().Clone().Messages); cerr == nil {
			t.Checkpoint = blob
		}
		if perr := r.navi.persistConversation(t, a.State().Clone().Messages); perr != nil {
			r.log.Error("persist interrupted thought", "thought", t.ID, "err", perr)
		}
		if stopped {
			return errTurnStopped
		}
		return ctx.Err()
	}

	st := a.State()
	if st.Status == agent.StatusError && st.Error != nil {
		return st.Error
	}
	// The completion message rides the thought, so the queue itself can
	// answer "what did this produce?" without going to the transcript.
	t.Result = lastAssistantContent(st.Messages)
	return r.navi.persistConversation(t, st.Clone().Messages)
}

// resolveForMode resolves the provider/model for one thought, letting the
// thought's mode pin a model when the thought itself names none (ADR
// 0007 composes with ADR 0009: mode default, per-thought override wins).
func (n *Navi) resolveForMode(t *thought.Thought) (modelSelection, error) {
	if t.Mode == "" || t.Model != "" {
		return n.resolveFor(t)
	}
	m, ok := n.Modes.Get(t.Mode)
	if !ok {
		return modelSelection{}, fmt.Errorf("%w: thought %s: unknown mode %q",
			ErrInvalid, t.ID, t.Mode)
	}
	if m.Model == "" {
		return n.resolveFor(t)
	}
	clone := *t
	clone.Model = m.Model
	return n.resolveFor(&clone)
}

// toAgentRouting converts a declared routing to the agent-side value
// (ADR 0034), or nil when the model declares none.
func toAgentRouting(r *model.Routing) *agent.Routing {
	if r == nil {
		return nil
	}
	return &agent.Routing{
		Only:              r.Only,
		Order:             r.Order,
		Ignore:            r.Ignore,
		AllowFallbacks:    r.AllowFallbacks,
		RequireParameters: r.RequireParameters,
		Quantizations:     r.Quantizations,
		Sort:              r.Sort,
	}
}

// toAgentReasoning converts a declared reasoning request to the agent-side
// value (ADR 0034), or nil when none is declared.
func toAgentReasoning(r *model.Reasoning) *agent.Reasoning {
	if r == nil {
		return nil
	}
	return &agent.Reasoning{Effort: r.Effort}
}

// joinBlocks joins two context blocks, tolerating either being empty.
func joinBlocks(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

// userPrompt builds the user turn for a thought: its prompt plus the
// context accumulated through steering/routing.
func userPrompt(t *thought.Thought) string {
	body := t.Prompt
	if t.Context != "" {
		body += "\n\n" + t.Context
	}
	// A resumed thought is never contextless (ADR 0035 decision 3): the park
	// wrote a handoff note — the thought's own, or the runtime's mechanical
	// floor — and it is surfaced here, delimited from Context so "what I was
	// told" is not confused with "what the previous run concluded". It is
	// written at park time, not resume time, because the running state is gone
	// by resume.
	if t.HandoffNote != "" {
		body += "\n\n--- handoff from the previous run (it was interrupted) ---\n" + t.HandoffNote
	}
	// A thought whose first step split it into children runs as the plan's
	// head (ADR 0052 decision 1): tell it what it heads so it writes the
	// handoff and completes rather than duplicating the children's work. The
	// children are locked behind this thought by their implicit creator edge
	// (ADR 0052 decision 7), so they run only after it completes.
	if ids := t.Metadata[thought.MetadataPlanChildren]; ids != "" {
		body += "\n\n--- plan head (runtime) ---\nThis thought is the head of a plan: before it started, the runtime queued its children (" + ids + "). They wait for this thought to complete and then run. Finish this unit, write the handoff with stm_write, and complete — do not duplicate the children's work."
	}
	return body
}

// bindTools rebuilds the agent's executor from the registry's active set
// via tool/bridge, narrowed by the thought's mode and the compiled
// ceiling. The registry stays authoritative for metadata, validation, and
// dispatch; the executor only carries the resolved surface and timeout
// envelopes.
func (n *Navi) bindTools(a *agent.Agent, t *thought.Thought) error {
	if n.registry == nil {
		return fmt.Errorf("tool registry is not assembled")
	}
	opts, err := n.bindOptions(t)
	if err != nil {
		return err
	}
	// Per-call authorization (ADR 0022 decision 5): every tool call is checked
	// as the thought's originating principal, so a principal cannot launder an
	// action through the agent.
	opts.Authorize = n.toolAuthorize(t)
	ex := agent.NewToolExecutor("parallel", 4)
	if _, err := bridge.Bind(ex, n.registry, opts); err != nil {
		return fmt.Errorf("bind tools: %w", err)
	}
	a.Executor = ex
	return nil
}

// lastAssistantContent returns the final visible assistant reply — the
// thought's completion message.
func lastAssistantContent(msgs []agent.AgentMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == agent.RoleAssistant && msgs[i].Content != "" {
			return msgs[i].Content
		}
	}
	return ""
}

// agentObservation normalizes a per-thought agent event onto the public
// observation stream (NAVI-352): the neutral event carries a bounded
// human-short detail, never the raw conversation.
func agentObservation(thoughtID string, ev agent.AgentEvent) portal.Event {
	out := portal.Event{
		Category:      portal.CategoryAgent,
		Kind:          string(ev.Type),
		ThoughtID:     thoughtID,
		Detail:        agentDetail(ev),
		Turn:          ev.Turn,
		MaxTurns:      ev.MaxTurns,
		ContextBudget: ev.ContextBudget,
		At:            time.Now().UTC(),
	}
	// Usage rides message_end when the provider reported it (NAVI-703).
	if ev.Usage != nil {
		out.Usage = &portal.Usage{
			InputTokens:  ev.Usage.InputTokens,
			OutputTokens: ev.Usage.OutputTokens,
		}
	}
	return out
}

// agentDetail summarizes an agent event for the stream (bounded length;
// never raw credentials). A content delta is a FRAGMENT — its whitespace is
// preserved so a consumer that concatenates deltas joins words correctly
// (NAVI-380). A tool result reports the tool's OUTPUT, not its input.
func agentDetail(ev agent.AgentEvent) string {
	if ev.Tool != nil {
		if ev.Type == agent.AgentEventToolResult || ev.Tool.Result != "" {
			out := strings.TrimSpace(ev.Tool.Result)
			if ev.Tool.IsError {
				out = "error: " + out
			}
			return clip(out, 256)
		}
		input := string(ev.Tool.Input)
		if len(input) > 120 {
			input = input[:120] + "…"
		}
		return strings.TrimSpace(ev.Tool.Name + " " + input)
	}
	if ev.Message != nil {
		// A content or reasoning delta is a FRAGMENT: its whitespace is
		// preserved so a consumer that concatenates deltas joins words
		// correctly (NAVI-380). The reasoning delta behaves the same way
		// (NAVI-590).
		if ev.Type == agent.AgentEventContentDelta || ev.Type == agent.AgentEventReasoningDelta {
			return clip(ev.Message.Content, 256)
		}
		return clip(strings.TrimSpace(ev.Message.Content), 256)
	}
	if ev.Error != nil {
		return ev.Error.Error()
	}
	return ""
}

// clip bounds a detail string, appending an ellipsis when it truncates.
func clip(s string, limit int) string {
	if len(s) > limit {
		return s[:limit] + "…"
	}
	return s
}

// ── checkpoint codec (versioned, self-describing) ───────────────────────

func encodeCheckpoint(messages []agent.AgentMessage) ([]byte, error) {
	payload, err := json.Marshal(messages)
	if err != nil {
		return nil, fmt.Errorf("navi: encode checkpoint: %w", err)
	}
	out := make([]byte, 0, len(checkpointPrefix)+len(payload))
	out = append(out, checkpointPrefix...)
	return append(out, payload...), nil
}

func decodeCheckpoint(blob []byte) ([]agent.AgentMessage, error) {
	if !strings.HasPrefix(string(blob), checkpointPrefix) {
		return nil, fmt.Errorf("navi: checkpoint: unrecognized format")
	}
	payload := strings.TrimPrefix(string(blob), checkpointPrefix)
	var msgs []agent.AgentMessage
	if err := json.Unmarshal([]byte(payload), &msgs); err != nil {
		return nil, fmt.Errorf("navi: decode checkpoint payload: %w", err)
	}
	return msgs, nil
}

// ── transcript persistence ──────────────────────────────────────────────

// persistConversation records the agent conversation as the thought's
// transcript. A thought is the persistence aggregate (ADR 0011 decision
// 8): its transcript is keyed by thought id and written through the
// thought/transcript view, never through a session handle. The write is
// asynchronous (NAVI-374): it is staged on the datastore's ordered writer,
// so a slow backend cannot block the run, and a hard kill may lose the
// unflushed tail. A navi that declares no datastore keeps no history, so
// this is a no-op.
func (n *Navi) persistConversation(t *thought.Thought, msgs []agent.AgentMessage) error {
	if n.transcripts == nil {
		return nil
	}
	entries := make([]datastore.Entry, 0, len(msgs)+1)
	if t.Assembled != "" {
		// The assembled context is the thought's first transcript entry
		// (index 0, ADR 0013 decision 3), so it is readable through the same
		// contract as the rest of the transcript.
		entries = append(entries, datastore.NewEntry(datastore.RoleSystem, t.Assembled))
	}
	for _, m := range msgs {
		content := m.Content
		if m.Role == agent.RoleTool && m.ToolResult != "" {
			content = m.ToolResult
		}
		if content == "" && len(m.ToolCalls) == 0 {
			continue
		}
		e := datastore.NewEntry(datastore.Role(strings.ToLower(m.Role.String())), content)
		switch {
		case len(m.ToolCalls) > 0:
			e.ToolCallID = m.ToolCalls[0].ToolCallID
			e.ToolName = m.ToolCalls[0].Name
			e.ToolInput = append(json.RawMessage(nil), m.ToolCalls[0].Arguments...)
		case m.ToolCallID != "":
			e.ToolCallID = m.ToolCallID
		}
		entries = append(entries, e)
	}
	n.Datastores.Handle().SubmitTranscript(t.ID, entries)
	return nil
}

// ── execution pool ──────────────────────────────────────────────────────

// dispatch wakes workers when work may be claimable. It is
// level-triggered through a one-slot channel: a signal that arrives while
// a worker is busy is dropped, but the worker re-drains the queue before
// sleeping, so no wakeup is lost.
type dispatch struct{ wake chan struct{} }

func newDispatch() *dispatch { return &dispatch{wake: make(chan struct{}, 1)} }

func (d *dispatch) signal() {
	select {
	case d.wake <- struct{}{}:
	default: // a wakeup is already pending
	}
}

// startWorkers runs the execution pool until ctx is cancelled.
func (n *Navi) startWorkers(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup
	for i := 0; i < n.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.workLoop(ctx)
		}()
	}
	return &wg
}

func (n *Navi) workLoop(ctx context.Context) {
	for {
		// Drain everything claimable before sleeping: one wakeup may
		// cover several thoughts, and Dequeue returns false both for
		// "empty" and "no slot free".
		for {
			// A cancelled worker stops claiming (NAVI-727): once the run's
			// ctx is done a shutdown is in progress, and claiming another
			// thought would only park it immediately in runOne's
			// ctx-cancel branch — a restart must not drain the entire
			// claimable queue into seats the new process then has to
			// unpark. Only a claim already in flight parks.
			if ctx.Err() != nil {
				return
			}
			t, ok := n.Thoughts.Dequeue()
			if !ok {
				break
			}
			n.runOne(ctx, t)
		}
		select {
		case <-ctx.Done():
			return
		case <-n.dispatch.wake:
		}
	}
}

// runOne executes a thought and records its terminal state.
func (n *Navi) runOne(ctx context.Context, t *thought.Thought) {
	// Planning is the thought's first step inside the thought (ADR 0052
	// decision 1): a deterministic heuristic over the prompt, gated against
	// the requesting principal's compiled policy and mode per child, run
	// before the model does any work. It makes no provider call.
	if ctx.Err() == nil {
		n.planFirstStep(t)
	}
	err := n.runner.Run(ctx, t)
	if err == nil {
		// EndTurn is the turn-end decision (ADR 0050 decision 5): a
		// one-shot thought completes exactly as before, while a
		// conversation either auto-continues to pending when input
		// arrived mid-turn or rests in awaiting_input with no slot held.
		if cerr := n.Thoughts.EndTurn(t.ID, t.Result); cerr != nil {
			// A thought that parked itself mid-run (status=pause) is no
			// longer running, so EndTurn's findRunning fails with
			// ErrThoughtNotFound. ONLY that error is the benign end of a
			// self-park (shelving, a budget pivot) — the thought's own
			// state change is the record of what happened (NAVI-712). Any
			// other EndTurn error is a genuine failure and stays an ERROR
			// — a store write error must not be hidden by a coincidental
			// paused state. When the park was deliberate and left
			// dependents behind, that is the NAVI-723 mis-park and the
			// stranded chain is surfaced here (NAVI-709 is the structural
			// fix).
			if errors.Is(cerr, thought.ErrThoughtNotFound) {
				if p, deps := n.selfPark(t.ID); p != nil {
					n.log.Debug("thought parked itself mid-run",
						"thought", t.ID, "park_reason", string(p.ParkReason), "blocked", strings.Join(deps, ","))
					if p.ParkReason == thought.ParkDeliberate && len(deps) > 0 {
						n.log.Warn("thought parked with blocked dependents",
							"thought", t.ID, "park_reason", string(p.ParkReason), "blocked", strings.Join(deps, ","))
					}
					return
				}
			}
			n.log.Error("record thought turn end", "thought", t.ID, "err", cerr)
		}
		return
	}

	// A user stop (the portal's active-cancel gesture) parks the thought
	// deliberately — paused, never complete/cancelled/failed — carrying the
	// checkpoint the runner snapshotted and the partial transcript it
	// persisted, so Resume continues the conversation rather than restarting.
	if errors.Is(err, errTurnStopped) {
		if perr := n.Thoughts.PauseWithCheckpoint(t.ID, t.Checkpoint); perr != nil {
			n.log.Error("park stopped thought", "thought", t.ID, "err", perr)
		}
		return
	}

	// Cancellation is shutdown, not failure: park the thought so it
	// resumes rather than being marked failed, carrying the checkpoint the
	// runner snapshotted so resume continues rather than restarts. This is
	// the park-not-kill promise the queue already keeps for the runtime.
	//
	// The park is stamped ParkInterrupted (NAVI-727): the process that
	// parks a thought here is going away, so this is not a decision anyone
	// made and the next process resumes it (reconcile turns an interrupted
	// park back to pending). A deliberate park — the active-stop path
	// above, a shelf, an operator pause — stays paused across a restart.
	if ctx.Err() != nil {
		if perr := n.Thoughts.ParkWithHandoff(t.ID, t.Checkpoint, thought.ParkInterrupted); perr != nil {
			n.log.Error("park interrupted thought", "thought", t.ID, "err", perr)
		}
		return
	}

	n.log.Error("thought failed", "thought", t.ID, "err", err)
	if ferr := n.Thoughts.Fail(t.ID, err.Error()); ferr != nil {
		n.log.Error("record thought failure", "thought", t.ID, "err", ferr)
	}
}

// selfPark reports a thought that a successful run left parked — the model
// called thoughts_update with status pause on itself mid-run rather than
// finishing with complete (a shelf, or a budget pivot). It returns the parked
// thought and the ids of the thoughts waiting on it. A nil thought means the
// run did not end in a park, so the caller reports the EndTurn error as a
// genuine persistence failure (NAVI-712).
//
// A parked thought never completes, so anything depending on it is blocked
// forever (NAVI-709); when the park was deliberate and left dependents behind
// (NAVI-723) the caller warns, naming them.
func (n *Navi) selfPark(id string) (*thought.Thought, []string) {
	p, err := n.Thoughts.GetThought(id)
	if err != nil || p.Status != thought.ThoughtPaused {
		return nil, nil
	}
	return p, n.Thoughts.PendingDependents(id)
}

// watchForWork wakes the execution pool whenever the thought system
// reports activity — enqueue, resume, retry, a freed slot, or a deferred
// thought whose DeferUntil has passed (EventDeferDue, NAVI-755).
func (n *Navi) watchForWork() {
	n.Thoughts.OnEvent(func(thought.Event) { n.dispatch.signal() })
}
