package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/thought"
)

// fgTh builds a foreground conversation thought (ADR 0050): a chat.
func fgTh(id string, prio int) *thought.Thought {
	x := th(id, prio)
	x.Foreground = true
	return x
}

// chatsModel builds a model with two foreground conversations: one running
// (live) and one awaiting input (conv), plus a non-foreground thought (bg) that
// must not appear in the table.
func chatsModel(t *testing.T) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	if err := q.Enqueue(fgTh("live", 2)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(fgTh("conv", 3)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(th("bg", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	m.setBadge("live", func(b *badge) { b.status = "running" })
	m.setBadge("conv", func(b *badge) { b.status = "awaiting_input" })
	m.setBadge("bg", func(b *badge) { b.status = "pending" })
	m.refreshList()
	m.naviLabel = "bastilli"
	return m
}

// TestChatsTableShowsForegroundConversationsOnly: the chats tab is a table of
// the FOREGROUND conversations — background thoughts never appear — with the
// navi, thought, status and last-reply columns.
func TestChatsTableShowsForegroundConversationsOnly(t *testing.T) {
	m := chatsModel(t)
	m.goTab(tabChats)
	out := strings.Join(m.bodyChats(newFrame(120, 30, m.theme)), "\n")
	for _, want := range []string{"navi", "thought", "status", "last reply", "bastilli", "live", "conv", "running", "awaiting"} {
		if !strings.Contains(out, want) {
			t.Errorf("chats table missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "bg") {
		t.Errorf("chats table shows a non-foreground thought:\n%s", out)
	}
}

// TestChatsStatusVocabulary: the status column reads awaiting_input (your
// turn), running, paused, done (a terminal thought).
func TestChatsStatusVocabulary(t *testing.T) {
	cases := map[string]string{
		"awaiting_input": "awaiting_input",
		"running":        "running",
		"paused":         "paused",
		"pending":        "paused",
		"blocked":        "paused",
		"complete":       "done",
		"failed":         "done",
		"cancelled":      "done",
	}
	for in, want := range cases {
		if got := chatStatusWord(in); got != want {
			t.Errorf("chatStatusWord(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestChatsEnterOpensConversation: enter on a chats row opens the conversation
// through the shared chat component (the pushed live conversation, keeping the
// chats tab marked); esc returns to the chats tab.
func TestChatsEnterOpensConversation(t *testing.T) {
	m := chatsModel(t)
	m.goTab(tabChats)
	rows := m.chatRows()
	if len(rows) < 2 {
		t.Fatalf("precondition: %d chat rows", len(rows))
	}
	// Select the "live" row.
	for i, r := range rows {
		if r.ID == "live" {
			m.chatsSel = i
		}
	}
	keyEnter(m)
	if m.mode != ModeLive {
		t.Fatalf("enter on a chats row opened mode %q, want the pushed conversation", m.mode)
	}
	if m.liveID != "live" {
		t.Errorf("conversation opened on %q, want live", m.liveID)
	}
	if got := m.activeTab(); got != tabChats {
		t.Errorf("tab bar marks %d after opening from chats, want chats", got)
	}
	view := m.View()
	if !strings.Contains(view, "steer ›") {
		t.Errorf("the running conversation has no steer box:\n%s", view)
	}
}

// TestChatsNStartsNewChat: `n` on the chats tab starts the staged enqueue flow
// (prompt → priority → defer), and finishing returns to the chats tab.
func TestChatsNStartsNewChat(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	m.goTab(tabChats)
	keyRunes(t, m, "n")
	if m.mode != ModeInput {
		t.Fatalf("n on the chats tab opened mode %q, want the enqueue input", m.mode)
	}
	keyRunes(t, m, "new chat prompt")
	keyEnter(m)
	if m.stage != 1 {
		t.Fatalf("stage = %d, want 1 after the prompt", m.stage)
	}
	keyEnter(m) // default priority
	keyEnter(m) // due now
	if m.mode != ModeCurrent {
		t.Errorf("finishing the enqueue returned to %q, want the chats tab", m.mode)
	}
	got := q.GetThoughts()
	if len(got) != 1 || got[0].Prompt != "new chat prompt" || !got[0].Foreground {
		t.Fatalf("enqueued thought = %+v, want a foreground chat", got)
	}
}

// TestChatsPinSortsFirst: `f` pins the selected chat; pinned chats sort first.
func TestChatsPinSortsFirst(t *testing.T) {
	m := chatsModel(t)
	m.goTab(tabChats)
	rows := m.chatRows()
	// Pin the LAST row.
	last := len(rows) - 1
	m.chatsSel = last
	pinned := rows[last].ID
	keyRunes(t, m, "f")
	if !m.chatPins[pinned] {
		t.Fatalf("f did not pin %q", pinned)
	}
	after := m.chatRows()
	if after[0].ID != pinned {
		t.Errorf("pinned chat %q is not first after pinning: %v", pinned, ids(after))
	}
	if !after[0].Pinned {
		t.Error("the first row is not marked pinned")
	}
	// Unpin again: it sorts back down.
	keyRunes(t, m, "f")
	if m.chatPins[pinned] {
		t.Errorf("f did not unpin %q", pinned)
	}
}

func ids(rows []chatRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// TestChatsStaleWhenDisconnected: while the navi is disconnected the rows are
// kept from last-known state and marked stale (`last seen <age>`) — a chat is
// never dropped because its peer went down.
func TestChatsStaleWhenDisconnected(t *testing.T) {
	m := chatsModel(t)
	now := time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC)
	m.nowFn = func() time.Time { return now }
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Status: "down", Stale: true,
			LastSeen: now.Add(-4 * time.Minute)}}
	}, nil)
	m.goTab(tabChats)
	out := strings.Join(m.bodyChats(newFrame(120, 30, m.theme)), "\n")
	if !strings.Contains(out, "last seen 4m") {
		t.Errorf("disconnected chats table does not mark rows stale with an age:\n%s", out)
	}
	// The rows are still there.
	if n := len(m.chatRows()); n < 2 {
		t.Errorf("disconnected chats table dropped rows: %d left", n)
	}
}

// TestChatsEmptyState: no chats → one line and the `n` hint.
func TestChatsEmptyState(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.goTab(tabChats)
	out := strings.Join(m.bodyChats(newFrame(100, 20, m.theme)), "\n")
	if !strings.Contains(out, "no chats yet") || !strings.Contains(out, "n") {
		t.Errorf("empty chats tab does not say so and hint at n:\n%s", out)
	}
}

// TestChatsLastReplyAge: the last-reply column is the age since the last event
// on the thought (the observation stream's timestamp when it has one).
func TestChatsLastReplyAge(t *testing.T) {
	m := chatsModel(t)
	m.nowFn = func() time.Time { return time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC) }
	m.setBadge("live", func(b *badge) {
		b.at = time.Date(2026, 12, 23, 12, 9, 0, 0, time.UTC) // 1m ago
	})
	m.goTab(tabChats)
	for _, r := range m.chatRows() {
		if r.ID == "live" {
			if r.Age != "1m" {
				t.Errorf("live last reply age = %q, want 1m", r.Age)
			}
		}
	}
}

// TestChatsPinSurvivesRefresh: a pinned chat stays pinned when the list is
// refreshed from the stream (the pin is the hub's local record).
func TestChatsPinSurvivesRefresh(t *testing.T) {
	m := chatsModel(t)
	m.goTab(tabChats)
	keyRunes(t, m, "f")
	m.refreshList()
	pinned := 0
	for _, r := range m.chatRows() {
		if r.Pinned {
			pinned++
		}
	}
	if pinned != 1 {
		t.Errorf("after refresh: %d pinned rows, want 1", pinned)
	}
}

// TestChatsKeysQuit: `q` on the chats tab quits.
func TestChatsKeysQuit(t *testing.T) {
	m := chatsModel(t)
	m.goTab(tabChats)
	if quit := m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}); !quit {
		t.Error("`q` did not quit from the chats tab")
	}
}
