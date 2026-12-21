package tui

import (
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal/view"
)

// TestQueueOutputIsTheLastColumn pins NAVI-702: the running thought's output
// is the queue table's LAST column (not a trailing gutter, not a chrome
// line), and it is the only place the queue page shows thought output.
func TestQueueOutputIsTheLastColumn(t *testing.T) {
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
	idle := th("t-idle", 4)
	idle.Prompt = "draft the migration guide"
	if err := q.Enqueue(idle); err != nil {
		t.Fatal(err)
	}
	drain(m)

	// Before any activity the queue table has no Output column at all: the
	// descriptor's own columns are the whole table.
	if strings.Contains(m.View(), "Output") {
		t.Errorf("a quiet queue page grew an Output column:\n%s", m.View())
	}

	observe(broker, "t-run", agent.AgentEvent{
		Type: agent.AgentEventToolCall,
		Tool: &agent.ToolUpdate{ToolCallID: "c1", Name: "note_write"},
	})
	drain(m)

	out := m.View()
	lines := strings.Split(out, "\n")
	header := ""
	for _, l := range lines {
		if strings.Contains(l, "Id") && strings.Contains(l, "Output") {
			header = l
			break
		}
	}
	if header == "" {
		t.Fatalf("no Output column header:\n%s", out)
	}
	if strings.Index(header, "Output") < strings.Index(header, "Updated at") {
		t.Errorf("Output is not the LAST column: %q", header)
	}
	// The preview rides the output column.
	if !strings.Contains(out, "⚙ note_write") {
		t.Errorf("output preview missing from the table:\n%s", out)
	}
	// ...and the queue page's chrome no longer repeats it.
	if strings.Contains(out, "t-run ·") {
		t.Errorf("queue page still prints the activity line in the chrome:\n%s", out)
	}
	// The idle row's output cell is blank.
	for _, l := range lines {
		if strings.Contains(l, "t-idle") && strings.Contains(l, "note_write") {
			t.Errorf("a non-running row shows the running thought's output: %q", l)
		}
	}
}

// TestQueueOutputSurvivesNarrowPrune: at the narrow form factor the column
// prune drops low-value columns, but the live output stays — it is the last
// column of whatever survives.
func TestQueueOutputSurvivesNarrowPrune(t *testing.T) {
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
	observe(broker, "t-run", agent.AgentEvent{
		Type: agent.AgentEventToolCall,
		Tool: &agent.ToolUpdate{ToolCallID: "c1", Name: "note_write"},
	})
	drain(m)

	resize(m, 60, 20)
	out := m.View()
	if !strings.Contains(out, "Output") || !strings.Contains(out, "⚙ note_w") {
		t.Errorf("output column dropped at 60 columns:\n%s", out)
	}
	for i, l := range strings.Split(out, "\n") {
		if displayWidth(l) != 60 {
			t.Errorf("line %d is %d columns, want 60: %q", i, displayWidth(l), l)
		}
	}
}

// TestColumnLayoutOneColumnDescriptorWithOutput: a descriptor with a single
// column plus the live-output column must not panic or loop forever in the
// narrow-width prune (floor 3 > len 2), and the output stays last.
func TestColumnLayoutOneColumnDescriptorWithOutput(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	showList(m)

	one := view.Column{Field: "id", Label: "Id", Kind: object.KindString}
	// Drive columnLayout with a one-column descriptor and an active thought.
	m.list.Columns = []view.Column{one}
	m.list.Rows = []view.Row{{ID: "x"}}
	m.setBadge("x", func(b *badge) { b.activity = "working" })
	if got := m.withOutputColumn([]view.Column{one}); len(got) != 2 || got[1].Field != outputField {
		t.Fatalf("withOutputColumn on a one-column descriptor = %v", got)
	}
	cols := m.columnLayout(60)
	if len(cols) == 0 || cols[len(cols)-1].column.Field != outputField {
		t.Fatalf("output column lost on a one-column descriptor: %v", cols)
	}
}
