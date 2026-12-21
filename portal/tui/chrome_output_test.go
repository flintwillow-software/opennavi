package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/internal/agent"
)

// TestQueueActivityDoesNotBreakChrome pins NAVI-704: the running thought's
// live output is a single-line chrome string, so a newline inside a content
// delta must never split the header/footer row and shift the frame. Before
// the fix the activity preview was clipped by width only, so an embedded
// newline put a second physical line into the frame — the whole screen moved
// up and the output was painted over the tabs and the footer.
func TestQueueActivityDoesNotBreakChrome(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			q := newQueue(t)
			tport, broker := newInProcess(t, q)
			m := NewModel(tport)
			m.theme = newThemeFor(false)
			_ = m.Init()
			showList(m)

			r := th("t-run", 2)
			r.Prompt = "summarise the release notes"
			if err := q.Enqueue(r); err != nil {
				t.Fatal(err)
			}
			if _, ok := q.Dequeue(); !ok {
				t.Fatal("no claim")
			}
			drain(m)

			// A content delta carrying newlines and tabs, as a multi-line
			// tool output does.
			observe(broker, "t-run", agent.AgentEvent{
				Type:    agent.AgentEventContentDelta,
				Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "huly-tracker-issue\nshell_exec\tmore"},
			})
			drain(m)

			_, _ = m.Update(tea.WindowSizeMsg{Width: size.w, Height: size.h})
			out := m.View()
			lines := strings.Split(out, "\n")
			if len(lines) != size.h {
				t.Fatalf("frame is %d lines, want %d — a chrome row wrapped:\n%s", len(lines), size.h, out)
			}
			for i, l := range lines {
				if displayWidth(l) != size.w {
					t.Errorf("line %d is %d columns, want %d: %q", i, displayWidth(l), size.w, l)
				}
			}
			// The activity string itself is sanitized at the source, so no
			// raw newline survives into the preview.
			if strings.Contains(m.active, "\n") || strings.Contains(m.active, "\t") {
				t.Errorf("activity preview still carries control characters: %q", m.active)
			}
			// The tab bar and footer stay on their own lines.
			if !strings.Contains(lines[0], "queue [3]") {
				t.Errorf("tab bar corrupted: %q", lines[0])
			}
			if !strings.Contains(lines[len(lines)-1], "keybinds") {
				t.Errorf("footer corrupted: %q", lines[len(lines)-1])
			}
		})
	}
}
