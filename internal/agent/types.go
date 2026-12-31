package agent

import "encoding/json"

// ── Role ─────────────────────────────────────────────────────────────────

// Role identifies the author of an AgentMessage.
type Role int

const (
	RoleUser Role = iota
	RoleAssistant
	RoleTool
	RoleSystem
)

// String returns the LLM-facing role name.
func (r Role) String() string {
	switch r {
	case RoleAssistant:
		return "assistant"
	case RoleTool:
		return "tool"
	case RoleSystem:
		return "system"
	default:
		return "user"
	}
}

// ── Status ───────────────────────────────────────────────────────────────

// AgentStatus tracks the agent's execution state.
type AgentStatus string

const (
	StatusIdle    AgentStatus = "idle"
	StatusRunning AgentStatus = "running"
	StatusPaused  AgentStatus = "paused"
	StatusError   AgentStatus = "error"
)

// ── Event Types ──────────────────────────────────────────────────────────

// AgentEventType enumerates the kinds of events the agent can emit.
type AgentEventType string

const (
	AgentEventStart        AgentEventType = "agent_start"
	AgentEventTurnStart    AgentEventType = "turn_start"
	AgentEventMessageStart AgentEventType = "message_start"
	AgentEventMessageEnd   AgentEventType = "message_end"
	AgentEventContentDelta AgentEventType = "content_delta"
	// AgentEventReasoningDelta is a fragment of the model's reasoning
	// content (ADR 0038 decision 9, NAVI-590): a distinct kind rather than a
	// flag on content_delta, so a reader that switches on the kind renders it
	// in its own role.
	AgentEventReasoningDelta AgentEventType = "agent_reasoning_delta"
	AgentEventToolCall       AgentEventType = "tool_call"
	AgentEventToolResult     AgentEventType = "tool_result"
	AgentEventAbort          AgentEventType = "agent_abort"
	AgentEventTurnEnd        AgentEventType = "turn_end"
	AgentEventError          AgentEventType = "error"
	AgentEventEnd            AgentEventType = "agent_end"
)

// Stream event types emitted by providers on the Event channel.
const (
	EventMessageStart = "message_start"
	EventContentDelta = "content_delta"
	// EventReasoningDelta is a reasoning fragment from the provider stream.
	EventReasoningDelta = "reasoning_delta"
	EventToolCall       = "tool_call"
	EventMessageEnd     = "message_end"
	EventError          = "error"
	EventStop           = "stop"
)

// ── Queue Modes ──────────────────────────────────────────────────────────

// QueueMode controls how steering messages are queued.
type QueueMode string

const (
	QueueModeOneAtATime QueueMode = "one-at-a-time" // replace last queued message
	QueueModeAll        QueueMode = "all"           // queue all messages
)

// ── Core Data Types ──────────────────────────────────────────────────────

// AgentMessage represents a single message in the agent's state.
type AgentMessage struct {
	Role        Role       `json:"role"`
	Content     string     `json:"content"`
	ToolCalls   []ToolCall `json:"tool_calls,omitempty"`
	ToolResult  string     `json:"tool_result,omitempty"`
	ToolCallID  string     `json:"tool_call_id,omitempty"`
	IsStreaming bool       `json:"is_streaming,omitempty"`
}

// ToolCall represents a call to a tool during agent execution.
type ToolCall struct {
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// AgentTool describes a tool available to the LLM.
type AgentTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// AgentConfig holds the configuration for an agent.
// Routing is the per-model upstream routing carried from the navi's model
// declaration to the provider request (ADR 0034).
type Routing struct {
	Only              []string
	Order             []string
	Ignore            []string
	AllowFallbacks    *bool
	RequireParameters *bool
	Quantizations     []string
	Sort              string
}

// Reasoning is the per-model reasoning request carried from the navi's model
// declaration to the provider request (ADR 0034).
type Reasoning struct {
	// Effort is the reasoning level to request; empty sends nothing.
	Effort string
}

type AgentConfig struct {
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
	Thinking    bool    `json:"thinking"`
	// Routing selects the upstream vendor that serves the request
	// (OpenRouter's `provider` object, ADR 0034). Nil sends nothing.
	Routing *Routing `json:"routing,omitempty"`
	// Reasoning requests the model's extended reasoning, or its absence
	// (ADR 0034). Nil sends nothing.
	Reasoning      *Reasoning  `json:"reasoning,omitempty"`
	Tools          []AgentTool `json:"tools,omitempty"`
	ToolPlugins    []string    `json:"tool_plugins,omitempty"`
	QueueMode      QueueMode   `json:"queue_mode,omitempty"`
	ContextFiles   []string    `json:"context_files,omitempty"`
	SystemPrompt   string      `json:"system_prompt,omitempty"`
	CacheRetention int         `json:"cache_retention,omitempty"`
	WorkDir        string      `json:"work_dir,omitempty"`
	// MaxTurns caps provider round-trips within one run (think→act→
	// observation iterations). Guards against a model issuing tool
	// calls forever. 0 means the default (32).
	MaxTurns int `json:"max_turns,omitempty"`
	// ContextBudget is the thought's context budget in tokens (0 =
	// disabled). As the run approaches it, the loop injects one deferral
	// notice (ADR 0013) — there is no compaction.
	ContextBudget int `json:"context_budget,omitempty"`
	// BudgetWarning is the fraction of ContextBudget at which the deferral
	// notice fires (default 0.8).
	BudgetWarning float64 `json:"budget_warning,omitempty"`
	// CountText, when set, sizes a message's content in tokens so the
	// deferral notice agrees with assembly truncation and the memory budgets
	// (ADR 0039 decision 3). Nil means the heuristic fallback.
	CountText func(string) int `json:"-"`
	// PerTurnHooks contribute advisory text to every provider round trip in a
	// run (NAVI-662). The loop appends whatever they return after context
	// transformation; a hook that returns "" contributes nothing. This is the
	// seam for anything true only at request time — remaining turns, today; a
	// date or cwd later — because the assembled system prompt is frozen at
	// Enqueue and would be stale by the second turn. Not serialized: hooks are
	// Go closures, not wire values.
	PerTurnHooks []PerTurnHook `json:"-"`
}

// DefaultMaxTurns is the effective MaxTurns when unset.
const DefaultMaxTurns = 32

// AgentEvent carries information about an agent lifecycle event.
type AgentEvent struct {
	Type    AgentEventType `json:"type"`
	Message *AgentMessage  `json:"message,omitempty"`
	Tool    *ToolUpdate    `json:"tool,omitempty"`
	Error   error          `json:"error,omitempty"`
	// Usage is the token accounting for the round trip just completed
	// (NAVI-703). Set on AgentEventMessageEnd when the provider reported
	// usage; nil otherwise.
	Usage *Usage `json:"usage,omitempty"`
	// Turn and MaxTurns are the run's position against its round-trip cap
	// (NAVI-703), carrying the same numbering the per-turn advisory uses:
	// Turn is 1-based and MaxTurns is the effective cap (never 0). Set on
	// AgentEventTurnStart (the turn about to run).
	Turn     int `json:"turn,omitempty"`
	MaxTurns int `json:"max_turns,omitempty"`
	// ContextBudget is the thought's context budget in tokens (0 = disabled),
	// the denominator a context meter divides Usage.InputTokens by. Set
	// alongside Usage on AgentEventMessageEnd.
	ContextBudget int `json:"context_budget,omitempty"`
	// Sequence is an optional monotonically increasing counter set by
	// producers (or tests) to assert per-subscriber delivery order.
	Sequence int `json:"sequence,omitempty"`
}

// ToolUpdate carries the input and result of a tool call.
type ToolUpdate struct {
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input,omitempty"`
	Result     string          `json:"result,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	// Complete marks a ToolCall update that carries the fully accumulated
	// arguments, superseding any partial input already recorded for the same
	// call. OpenAI-compatible providers stream arguments in fragments, so the
	// first update for a call has an empty or partial Input and only the
	// final one has the whole JSON body. A false value is a partial/start
	// update. Ollama sends everything at once, so for it Complete is
	// redundant and harmless.
	Complete bool `json:"complete,omitempty"`
}

// AgentState tracks the runtime state of an agent.
type AgentState struct {
	Messages []AgentMessage `json:"messages"`
	Tools    []AgentTool    `json:"tools,omitempty"`
	Config   AgentConfig    `json:"config,omitempty"`
	Status   AgentStatus    `json:"status"`
	Error    error          `json:"error,omitempty"`
}

// ── Copy-on-Write Helpers ────────────────────────────────────────────────

// AppendMessage returns a new AgentState with msg appended to Messages.
func (s *AgentState) AppendMessage(msg AgentMessage) *AgentState {
	next := *s
	next.Messages = make([]AgentMessage, len(s.Messages)+1)
	copy(next.Messages, s.Messages)
	next.Messages[len(s.Messages)] = msg
	return &next
}

// SetStatus returns a new AgentState with the given status.
func (s *AgentState) SetStatus(st AgentStatus) *AgentState {
	next := *s
	next.Status = st
	return &next
}

// Clone returns a deep copy of the state, safe to hand out or store
// while the live state keeps mutating (copy-on-write snapshots).
func (s *AgentState) Clone() *AgentState {
	out := *s
	out.Messages = make([]AgentMessage, len(s.Messages))
	for i, m := range s.Messages {
		out.Messages[i] = m
		if len(m.ToolCalls) > 0 {
			out.Messages[i].ToolCalls = make([]ToolCall, len(m.ToolCalls))
			copy(out.Messages[i].ToolCalls, m.ToolCalls)
		}
	}
	if len(s.Tools) > 0 {
		out.Tools = make([]AgentTool, len(s.Tools))
		copy(out.Tools, s.Tools)
	}
	return &out
}

// SetError returns a new AgentState with the given error recorded.
func (s *AgentState) SetError(err error) *AgentState {
	next := *s
	next.Error = err
	return &next
}

// ── LLM-Facing Types ─────────────────────────────────────────────────────

// Message is the LLM-facing message format.
type Message struct {
	Role      string     `json:"role"`
	Content   []Content  `json:"content,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID identifies the call a tool-role message is the result of. It
	// is required by the OpenAI-compatible wire format (a tool message without
	// one is a 400), so it must survive the AgentMessage -> Message hop.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// Content represents a block within a message (text, image, etc.).
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// TextContent is a convenience constructor for a text content block.
func TextContent(text string) Content {
	return Content{Type: "text", Text: text}
}

// ToolResult holds the output of a tool call.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Result     string `json:"result,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
}

// Event is a stream event emitted by a provider onto the Event channel.
type Event struct {
	Type    string        `json:"type"`
	Content string        `json:"content,omitempty"`
	Message *AgentMessage `json:"message,omitempty"`
	Tool    *ToolUpdate   `json:"tool,omitempty"`
	Error   string        `json:"error,omitempty"`
	// Usage is the token usage the provider reported for this round trip,
	// when it reports any (NAVI-703). It rides the message_end event; a
	// provider that reports nothing sends a plain message_end.
	Usage *Usage `json:"usage,omitempty"`
}

// Usage is one round trip's token accounting as the agent sees it.
// InputTokens is the prompt size the provider measured (the size of the
// conversation the model actually received), and OutputTokens is what it
// produced. InputTokens is what the context meter compares against the
// thought's ContextBudget; OutputTokens is carried for completeness.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}
