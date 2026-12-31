package llm

import "testing"

// TestSSEParserEmitsReasoningDelta pins NAVI-590's provider half: an
// OpenAI-compatible chunk carrying reasoning_content (deepseek/OpenRouter) or
// reasoning (some providers) emits a StreamEventReasoningDelta, kept separate
// from StreamEventContentDelta.
func TestSSEParserEmitsReasoningDelta(t *testing.T) {
	for _, field := range []string{"reasoning_content", "reasoning"} {
		t.Run(field, func(t *testing.T) {
			p := newOpenAISSEParser("openrouter")
			line := `data: {"choices":[{"delta":{"` + field + `":"let me think"}}]}`
			evts, _ := p.feed(line)
			var got []StreamEvent
			for _, ev := range evts {
				if ev.Type == StreamEventReasoningDelta {
					got = append(got, ev)
				}
			}
			if len(got) != 1 || got[0].Content != "let me think" {
				t.Fatalf("reasoning events = %+v, want one 'let me think'", got)
			}
		})
	}
}

// TestSSEParserKeepsReasoningSeparateFromContent: a chunk with both a reasoning
// fragment and a content fragment emits both kinds, distinct.
func TestSSEParserKeepsReasoningSeparateFromContent(t *testing.T) {
	p := newOpenAISSEParser("openrouter")
	evts, _ := p.feed(`data: {"choices":[{"delta":{"reasoning_content":"hmm","content":"answer"}}]}`)
	var kinds []StreamEventType
	for _, ev := range evts {
		kinds = append(kinds, ev.Type)
	}
	hasR, hasC := false, false
	for _, k := range kinds {
		if k == StreamEventReasoningDelta {
			hasR = true
		}
		if k == StreamEventContentDelta {
			hasC = true
		}
	}
	if !hasR || !hasC {
		t.Fatalf("kinds = %v, want both reasoning_delta and content_delta", kinds)
	}
}
