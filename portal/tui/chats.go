package tui

import (
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
)

// The chats tab (NAVI-749; UX doc §3 "Chats — conversations you have open
// with your navis"): the foreground conversations the operator is part of,
// across all navis, in ONE table. A chat is a FOREGROUND thought (ADR 0050)
// somewhere, so the table is a view of the `thought` type filtered to
// foreground conversations.
//
// Columns: navi, thought (title or id), status (awaiting_input / running /
// paused / done), last reply (the age of the last event on that thought, from
// the observation stream).
//
// `enter` opens the conversation through the shared chat component (the same
// renderer as the navi page's running region — `enterLive`, a pushed screen
// keeping the chats tab marked). `n` starts a new chat with the selected navi
// through the staged enqueue flow. `f` pins a chat; pinned chats sort first.
// While a navi is disconnected the rows are kept from last-known state, marked
// stale (`last seen 4m`), and refreshed when the stream says so again — a chat
// is never dropped because its peer went down.

// chatRow is one row of the chats table.
type chatRow struct {
	// ID is the thought id.
	ID string
	// Navi is the peer the chat is with (the navi's own label when known,
	// else "local").
	Navi string
	// Title is the conversation's title: its prompt, or the id when there is
	// no prompt.
	Title string
	// Status is the conversation vocabulary the table shows: awaiting_input,
	// running, paused, or done (a terminal thought — complete, failed, or
	// cancelled).
	Status string
	// Age is how long since the last event on the thought (the observation
	// stream's last activity, else its updated_at).
	Age string
	// hasActivity is true when a last-event time was known (so Age is real).
	hasActivity bool
	// Pinned is the local pin (`f`), which sorts the row first.
	Pinned bool
	// Stale marks the row as the last-known state (the navi is disconnected);
	// LastSeen is the age it was last seen at.
	Stale    bool
	LastSeen time.Time
	// sortTime is the raw last-activity time, for ordering (newest first).
	sortTime time.Time
}

// chatStatusWord maps a thought lifecycle onto the conversation vocabulary the
// chats table shows. A terminal thought (complete, failed, cancelled) reads
// `done`; the others are their own state word.
func chatStatusWord(status string) string {
	switch status {
	case "complete", "failed", "cancelled":
		return "done"
	case "preempted", "blocked", "pending":
		return "paused"
	}
	if status == "" {
		return "—"
	}
	return status
}

// isForeground reports whether a thought object is a foreground conversation
// (ADR 0050). The field arrives as a bool in-process and as a JSON bool over
// the gateway; both are bool.
func isForeground(o object.Object) bool {
	v, ok := o.Fields["foreground"].(bool)
	return ok && v
}

// chatNaviName is the "navi" column: the name the operator knows the peer by
// (the attached navi's label when the transport supplied one), else "local".
func (m *tuiModel) chatNaviName() string {
	if n := m.naviName(); n != "" {
		return n
	}
	return "local"
}

// chatPeersDown reports whether the named navi's peer row says it is
// disconnected (down/unreachable), and the last-seen time when known. A peer
// row is matched by the chat's navi name; no matching row means the tab is
// attached to a navi the hub is not tracking as a fleet peer (an in-process
// test, or a single-nav direct attach), which is not "down" — the stream is
// the truth there.
func (m *tuiModel) chatPeersDown(name string) (bool, time.Time) {
	for _, p := range m.peers {
		if p.Name == name {
			down := p.Status == "down" || p.Status == "unreachable" || p.Status == ""
			return down, p.LastSeen
		}
	}
	return false, time.Time{}
}

// chatRows builds the chats table from the loaded thought page: foreground
// thoughts only, sorted pinned-first then newest-activity-first. With more
// than one fleet peer the rows are the cross-navi merge (fleetChats, ADR 0077
// decision 3); with one peer it is that peer's page.
func (m *tuiModel) chatRows() []chatRow {
	if len(m.fleet()) > 1 {
		if t, ok := m.currentType(); ok && t.Name == objectThought {
			return m.fleetChats(t)
		}
	}
	now := m.nowNow()
	rows := make([]chatRow, 0, len(m.list.Rows))
	for _, r := range m.list.Rows {
		o, ok := m.items[r.ID]
		if !ok || !isForeground(o) {
			continue
		}
		name := m.chatNaviName()
		down, lastSeen := m.chatPeersDown(name)
		row := chatRow{
			ID:       r.ID,
			Navi:     name,
			Title:    sanitizeLine(stringField(o, "prompt")),
			Status:   chatStatusWord(m.statusOf(r.ID)),
			Pinned:   m.chatPins[r.ID],
			Stale:    down,
			LastSeen: lastSeen,
		}
		if row.Title == "" {
			row.Title = r.ID
		}
		// Last activity: the live overlay's timestamp when the stream has one,
		// else the declared updated_at.
		if b, ok := m.badgeOf(r.ID); ok && !b.at.IsZero() {
			row.sortTime = b.at
		} else {
			row.sortTime = timeField(o, "updated_at")
		}
		if !row.sortTime.IsZero() {
			row.Age = shortAge(now.Sub(row.sortTime))
			row.hasActivity = true
		} else {
			row.Age = "—"
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Pinned != rows[j].Pinned {
			return rows[i].Pinned
		}
		return rows[i].sortTime.After(rows[j].sortTime)
	})
	return rows
}

// chatsSelected returns the chat row under the cursor, if any.
func (m *tuiModel) chatsSelected(rows []chatRow) (chatRow, bool) {
	if len(rows) == 0 {
		return chatRow{}, false
	}
	i := m.chatsSel
	if i < 0 {
		i = 0
	}
	if i >= len(rows) {
		i = len(rows) - 1
	}
	return rows[i], true
}

// bodyChats renders the chats tab: the cross-navi foreground conversations
// table, or the empty state (one line and the `n` hint).
func (m *tuiModel) bodyChats(f frame) []string {
	rows := m.chatRows()
	out := []string{
		"",
		" " + m.theme.Title("chats"),
		"",
	}
	if len(rows) == 0 {
		out = append(out,
			" "+m.theme.Subtle("no chats yet — press ")+m.theme.Title("n")+m.theme.Subtle(" to start one"),
		)
		return padBody(out, f.bodyHeight())
	}
	if m.chatsSel >= len(rows) {
		m.chatsSel = len(rows) - 1
	}
	if m.chatsSel < 0 {
		m.chatsSel = 0
	}

	const (
		kNav = 12
		kTh  = 28
		kSt  = 16
	)
	header := "   " + fit("navi", kNav) + " " + fit("thought", kTh) + " " + fit("status", kSt) + " last reply"
	out = append(out, " "+m.theme.Subtle(header))
	out = append(out, " "+m.theme.Subtle(strings.Repeat("─", minInt(f.innerWidth()-2, displayWidth(header)+4))))

	rowH := f.bodyHeight() - len(out)
	if rowH < 1 {
		return padBody(out, f.bodyHeight())
	}
	start := 0
	if m.chatsSel >= rowH {
		start = m.chatsSel - rowH + 1
	}
	for i := start; i < len(rows) && len(out) < f.bodyHeight(); i++ {
		r := rows[i]
		mark := " "
		if i == m.chatsSel {
			mark = "▸"
		}
		pin := " "
		if r.Pinned {
			pin = "★"
		}
		last := r.Age
		if r.Stale {
			last = "last seen"
			if !r.LastSeen.IsZero() {
				last += " " + shortAge(m.nowNow().Sub(r.LastSeen))
			}
		}
		line := " " + mark + pin + " " + fit(sanitizeLine(r.Navi), kNav) + " " +
			fit(sanitizeLine(r.Title), kTh) + " " +
			fit(statusWord(r.Status), kSt) + " " + sanitizeLine(last)
		if r.Stale {
			out = append(out, " "+m.theme.Subtle(truncate(line, f.innerWidth()-2, "…")))
			continue
		}
		out = append(out, " "+truncate(line, f.innerWidth()-2, "…"))
	}
	return padBody(out, f.bodyHeight())
}

// chatsKey routes the keyboard on the chats table: arrows/jk walk the rows,
// `enter` opens the conversation through the shared chat component, `n` starts
// a new chat with the selected navi through the staged enqueue flow, `f` pins
// the selected chat (pinned first), `q` quits.
func (m *tuiModel) chatsKey(k tea.KeyMsg) bool {
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	rows := m.chatRows()
	switch k.String() {
	case "up", "k":
		if m.chatsSel > 0 {
			m.chatsSel--
		}
	case "down", "j":
		if m.chatsSel < len(rows)-1 {
			m.chatsSel++
		}
	case "enter":
		if r, ok := m.chatsSelected(rows); ok {
			m.tabFrom = tabChats
			m.enterLive(r.ID)
		}
	case "f":
		if r, ok := m.chatsSelected(rows); ok {
			if m.chatPins == nil {
				m.chatPins = map[string]bool{}
			}
			m.chatPins[r.ID] = !m.chatPins[r.ID]
			if m.chatPins[r.ID] {
				m.status = "pinned " + r.Title
			} else {
				m.status = "unpinned " + r.Title
			}
			// Pinning re-sorts the table; keep the cursor on the chat just
			// pinned so a second `f` unpins the same row rather than a
			// neighbour that slid under the cursor.
			for i, rr := range m.chatRows() {
				if rr.ID == r.ID {
					m.chatsSel = i
					break
				}
			}
		}
	case "n":
		m.startEnqueue()
	case "esc", "escape":
		return false
	default:
		return false
	}
	return false
}

// liveIsSteerableForTest reports whether the pushed conversation's thought
// takes a message (the lifecycle rule the steer box follows).
func (m *tuiModel) liveIsSteerableForTest() bool {
	if m.liveID == "" {
		return false
	}
	return m.naviThoughtSteerable(m.liveID)
}

// openConversationForTest opens a pushed conversation on a thought keeping the
// chats tab marked, the way `enter` on a chats row does.
func (m *tuiModel) openConversationForTest(id string) {
	m.tabFrom = tabChats
	m.enterLive(id)
	m.inputFocused = true
}
