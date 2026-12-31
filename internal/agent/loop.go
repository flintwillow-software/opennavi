package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// runLoop is the core execution loop.
// It checks steering, transforms context, streams LLM responses,
// processes events, executes tool calls, and repeats until stop.
//
// agent_end is NOT fired here; the run manager in agent.go fires it
// after waiting on the AgentEndBarrier so one-shot subscribers can
// finish processing first.
func (a *Agent) runLoop(ctx context.Context) {
	maxTurns := a.Config.MaxTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	turns := 0
	budgetWarned := false
loop:
	for {
		select {
		case <-ctx.Done():
			a.setState(a.state.SetStatus(StatusIdle))
			a.FireEvent(AgentEvent{Type: AgentEventAbort})
			a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
			return
		default:
		}

		// 1. Check for steering messages (user input during execution)
		if msg, ok := a.Steering.Next(); ok {
			a.setState(a.state.AppendMessage(AgentMessage{Role: RoleUser, Content: msg}))
		}

		// 2. Deferral notice, then transform context to LLM format. When the
		// run approaches the thought's context budget, tell the agent once
		// (ADR 0013): there is no compaction, so it should finish a coherent
		// unit, write the handoff, and queue follow-ups.
		if !budgetWarned && a.budgetWarning > 0 && a.Config.ContextBudget > 0 {
			threshold := int(float64(a.Config.ContextBudget) * a.budgetWarning)
			if estimateMessagesTokens(a.state.Messages, a.Config.CountText) >= threshold {
				a.setState(a.state.AppendMessage(AgentMessage{Role: RoleUser, Content: budgetNotice}))
				budgetWarned = true
			}
		}
		messages := TransformContext(a.Config, a.state.Messages)

		// 3. Convert executor tools to agent tool descriptors
		tools := a.Executor.Tools()

		// 4. Send to provider (counts as a turn: one provider round-trip).
		turns++
		if turns > maxTurns {
			// Say WHAT repeated. "The model kept issuing tool calls" is true and
			// useless: the reader needs to know which tool it kept reaching for,
			// because that is the difference between a model that will not stop
			// and a tool that keeps failing and inviting a retry.
			err := fmt.Errorf("run exceeded MaxTurns (%d): the model kept issuing tool calls%s",
				maxTurns, toolCallSummary(a.state.Messages))
			a.setState(a.state.SetStatus(StatusError).SetError(err))
			a.FireEvent(AgentEvent{Type: AgentEventError, Error: err})
			a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
			return
		}

		// Request-time advisories (NAVI-662): appended to the LLM-facing
		// messages only, after transformation, so the stored transcript keeps its
		// tool-call/result pairing intact. The turn about to be sent is numbered
		// from 1, and TurnsLeft counts it — on the last permitted call that is 1,
		// never 0, because telling a model it has none left when it still has this
		// one reads as cancellation rather than as budget.
		if a.perTurn != nil {
			if note := a.perTurn(TurnCounter{
				Turn:      turns,
				MaxTurns:  maxTurns,
				TurnsLeft: maxTurns - turns + 1,
			}); note != "" {
				messages = append(messages, Message{Role: "user", Content: []Content{TextContent(note)}})
			}
		}

		evts, err := a.Provider.Stream(ctx, messages, tools, a.Config)
		if err != nil {
			a.setState(a.state.SetStatus(StatusError).SetError(err))
			a.FireEvent(AgentEvent{
				Type:  AgentEventError,
				Error: fmt.Errorf("stream error: %w", err),
			})
			a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
			return
		}

		// 5. Process stream events
		a.FireEvent(AgentEvent{Type: AgentEventTurnStart, Turn: turns, MaxTurns: maxTurns})

		fullMessage := AgentMessage{Role: RoleAssistant, IsStreaming: true}
		haveMessage := false
		toolCalls := []ToolCall{}

		for ev := range evts {
			switch ev.Type {
			case EventMessageStart:
				a.FireEvent(AgentEvent{Type: AgentEventMessageStart})

			case EventContentDelta:
				// Keep the full message assembly internal (it's appended
				// to state at stop); fire only the NEW text in the delta
				// event — cumulative payloads in a delta-named event make
				// every UI staircase-print (the #227 REPL did exactly
				// that). message_end still carries the full message.
				fullMessage.Content += ev.Content
				fullMessage.IsStreaming = true
				haveMessage = true
				a.FireEvent(AgentEvent{Type: AgentEventContentDelta, Message: &AgentMessage{
					Role:        RoleAssistant,
					Content:     ev.Content,
					IsStreaming: true,
				}})

			case EventReasoningDelta:
				// The model's reasoning stream (ADR 0038 decision 9, NAVI-590):
				// a distinct agent event so the observation stream maps it to
				// `agent_reasoning_delta` and the TUI renders its thinking role.
				// It is kept out of fullMessage.Content — reasoning is not the
				// assistant's answer.
				fullMessage.IsStreaming = true
				haveMessage = true
				a.FireEvent(AgentEvent{Type: AgentEventReasoningDelta, Message: &AgentMessage{
					Role:        RoleAssistant,
					Content:     ev.Content,
					IsStreaming: true,
				}})

			case EventToolCall:
				if ev.Tool != nil {
					// A Complete update carries the fully accumulated
					// arguments for a call already seen. OpenAI-compatible
					// providers stream arguments in fragments, so the first
					// update for a call has empty or partial Input and only
					// the final one has the whole JSON body — replacing is
					// what makes the tool receive usable arguments instead
					// of "".
					if ev.Tool.Complete {
						if idx := indexToolCall(toolCalls, ev.Tool.ToolCallID); idx >= 0 {
							toolCalls[idx].Arguments = ev.Tool.Input
							fullMessage.ToolCalls[idx].Arguments = ev.Tool.Input
							continue
						}
					}
					tc := ToolCall{Name: ev.Tool.Name, Arguments: ev.Tool.Input}
					// Synthesize a unique call ID when the provider doesn't
					// supply one (Ollama never does): tc_<turn>_<index>.
					tc.ToolCallID = ev.Tool.ToolCallID
					if tc.ToolCallID == "" {
						tc.ToolCallID = fmt.Sprintf("tc_%d_%d", turns, len(toolCalls))
					}
					toolCalls = append(toolCalls, tc)
					fullMessage.ToolCalls = append(fullMessage.ToolCalls, tc)
					haveMessage = true
					tool := *ev.Tool
					tool.ToolCallID = tc.ToolCallID
					a.FireEvent(AgentEvent{Type: AgentEventToolCall, Tool: &tool})
				}

			case EventMessageEnd:
				fullMessage.IsStreaming = false
				msg := fullMessage
				endEv := AgentEvent{Type: AgentEventMessageEnd, Message: &msg, ContextBudget: a.Config.ContextBudget}
				// Token usage for the round trip just completed (NAVI-703): the
				// context meter compares InputTokens against ContextBudget.
				if ev.Usage != nil {
					u := *ev.Usage
					endEv.Usage = &u
				}
				a.FireEvent(endEv)

			case EventError:
				err := fmt.Errorf("provider error: %s", ev.Error)
				a.setState(a.state.SetStatus(StatusError).SetError(err))
				a.FireEvent(AgentEvent{Type: AgentEventError, Error: err})
				a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
				return

			case EventStop:
				if haveMessage {
					fullMessage.IsStreaming = false
					a.setState(a.state.AppendMessage(fullMessage))
				}

				// 6. Execute tool calls if any, feed results back, keep looping
				if len(toolCalls) > 0 {
					results := a.Executor.Execute(toolCalls)
					for i, r := range results {
						a.setState(a.state.AppendMessage(AgentMessage{
							Role:       RoleTool,
							Content:    r.Result,
							ToolResult: r.Result,
							ToolCallID: r.ToolCallID,
						}))
						name := ""
						if i < len(toolCalls) {
							name = toolCalls[i].Name
						}
						a.FireEvent(AgentEvent{Type: AgentEventToolResult, Tool: &ToolUpdate{
							ToolCallID: r.ToolCallID,
							Name:       name,
							Input:      toolCalls[i].Arguments,
							Result:     r.Result,
							IsError:    r.IsError,
						}})
					}
					continue loop // think -> act -> observation
				}

				// 7. No tool calls: the turn is complete
				a.setState(a.state.SetStatus(StatusIdle))
				a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
				return
			}
		}

		// Stream ended without an explicit stop event (e.g. the provider
		// closed its channel, including on ctx cancellation).
		if haveMessage {
			fullMessage.IsStreaming = false
			a.setState(a.state.AppendMessage(fullMessage))
		}
		if len(toolCalls) == 0 {
			a.setState(a.state.SetStatus(StatusIdle))
			if ctx.Err() != nil {
				a.FireEvent(AgentEvent{Type: AgentEventAbort})
			}
			a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
			return
		}
		if ctx.Err() != nil {
			// Cancelled with pending tool calls: don't run tools on a dead
			// run; report the abort before closing the turn.
			a.setState(a.state.SetStatus(StatusIdle))
			a.FireEvent(AgentEvent{Type: AgentEventAbort})
			a.FireEvent(AgentEvent{Type: AgentEventTurnEnd})
			return
		}
		// Tool calls present: loop again so the model sees the results.
	}
}

// indexToolCall returns the position of the call with the given provider id,
// or -1 when there is none. It is how a Complete update finds the call its
// partial start created, so fragmented arguments replace rather than
// duplicate. An empty id never matches: a provider that supplies no id gets a
// synthesized one per call, and matching "" would collapse distinct calls.
func indexToolCall(calls []ToolCall, id string) int {
	if id == "" {
		return -1
	}
	for i := range calls {
		if calls[i].ToolCallID == id {
			return i
		}
	}
	return -1
}

// toolCallSummary describes what the run kept calling, for the MaxTurns error.
// It lists the most-called tools with their counts, and says how many of the
// results came back as errors — a tool that fails every time is a different
// problem from a model that will not stop, and the counts distinguish them.
func toolCallSummary(messages []AgentMessage) string {
	counts := map[string]int{}
	var order []string
	results := 0
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			name := tc.Name
			if name == "" {
				name = "(unnamed)"
			}
			if counts[name] == 0 {
				order = append(order, name)
			}
			counts[name]++
		}
		if m.Role == RoleTool {
			results++
		}
	}
	if len(order) == 0 {
		return ""
	}
	sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
	const show = 4
	parts := make([]string, 0, show)
	for i, name := range order {
		if i == show {
			parts = append(parts, fmt.Sprintf("…+%d more", len(order)-show))
			break
		}
		parts = append(parts, fmt.Sprintf("%s×%d", name, counts[name]))
	}
	return fmt.Sprintf(" — %d calls, %d results: %s", lenMessagesWithCalls(messages), results,
		strings.Join(parts, ", "))
}

// lenMessagesWithCalls counts the tool calls in a conversation.
func lenMessagesWithCalls(messages []AgentMessage) int {
	n := 0
	for _, m := range messages {
		n += len(m.ToolCalls)
	}
	return n
}
