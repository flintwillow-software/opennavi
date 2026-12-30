package tui

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/flintwillow-software/opennavi/thought"
)

// This is the render test seam (ADR 0038, NAVI-588): rendering is asserted
// against golden files at fixed terminal sizes, so a later slice that
// rewrites rendering shows up as a reviewable diff rather than a wall of
// changed substring assertions.
//
// Golden files are the contract for "what the TUI looks like at this size".
// They are escape-free by construction: the harness builds an uncoloured
// theme, so a leaked escape code fails the golden comparison and the colour
// layer can be tested separately (see TestNoColorProducesNoEscapes).

// update regenerates the golden files instead of comparing against them.
// Run: go test ./portal/tui/ -update
//
// The flag is looked up rather than registered. `teatest` (program_test.go)
// pulls in charmbracelet/x/exp/golden, whose package init claims `-update`, and
// a second registration panics with "flag redefined: update" — at init time if
// we register at package level, and after flag.Parse if we register lazily.
// Asking the flag set for the value keeps the `-update` spelling every existing
// invocation uses, whichever package claimed the name.
func updateGolden() bool {
	f := flag.Lookup("update")
	if f == nil {
		return false
	}
	return flagValueIsTrue(f.Value.String())
}

// flagValueIsTrue reports whether a bool flag's textual value is on. The flag
// package renders a set bool flag as "true" and an unset one as its default.
func flagValueIsTrue(s string) bool {
	switch s {
	case "true", "1", "t", "TRUE", "True":
		return true
	}
	return false
}

// goldenDir is where the fixed-size renders live.
const goldenDir = "testdata/golden"

// fixedSizes are the form factors the issue names, plus the split boundary:
// the standard form at 80, the wide form at 120, the narrow form at 60, and
// one below the floor to pin the too-narrow notice.
var fixedSizes = []struct {
	name string
	w, h int
}{
	{"standard_80x24", 80, 24},
	{"wide_120x40", 120, 40},
	{"narrow_60x20", 60, 20},
	{"below_floor_50x20", 50, 20},
	{"tiny_40x10", 40, 10},
}

// newGoldenModel builds a model over a fixed, deterministic fixture: two
// thoughts in different states with a running one carrying an activity
// preview, so a golden render exercises the list, the badges, and the
// Output column (NAVI-702) rather than an empty screen.
func newGoldenModel(t *testing.T) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	// Plain output: the golden files must not carry escape codes.
	m.theme = newThemeFor(false)
	_ = m.Init()

	// Enqueue requires a pending status; the running state is a live overlay
	// (the badge below), exactly as the real stream supplies it.
	running := th("t-run", 2)
	running.Prompt = "summarise the release notes"
	if err := q.Enqueue(running); err != nil {
		t.Fatal(err)
	}
	pending := th("t-pending", 4)
	pending.Prompt = "draft the migration guide"
	// A declared dependency, so home renders its CHAIN GRID rather than the
	// flat fallback (NAVI-661). Without an edge there is no chain to draw and
	// the golden would pin the fallback instead of the new screen.
	pending.DependsOn = []string{"t-run"}
	if err := q.Enqueue(pending); err != nil {
		t.Fatal(err)
	}
	drain(m)

	// A live overlay on the running thought, so the row shows status and an
	// activity preview (the Output column) rather than only declared fields.
	m.setBadge("t-run", func(b *badge) {
		b.status = string(thought.ThoughtRunning)
		b.activity = "⚙ note_write"
	})
	m.setBadge("t-pending", func(b *badge) {
		b.status = string(thought.ThoughtPending)
	})
	// The home tab is the fleet grid (NAVI-747): pin two favourite navis so
	// the home golden renders boxes rather than the empty state. The clock is
	// fixed so the stale box's "last seen" age is deterministic.
	now := time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC)
	m.nowFn = func() time.Time { return now }
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.51:8090",
				Status: "busy", Queue: "2 running · 3 pending", Memory: "41%", MemNotes: "1.2k", Favourite: true},
			{Name: "tutore", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.52:8090",
				Status: "down", Stale: true, LastSeen: now.Add(-4 * time.Minute),
				Queue: "0/0", Memory: "12%", MemNotes: "380", Favourite: true},
			{Name: "keeper", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.53:8090",
				Status: "idle", Queue: "0/0", Memory: "8%", MemNotes: "42"},
		}
	}, nil)
	return m
}

// goldenTimePattern matches the leading date of a rendered timestamp — the
// list's "Updated at" column renders `2006-01-02 15:04:05Z` (portal/view), and
// the column truncates it, so this matches both the full date and the
// truncated `2026-11-2` form.
//
// A golden render MUST NOT depend on the wall clock. The thought's UpdatedAt is
// stamped with time.Now() by the queue on every enqueue (thought/thought.go),
// so the fixture cannot pin it, and a stored golden therefore encodes the day
// it was generated — which fails for everyone at the next date rollover. That
// is not hypothetical: it blocked every PR the day after these goldens were
// written. Normalising the date to a constant keeps the column's presence and
// width under test while making the comparison stable.
var goldenTimePattern = regexp.MustCompile(`\d{4}-\d{2}-\d{1,2}(?: \d{2}:\d{2}:\d{2}Z)?`)

// normalizeGolden replaces a rendered timestamp with a constant, so a golden
// is stable across days AND across the second a test happens to run in (the
// detail pane now renders a thought's UpdatedAt, which carries a time of day).
// Applied on both write and compare, so the stored files are already
// normalised.
func normalizeGolden(s string) string {
	return goldenTimePattern.ReplaceAllString(s, "YYYY-MM-DD")
}

// checkGolden compares got against testdata/golden/<name>.txt, writing it
// when -update is set.
func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	got = normalizeGolden(got)
	path := filepath.Join(goldenDir, name+".txt")
	if updateGolden() {
		if err := os.MkdirAll(goldenDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with -update to create it)", path, err)
	}
	if got != string(want) {
		t.Errorf("render differs from %s\n--- want ---\n%s\n--- got ---\n%s", path, string(want), got)
	}
}

// TestGoldenRendersAtFixedSizes pins the whole frame at each form factor for
// every screen, so a change to one screen shows up as a diff against its own
// golden rather than against a screen it shares a size with. It is the seam
// every later rendering change is reviewed against.
func TestGoldenRendersAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			// The list is no longer the default screen (home is, ADR 0038
			// decision 3), so it is reached explicitly.
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			showList(m)
			checkGolden(t, "list_"+size.name, m.View())
		})
	}
}

// TestGoldenHomeAtFixedSizes pins the HOME tab: the fleet grid of favourite
// navis (NAVI-747) — a box per favourite with name, status word and dot,
// queue stats and memory stats, packed at natural width one band per row.
func TestGoldenHomeAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			checkGolden(t, "home_"+size.name, m.View())
		})
	}
}

// TestGoldenHomeEmptyAtFixedSizes pins home's EMPTY state: no favourite navis,
// so home says so and points at the navis tab rather than drawing an empty
// grid.
func TestGoldenHomeEmptyAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.SetPeers(func() []PeerRow {
				return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"}}
			}, nil)
			resize(m, size.w, size.h)
			checkGolden(t, "home_empty_"+size.name, m.View())
		})
	}
}

// TestGoldenNavisAtFixedSizes pins the navis tab's fleet directory (NAVI-748;
// UX doc §2): the table's columns, the favourite star, the relay row's scopes
// in place of queue/memory.
func TestGoldenNavisAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.SetPeers(func() []PeerRow {
				return []PeerRow{
					{Name: "bastilli", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.51:8090",
						Status: "busy", Queue: "2 running · 3 pending", QueueShort: "2/3", Memory: "41%", MemNotes: "1.2k", Favourite: true},
					{Name: "keeper", Kind: "navi", Via: "relay:home", Endpoint: "keeper.tail:8090",
						Status: "idle", Queue: "0/0", QueueShort: "0/0", Memory: "12%", MemNotes: "380"},
					{Name: "home-relay", Kind: "relay", Via: "local", Endpoint: "relay.flintwillow.software",
						Status: "idle", Scopes: "team/alpha"},
				}
			}, nil)
			m.goTab(tabNavis)
			resize(m, size.w, size.h)
			checkGolden(t, "navis_"+size.name, m.View())
		})
	}
}

// TestGoldenNaviPageAtFixedSizes pins the pushed navi page (NAVI-748; UX doc
// §2a): the four regions stacked — dag, running, queue, config.
func TestGoldenNaviPageAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.SetPeers(func() []PeerRow {
				return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"}}
			}, nil)
			m.goTab(tabNavis)
			keyEnter(m)
			resize(m, size.w, size.h)
			checkGolden(t, "navipage_"+size.name, m.View())
		})
	}
}

// TestGoldenChatsAtFixedSizes pins the chats tab (NAVI-749; UX doc §3): the
// foreground conversations table — navi, thought, status, last reply — and its
// empty state when there is no chat.
func TestGoldenChatsAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := chatsModel(t)
			m.theme = newThemeFor(false)
			m.nowFn = func() time.Time { return time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC) }
			m.setBadge("live", func(b *badge) { b.at = time.Date(2026, 12, 23, 12, 9, 0, 0, time.UTC) })
			m.goTab(tabChats)
			resize(m, size.w, size.h)
			checkGolden(t, "chats_"+size.name, m.View())
		})
	}
}

// TestGoldenChatsEmptyAtFixedSizes pins the chats tab's empty state: no chats
// → one line and the `n` hint.
func TestGoldenChatsEmptyAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.goTab(tabChats)
			resize(m, size.w, size.h)
			checkGolden(t, "chats_empty_"+size.name, m.View())
		})
	}
}

// TestGoldenSettingsAtFixedSizes pins the settings tab (NAVI-751; UX doc §5):
// the hub's own settings — peers, favourites, default peer, default
// credential, theme, keymap, refresh, telemetry — with the selected row
// marked.
func TestGoldenSettingsAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.SetHubSettings(
				func() (HubSettings, error) {
					return HubSettings{
						PeersPath:         "/home/op/.config/navi/peers.yaml",
						Favourites:        []string{"bastilli", "tutore"},
						DefaultPeer:       "bastilli",
						DefaultCredential: "user:operator",
						Theme:             "auto",
						Keymap:            "default",
						Refresh:           2 * time.Second,
						Telemetry:         "off",
					}, nil
				},
				func(HubSettings) error { return nil },
				func(string) error { return nil },
			)
			m.goTab(tabSettings)
			resize(m, size.w, size.h)
			checkGolden(t, "settings_"+size.name, m.View())
		})
	}
}

// TestGoldenActionMenuAtFixedSizes pins the leader menu (`ctrl+a`): the
// focused object's declared actions, which is how an action is reached while
// the steer input owns the keyboard (NAVI-587's keymap resolution).
func TestGoldenActionMenuAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			m.homeID = "t-run"
			m.loadTranscript("t-run")
			resize(m, size.w, size.h)
			m.openActionMenu()
			if !m.menuOpen {
				t.Fatal("action menu did not open for the running thought")
			}
			checkGolden(t, "menu_"+size.name, m.View())
		})
	}
}

// TestGoldenLiveChatAtFixedSizes pins the chat window, which is the screen
// with the most layout logic (tail window, wrapping, per-role styling).
func TestGoldenLiveChatAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		if size.w < narrowFloor {
			continue // the chat is not reachable below the floor
		}
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			showList(m)
			m.sel = 0
			_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
			if m.mode != ModeLive {
				t.Fatalf("did not enter live view, mode=%s", m.mode)
			}
			// Give the conversation a shape worth pinning: a reasoning turn, an
			// assistant turn with wrapping, a collapsed tool block, and a
			// system line, so the golden exercises every role rather than an
			// almost-empty viewport.
			m.chat.reset([]turn{
				{role: TurnUser, text: "summarise the release notes"},
				{role: TurnThinking, text: "the user wants the highlights, not every commit"},
				{role: TurnAssistant, text: "Here are the highlights:\n1. terminal sizing\n2. rune-correct columns"},
				{role: TurnTool, tool: "note_write", toolIn: `{"title":"summary"}`, toolOut: "wrote summary", collapsed: true},
				{role: TurnSystem, text: "turn_end"},
			})
			checkGolden(t, "live_"+size.name, m.View())
		})
	}
}

// TestGoldenOpenedThoughtAtFixedSizes pins the OPENED-thought view (NAVI-591):
// the shared chat component plus the object's declared detail fields. The
// wide form sits the detail beside the chat, the standard form below it, and
// the narrow form collapses it — the panes never overflow at any size.
func TestGoldenOpenedThoughtAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			m.enterLive("t-run")
			if m.mode != ModeLive {
				t.Fatalf("did not enter the opened-thought view, mode=%s", m.mode)
			}
			m.chat.reset([]turn{
				{role: TurnUser, text: "summarise the release notes"},
				{role: TurnAssistant, text: "Here are the highlights:\n1. terminal sizing\n2. rune-correct columns"},
			})
			checkGolden(t, "opened_"+size.name, m.View())
		})
	}
}

// TestGoldenHelpOverlayAtFixedSizes pins the full-screen help overlay (`?`).
// It is GENERATED from the keymap (NAVI-593), so this golden is also the check
// that the generated help is legible at each form factor — the narrow case is
// where a hand-kept help line used to overflow.
func TestGoldenHelpOverlayAtFixedSizes(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			// `?` is typable while the steer input is focused, so the overlay
			// is reached from the blurred state.
			m.inputFocused = false
			_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
			if !m.helpOpen {
				t.Fatal("? did not open the help overlay")
			}
			checkGolden(t, "help_"+size.name, m.View())
		})
	}
}

// TestFrameIsExactlyTerminalSized is the "fills the terminal" contract: the
// render is exactly height lines, each exactly width display columns. It is
// asserted directly rather than through a golden so a failure names the
// dimension that broke.
func TestFrameIsExactlyTerminalSized(t *testing.T) {
	for _, size := range fixedSizes {
		t.Run(size.name, func(t *testing.T) {
			m := newGoldenModel(t)
			resize(m, size.w, size.h)
			out := m.View()
			lines := strings.Split(out, "\n")
			if len(lines) != size.h {
				t.Errorf("height = %d lines, want %d", len(lines), size.h)
			}
			for i, l := range lines {
				if w := displayWidth(l); w != size.w {
					t.Errorf("line %d width = %d cols, want %d: %q", i, w, size.w, l)
				}
			}
		})
	}
}

// TestNoColorProducesNoEscapes is the NO_COLOR contract: an uncoloured theme
// renders the same text with no escape sequences, so the golden files are
// plain text and a colour bug cannot hide in them.
func TestNoColorProducesNoEscapes(t *testing.T) {
	m := newGoldenModel(t)
	resize(m, 100, 30)
	plain := m.View()
	if strings.ContainsRune(plain, 0x1b) {
		t.Errorf("uncoloured render contains an escape sequence:\n%q", plain)
	}

	// And the coloured theme DOES emit escapes, so the test above is not
	// passing merely because styling is broken everywhere. The profile is
	// forced because a test process has no TTY and lipgloss would otherwise
	// correctly choose Ascii (no colour) for it.
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	m.theme = newThemeFor(true)
	colored := m.View()
	if !strings.ContainsRune(colored, 0x1b) {
		t.Error("coloured render has no escape sequences; styling is not being applied")
	}
	// The visible text is the same either way: colour is decoration.
	if stripANSI(colored) != plain {
		t.Errorf("colour changed the text, not just the styling:\nplain: %q\ncolor: %q", plain, stripANSI(colored))
	}
}

// stripANSI removes escape sequences so styled and plain renders can be
// compared by their visible text.
func stripANSI(s string) string {
	var b strings.Builder
	inEsc := false
	for _, r := range s {
		switch {
		case inEsc:
			// An SGR sequence ends at 'm'; other CSI sequences at a letter.
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEsc = false
			}
		case r == 0x1b:
			inEsc = true
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
