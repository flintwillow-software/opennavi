package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// This file pins the four defects reported against the first cut of the tabbed
// client (NAVI-661), so each has a test that fails if it comes back.

// TestTabsSwitchFromEveryTab: the digits select a tab from ANY tab. They used
// to be yielded to the focused steer box, which made the tab bar unreachable
// from `current` — the screen a reader spends most of their time on.
func TestTabsSwitchFromEveryTab(t *testing.T) {
	for _, start := range []struct {
		name string
		tab  int
	}{
		{"home", tabHome},
		{"navis", tabNavis},
		{"chats", tabChats},
		{"queue", tabQueue},
		{"settings", tabSettings},
	} {
		for key, want := range map[rune]int{
			'1': tabHome, '2': tabNavis, '3': tabChats, '4': tabQueue, '5': tabSettings,
		} {
			m, _, _ := runningModel(t)
			m.goTab(start.tab)
			keyRunes(t, m, string(key))
			if got := m.activeTab(); got != want {
				t.Errorf("from %s: %q selected tab %d, want %d", start.name, key, got, want)
			}
		}
	}
}

// TestDigitStaysDataInTheEnqueueFlow: the yield the tabs keep is the one that
// protects real input — the staged enqueue's priority step, where "2" is a
// priority and must not switch tabs.
func TestDigitStaysDataInTheEnqueueFlow(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	keyRunes(t, m, "n")
	if m.mode != ModeInput {
		t.Fatalf("`n` did not open the enqueue flow: mode=%q", m.mode)
	}
	keyRunes(t, m, "priority task")
	keyEnter(m)
	keyRunes(t, m, "2")
	if m.input.String() != "2" {
		t.Fatalf("the priority step did not receive the digit: input=%q", m.input.String())
	}
	if m.activeTab() != tabQueue {
		t.Errorf("a digit in the priority step switched tabs to %d, want the queue", m.activeTab())
	}
}

// TestTranscriptIsNotDuplicated: a turn added while `current` is showing a
// thought is recorded in that thought's transcript, so re-attaching does not
// replay the turns already on screen. The bug: addTurn mirrored only liveID,
// which is empty on `current`, and the next loadTranscript re-seeded from the
// stale transcript.
func TestTranscriptIsNotDuplicated(t *testing.T) {
	m, _, _ := runningModel(t)
	m.goTab(tabChats)
	if m.currentID == "" {
		t.Fatal("current has no thought to steer")
	}

	before := len(m.chat.turns)
	m.addTurn(turn{role: TurnUser, text: "the steered line"})
	if got := len(m.chat.turns); got != before+1 {
		t.Fatalf("addTurn appended %d turns, want 1", got-before)
	}
	// Re-attaching renders the same conversation, not the old one plus the new.
	m.loadTranscript(m.currentID)
	count := 0
	for _, tr := range m.chat.turns {
		if tr.text == "the steered line" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the steered turn appears %d times after a re-attach, want 1", count)
	}
}

// TestFooterShowsStatusInPlaceOfTheName: a transient status borrows the footer's
// identity slot rather than repeating the status line above it, and hands the
// name back when it expires.
func TestFooterShowsStatusInPlaceOfTheName(t *testing.T) {
	m, _, _ := runningModel(t)
	m.naviLabel = "navi-label"
	resize(m, 120, 40)

	m.status = ""
	named := m.View()
	if !strings.Contains(named, "navi-label") {
		t.Fatalf("footer does not name the navi:\n%s", named)
	}

	m.status = "delivered to t1"
	withStatus := m.View()
	rows := strings.Split(withStatus, "\n")
	last := rows[len(rows)-1]
	if !strings.Contains(last, "delivered to t1") {
		t.Errorf("footer does not show the live status:\n%s", last)
	}
	// The footer is ONE bar: name on the left, status in the middle, hint on the
	// right (NAVI-661). All three coexist rather than replacing each other.
	if !strings.Contains(last, "navi-label") {
		t.Errorf("footer lost the navi name in favour of the status:\n%s", last)
	}
	if !strings.Contains(last, "to view keybinds") {
		t.Errorf("footer lost the keybind hint:\n%s", last)
	}
	// And it is on exactly one row: the status no longer repeats on a separate
	// status line above it.
	if got := strings.Count(withStatus, "delivered to t1"); got != 1 {
		t.Errorf("status rendered %d times, want 1 (one footer row):\n%s", got, withStatus)
	}
}

// TestStatusExpiresBackToTheName: the borrowed footer returns to the navi's name
// after the TTL, without the reader doing anything.
func TestStatusExpiresBackToTheName(t *testing.T) {
	m, _, _ := runningModel(t)
	m.naviLabel = "navi-label"
	m.status = "delivered to t1"

	// The expiry message is what the tick delivers.
	updated, _ := m.Update(statusExpiredMsg{shown: "delivered to t1"})
	m = updated.(*tuiModel)
	if m.status != "" {
		t.Fatalf("status still %q after expiry", m.status)
	}
	if !strings.Contains(m.View(), "navi-label") {
		t.Error("footer did not return to the navi's name after the status expired")
	}
}

// TestStatusExpiryDoesNotClearANewerMessage: a message that lands during the
// previous one's window keeps the line; only the current text may be cleared.
func TestStatusExpiryDoesNotClearANewerMessage(t *testing.T) {
	m, _, _ := runningModel(t)
	m.status = "the newer message"
	updated, _ := m.Update(statusExpiredMsg{shown: "the older message"})
	m = updated.(*tuiModel)
	if m.status != "the newer message" {
		t.Fatalf("a stale expiry cleared the current status: %q", m.status)
	}
}

// TestStatusArmsItsOwnExpiry: a dispatch that SETS a status returns the tick
// that will clear it, so no assignment site has to remember to schedule one.
func TestStatusArmsItsOwnExpiry(t *testing.T) {
	m, _, _ := runningModel(t)
	m.status = ""

	// `ctrl+l` on a queue with no filter reports "no filter to clear" — a
	// status-producing dispatch with no side effects on the fixture.
	m.mode = ModeList
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlL})
	if m.status == "" {
		t.Fatalf("precondition: the dispatch did not set a status (mode=%q)", m.mode)
	}
	if cmd == nil {
		t.Fatal("setting a status did not return an expiry command")
	}
	if statusTTL <= 0 {
		t.Errorf("statusTTL = %v, want a positive duration", statusTTL)
	}
	_ = time.Second
}

// TestEnqueueInputWraps: a long prompt wraps onto continuation lines with the
// cursor at the true end, rather than being cut off at the right edge.
//
// Same defect class as TestAssistantTurnsWrap, one screen over: the input body
// was a single truncate()d row, so the end of what the reader was composing was
// invisible — and a prompt is exactly the field people write paragraphs in.
func TestEnqueueInputWraps(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	resize(m, 80, 24)
	m.goTab(tabQueue)

	keyRunes(t, m, "n")
	long := "i want to test your thought queueing schedule. could you schedule two thoughts, " +
		"one that researches and one that summarises?"
	keyRunes(t, m, long)

	var body []string
	for _, l := range strings.Split(m.View(), "\n") {
		if strings.Contains(l, "summarises?") || strings.Contains(l, "one that researches") ||
			strings.Contains(l, "want to test") {
			body = append(body, l)
		}
		if displayWidth(l) > 80 {
			t.Errorf("line is %d columns, want <= 80", displayWidth(l))
		}
	}
	if len(body) < 2 {
		t.Fatalf("the prompt rendered on %d line(s); it should wrap:\n%s", len(body), m.View())
	}
	// The staged flow names its steps, so the screen reads as a form.
	if !strings.Contains(m.View(), "priority") {
		t.Errorf("the input screen does not show the staged steps:\n%s", m.View())
	}
	// The whole prompt is present, and the cursor is after the LAST word.
	if !strings.Contains(m.View(), "summarises?") {
		t.Errorf("the end of the prompt was lost:\n%s", m.View())
	}
	if !strings.Contains(m.View(), "summarises?"+m.theme.Marker("█")) {
		t.Errorf("the cursor is not at the end of the wrapped text:\n%s", m.View())
	}
}

// TestSteerBoxWrapsIntoItsInterior: the editor region is a five-row box and a
// long steer uses the rows it has, instead of being clipped to one line with an
// ellipsis while empty space sat beneath it.
func TestSteerBoxWrapsIntoItsInterior(t *testing.T) {
	m, _, _ := runningModel(t)
	m.theme = newThemeFor(false)
	resize(m, 80, 24)
	m.goTab(tabChats)

	const msg = "please focus on the failing tests and tell me why the datastore write is slow"
	keyRunes(t, m, msg)

	view := m.View()
	// Two distinct fragments of the message are on two different rows: the wrap
	// happened rather than a truncation.
	if !strings.Contains(view, "steer › please focus") {
		t.Errorf("the first wrapped row is missing:\n%s", view)
	}
	if !strings.Contains(view, "write is slow") {
		t.Errorf("the tail of the steer was clipped:\n%s", view)
	}
	if strings.Contains(view, "…") {
		t.Errorf("the steer was truncated instead of wrapped:\n%s", view)
	}
	for _, l := range strings.Split(view, "\n") {
		if displayWidth(l) > 80 {
			t.Errorf("line is %d columns, want <= 80: %q", displayWidth(l), l)
		}
	}
}

// TestHelpOverlayNeverClipsADescription: every binding's description renders in
// full in the `?` overlay, at every tab and at a width wide enough for two
// columns.
//
// The bug this pins was a MEASUREMENT mismatch, not a layout one: bindingCell
// padded the key to a fixed width that bindingWidth did not count, so the
// computed column was narrower than the rendered cell and every description was
// clipped to one character plus an ellipsis (`t…`, `h…`, `q…`). A test that only
// checked "the overlay contains the key" passed throughout; these two helpers
// have to agree, so the assertion is on the DESCRIPTIONS.
func TestHelpOverlayNeverClipsADescription(t *testing.T) {
	for _, w := range []int{100, 120, 160} {
		m, _, _ := runningModel(t)
		m.theme = newThemeFor(false)
		resize(m, w, 40)
		for _, tab := range []int{tabHome, tabNavis, tabChats, tabQueue, tabSettings} {
			m.goTab(tab)
			m.helpOpen = true
			view := m.View()
			groups := m.keyMapFor().FullHelp()
			for _, g := range groups {
				for _, b := range g {
					h := b.Help()
					if h.Desc == "" {
						continue
					}
					if !strings.Contains(view, h.Desc) {
						t.Errorf("width %d, tab %s: description %q is missing (clipped):\n%s",
							w, tabLabels[tab], h.Desc, view)
					}
				}
			}
		}
	}
}

// TestBindingWidthMatchesItsCell: the column measurement and the rendered cell
// must describe the same width. This is the invariant behind the clipping bug.
func TestBindingWidthMatchesItsCell(t *testing.T) {
	th := newThemeFor(false)
	km := chainKeys{km: defaultKeyMap()}
	for _, g := range km.FullHelp() {
		for _, b := range g {
			if bindingWidth(b) == 0 {
				continue
			}
			got := displayWidth(bindingCell(b, th))
			if got > bindingWidth(b) {
				t.Errorf("binding %q renders %d columns but measures %d: it will be clipped",
					b.Help().Key, got, bindingWidth(b))
			}
		}
	}
}
