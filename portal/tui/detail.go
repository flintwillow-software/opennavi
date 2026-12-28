package tui

import (
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal/view"
)

// The opened-thought view (ADR 0038 decision 5, NAVI-591).
//
// There is ONE conversation renderer — the `chat` component in chat.go — and
// two contexts: `current` (the thought tab shows) and `live` (a thought opened
// from a tile or a queue row). Opening a thought does not build a second chat;
// it adds a SIDE PANE of the object's DECLARED detail fields beside the one
// chat component. The fields come from `view.ReadDetail` / `view.Sections`,
// so a new object type gets its fields with no new screen (ADR 0017).
//
// Layout follows the form factors (ADR 0038 decision 6):
//
//	wide     >= 100  — chat (66%) | detail (33%), side by side
//	standard  60-99  — chat on top, detail below (the chat keeps the room)
//	narrow    < 60   — handled by the frame's too-narrow notice
//
// The split is resolved by the PANE FLOORS, not the form-factor name: beside
// whenever each pane is wide enough to read, below when it is not.
//
// Nothing overflows: every pane line is fitted to its column before it is
// joined, and the vertical stack is clipped at the body's height.

// conversationBody renders a thought's conversation — the shared chat
// component — plus the thought's declared detail pane. The two panes collapse
// rather than overflow: on a wide terminal the detail sits beside the chat,
// on a standard one it sits below it, and on a narrow one it is dropped (the
// chat is what that width is for; the detail is still reachable in its own
// view).
//
// `id` is the thought the conversation belongs to; an unknown or unreadable
// object renders the chat alone rather than an error where content belongs.
func (m *tuiModel) conversationBody(f frame, id string) []string {
	detail := m.detailPane(id)
	if len(detail) == 0 {
		// No detail to show: the conversation gets the whole body, exactly as
		// before. That is also the `narrow` form factor's layout.
		m.chat.setSize(f.innerWidth(), f.bodyHeight())
		return m.chatLines(f, f.innerWidth(), f.bodyHeight())
	}

	// Side by side whenever the panes can each be READ: the detail pane needs
	// minDetailWidth columns or it becomes a column of truncated labels and
	// tells the reader nothing. That is the form-factor split (decision 6) with
	// a usability floor — a wide terminal is >=100, and a 60-99 terminal still
	// gets a pane when its width leaves the chat room to breathe.
	if chatW, detailW := splitColumns(f.innerWidth(), splitLeftFrac); detailW >= minDetailWidth && chatW >= minChatWidth {
		m.chat.setSize(chatW, f.bodyHeight())
		left := m.chatLines(f, chatW, f.bodyHeight())
		right := fitPane(detail, detailW, f.bodyHeight())
		return f.joinColumns(left, chatW, right, detailW, f.bodyHeight())
	}
	// Otherwise the detail collapses BELOW the chat rather than squeezing two
	// panes into a width that fits neither — and the chat keeps a floor of its
	// own so the transcript is never the thing that loses out. When the body is
	// too short for both, the conversation wins: a clipped detail pane is the
	// collapse, not a card that pushes the transcript off the screen.
	chatH := f.bodyHeight() - len(detail) - 1 // one blank row between panes
	if chatH < minChatRows {
		m.chat.setSize(f.innerWidth(), f.bodyHeight())
		return m.chatLines(f, f.innerWidth(), f.bodyHeight())
	}
	m.chat.setSize(f.innerWidth(), chatH)
	out := m.chatLines(f, f.innerWidth(), chatH)
	out = append(out, "")
	out = append(out, fitPane(detail, f.innerWidth(), f.bodyHeight()-len(out))...)
	return clipBody(out, f.bodyHeight())
}

// The pane floors that decide whether the detail sits beside the chat or
// collapses below it. Both are usability floors rather than form-factor
// boundaries: a pane narrower than minDetailWidth truncates its every label,
// and a chat narrower than minChatWidth stops reading as a conversation.
const (
	minDetailWidth = 28
	minChatWidth   = 40
	// minChatRows is the row floor a stacked conversation keeps before the
	// detail below it is dropped: below this the transcript is a peephole, and
	// the chat is what the screen is for.
	minChatRows = 8
)

// chatLines renders the shared chat component's viewport at a size and hands
// back exactly `rows` lines of `width` columns. The chat owns the turns, the
// scroll position, and the blocks; this only fits them into the pane it was
// given, so a wrapped line can never push the frame's bottom border away.
func (m *tuiModel) chatLines(f frame, width, rows int) []string {
	if width < 1 {
		width = 1
	}
	if rows < 1 {
		rows = 1
	}
	view := m.chat.view(m.theme)
	out := make([]string, 0, rows)
	for i := 0; i < rows; i++ {
		line := ""
		if i < len(view) {
			line = view[i]
		}
		out = append(out, fit(line, width))
	}
	return out
}

// detailPane resolves the opened thought's declared detail fields into pane
// lines: the object's title, then one labelled block per declared section,
// then the actions its type grants (with `!` on those that declare Confirm).
//
// It reads the object's DECLARED view through view.Sections / view.Actions,
// so the pane is descriptor-driven. The existing object in `m.items` is
// resolved locally first (the list already carries every field the sections
// need); a surface read is the fallback for an opened object the page does
// not hold, so a remote hub and an in-process navi show the same pane.
func (m *tuiModel) detailPane(id string) []string {
	if id == "" {
		return nil
	}
	t, ok := m.thoughtType()
	if !ok {
		return nil
	}
	obj, ok := m.items[id]
	if !ok {
		if m.objects == nil {
			return nil
		}
		read, err := m.objects.Get(t.Name, id)
		if err != nil {
			return nil
		}
		obj = read
	}
	d := view.DetailOf(t, obj)
	// The object's identity is already in the panel title (`chat · <id>`) and
	// the prompt opens the transcript, so the identity section and any empty
	// value are omitted from the pane: a side pane is for the facts the
	// conversation does not show.
	var fields []string
	for _, s := range d.Sections {
		var lines []string
		for _, fld := range s.Fields {
			if fld.Name == t.ID || fld.Value == "" {
				continue
			}
			lines = append(lines, "  "+m.theme.Subtle(sanitizeLine(fld.Label)+": ")+sanitizeLine(fld.Value))
		}
		if len(lines) == 0 {
			continue
		}
		fields = append(fields, m.theme.Subtle(sanitizeLine(s.Label)))
		fields = append(fields, lines...)
	}
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields)+2)
	out = append(out, m.theme.Title(sanitizeLine(d.Title)))
	out = append(out, fields...)
	// The pane offers the actions the type declares AND that apply to this
	// object's status — the same honest guard the leader menu applies
	// (actionApplies). A pane advertising `cancel!` on a completed thought
	// would be the "advertised key that does nothing" defect in a new place.
	status := m.statusOf(id)
	var acts []view.Action
	for _, a := range d.Actions {
		if a.Name == "steer" || a.Name == "respond" {
			continue // the persistent input is their UI
		}
		if actionApplies(a.Name, status) {
			acts = append(acts, a)
		}
	}
	if len(acts) > 0 {
		line := "  actions:"
		for _, a := range acts {
			label := sanitizeLine(actionName(a))
			if a.Confirm {
				line += " " + m.theme.Confirm(label+"!")
			} else {
				line += " " + label
			}
		}
		out = append(out, line)
	}
	return out
}

// thoughtType is the descriptor the conversation screens are about. It is the
// currently selected type when that type declares a chat view (a navi whose
// only listable type is a thought), else the thought type when the surface
// exposes it — a hub whose selected list type is another object still opens
// thoughts from its queue.
func (m *tuiModel) thoughtType() (object.Type, bool) {
	if t, ok := m.currentType(); ok {
		if _, isChat := view.Hint(t, object.ViewChat); isChat {
			return t, true
		}
	}
	if t, ok := m.typeByName(objectThought); ok {
		return t, true
	}
	if t, ok := m.currentType(); ok {
		return t, true
	}
	return object.Type{}, false
}

// fitPane lays a pane's lines out to a column width and a row count: every
// line is fitted to the width, the list is clipped at the height, and the
// remainder is blank so the columns stay aligned.
func fitPane(lines []string, width, rows int) []string {
	if width < 1 {
		width = 1
	}
	if rows < 0 {
		rows = 0
	}
	out := make([]string, 0, rows)
	for i := 0; i < rows; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		out = append(out, fit(line, width))
	}
	return out
}

// clipBody trims (or pads) body lines to exactly rows, so a screen can compose
// two regions without pushing the frame's bottom border off the screen.
func clipBody(lines []string, rows int) []string {
	if rows < 0 {
		rows = 0
	}
	if len(lines) > rows {
		return lines[:rows]
	}
	for len(lines) < rows {
		lines = append(lines, "")
	}
	return lines
}
