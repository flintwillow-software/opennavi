package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// settingsModel builds a model on the settings tab with the given hub
// settings snapshot and a recording save callback.
func settingsModel(t *testing.T, s HubSettings) (*tuiModel, *[]HubSettings) {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	saved := &[]HubSettings{}
	m.SetHubSettings(func() (HubSettings, error) { return s, nil }, func(v HubSettings) error {
		*saved = append(*saved, v)
		return nil
	}, func(path string) error {
		m.status = "opened " + path
		return nil
	})
	m.goTab(tabSettings)
	resize(m, 120, 30)
	return m, saved
}

// TestSettingsShowsHubRows: the settings tab is the HUB's own settings — the
// UX doc's labelled rows (peers, favourites, default peer, default credential,
// theme, keymap, refresh, telemetry) — not a navi's config.
func TestSettingsShowsHubRows(t *testing.T) {
	m, _ := settingsModel(t, HubSettings{
		PeersPath:         "/home/op/.config/navi/peers.yaml",
		Favourites:        []string{"bastilli", "tutore"},
		DefaultPeer:       "bastilli",
		DefaultCredential: "user:operator",
		Theme:             "auto",
		Keymap:            "default",
		Refresh:           2 * time.Second,
		Telemetry:         "off",
	})
	out := m.View()
	for _, want := range []string{
		"peers", "/home/op/.config/navi/peers.yaml",
		"favourites", "bastilli, tutore",
		"default peer", "default credential", "user:operator",
		"theme", "auto", "keymap", "default", "refresh", "2s", "telemetry", "off",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("settings tab missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Openrouter") || strings.Contains(out, "provider") {
		t.Errorf("settings tab shows a navi's config:\n%s", out)
	}
}

// TestSettingsSaysWhenUnwired: with no hub settings seam installed the page
// says so rather than rendering invented values.
func TestSettingsSaysWhenUnwired(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.goTab(tabSettings)
	out := m.View()
	if !strings.Contains(out, "no hub settings wired") {
		t.Errorf("unwired settings tab does not say so:\n%s", out)
	}
}

// TestSettingsToggleThemePersists: `enter` on the theme row cycles
// auto → dark → light → auto and each change is persisted through the save
// callback.
func TestSettingsToggleThemePersists(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Theme: "auto", Telemetry: "off", Keymap: "default"})
	// Select the theme row (peers, favourites, default peer, default
	// credential, theme).
	for i := 0; i < 4; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 4 {
		t.Fatalf("settingsSel = %d, want the theme row (4)", m.settingsSel)
	}
	keyEnter(m)
	if len(*saved) != 1 || (*saved)[0].Theme != "dark" {
		t.Fatalf("after first toggle: %+v", *saved)
	}
	keyEnter(m)
	if (*saved)[1].Theme != "light" {
		t.Errorf("second toggle = %q, want light", (*saved)[1].Theme)
	}
	keyEnter(m)
	if (*saved)[2].Theme != "auto" {
		t.Errorf("third toggle = %q, want auto", (*saved)[2].Theme)
	}
}

// TestSettingsToggleTelemetry: telemetry toggles off ↔ on and persists.
func TestSettingsToggleTelemetry(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Theme: "auto", Telemetry: "off"})
	for i := 0; i < 7; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 7 {
		t.Fatalf("settingsSel = %d, want the telemetry row (7)", m.settingsSel)
	}
	keyEnter(m)
	if len(*saved) != 1 || (*saved)[0].Telemetry != "on" {
		t.Fatalf("telemetry after toggle = %+v, want on", *saved)
	}
	keyEnter(m)
	if (*saved)[1].Telemetry != "off" {
		t.Errorf("telemetry after second toggle = %q, want off", (*saved)[1].Telemetry)
	}
}

// TestSettingsEditDefaultPeerPersists: `enter` on an editable row opens an
// in-place field; typing + enter saves the value and persists it, esc
// cancels without saving.
func TestSettingsEditDefaultPeerPersists(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Theme: "auto", DefaultPeer: "old"})
	for i := 0; i < 2; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 2 {
		t.Fatalf("settingsSel = %d, want the default-peer row (2)", m.settingsSel)
	}
	keyEnter(m)
	if !m.settingsEditing {
		t.Fatal("enter did not open the in-place edit field")
	}
	if m.settingsInput != "old" {
		t.Errorf("edit field seeded with %q, want old", m.settingsInput)
	}
	// Clear and type a new value.
	for i := 0; i < 3; i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	keyRunes(t, m, "bastilli")
	if !strings.Contains(m.View(), "bastilli") {
		t.Errorf("the edit field does not show the typed text:\n%s", m.View())
	}
	keyEnter(m)
	if m.settingsEditing {
		t.Error("enter did not close the edit field")
	}
	if len(*saved) != 1 || (*saved)[0].DefaultPeer != "bastilli" {
		t.Fatalf("saved = %+v, want default peer bastilli", *saved)
	}

	// esc cancels an edit without persisting.
	keyEnter(m)
	keyRunes(t, m, "junk")
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.settingsEditing {
		t.Error("esc did not cancel the edit")
	}
	if len(*saved) != 1 {
		t.Errorf("esc still persisted: %+v", *saved)
	}
}

// TestSettingsEditFavourites: the favourites row edits the comma-separated pin
// list.
func TestSettingsEditFavourites(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Favourites: []string{"a"}})
	keyRunes(t, m, "j") // favourites row
	keyEnter(m)
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	keyRunes(t, m, "bastilli, tutore ,")
	keyEnter(m)
	if len(*saved) != 1 {
		t.Fatalf("not persisted: %+v", *saved)
	}
	got := (*saved)[0].Favourites
	if len(got) != 2 || got[0] != "bastilli" || got[1] != "tutore" {
		t.Errorf("favourites = %v, want [bastilli tutore]", got)
	}
}

// TestSettingsEditRefreshValidates: a bad refresh duration is refused on the
// status line and keeps the field open rather than saving nonsense.
func TestSettingsEditRefreshValidates(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Refresh: 2 * time.Second})
	for i := 0; i < 6; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 6 {
		t.Fatalf("settingsSel = %d, want the refresh row (6)", m.settingsSel)
	}
	keyEnter(m)
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	keyRunes(t, m, "5") // "2s" -> "2" -> "25"? build an invalid value instead
	m.settingsInput = "notaduration"
	keyEnter(m)
	if len(*saved) != 0 {
		t.Fatalf("a bad refresh duration was persisted: %+v", *saved)
	}
	if !m.settingsEditing {
		t.Error("a bad value closed the field; it should stay open to correct")
	}
	if !strings.Contains(m.status, "bad duration") {
		t.Errorf("status = %q, want a bad-duration message", m.status)
	}
	// Correct it: 5s saves.
	m.settingsInput = "5s"
	keyEnter(m)
	if len(*saved) != 1 || (*saved)[0].Refresh != 5*time.Second {
		t.Errorf("saved = %+v, want refresh 5s", *saved)
	}
}

// TestSettingsEditDefaultCredential: the default-credential row edits the
// reference (never a key's contents).
func TestSettingsEditDefaultCredential(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{DefaultCredential: "user:operator"})
	for i := 0; i < 3; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 3 {
		t.Fatalf("settingsSel = %d, want the default-credential row (3)", m.settingsSel)
	}
	keyEnter(m)
	m.settingsInput = "token_env:NAVI_TOKEN"
	keyEnter(m)
	if len(*saved) != 1 || (*saved)[0].DefaultCredential != "token_env:NAVI_TOKEN" {
		t.Errorf("saved credential = %+v", *saved)
	}
}

// TestSettingsOpenPeersInEditor: `e` (and enter on the peers row) opens the
// peer list in $EDITOR through the callback; the hub never edits it itself.
func TestSettingsOpenPeersInEditor(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	var opened []string
	m.SetHubSettings(
		func() (HubSettings, error) { return HubSettings{PeersPath: "/etc/navi/peers.yaml"}, nil },
		func(HubSettings) error { return nil },
		func(path string) error { opened = append(opened, path); return nil },
	)
	m.goTab(tabSettings)
	keyRunes(t, m, "e")
	if len(opened) != 1 || opened[0] != "/etc/navi/peers.yaml" {
		t.Fatalf("e opened %v, want the peers path", opened)
	}
	// The peers row is row 0; enter on it opens too.
	keyEnter(m)
	if len(opened) != 2 || opened[1] != "/etc/navi/peers.yaml" {
		t.Errorf("enter on the peers row opened %v", opened)
	}
}

// TestSettingsOpenWithoutEditorSaysSo: with no editor callback the path goes
// on the status line so it can be opened by hand — never a silent no-op.
func TestSettingsOpenWithoutEditorSaysSo(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.SetHubSettings(func() (HubSettings, error) { return HubSettings{PeersPath: "/x/peers.yaml"}, nil }, nil, nil)
	m.goTab(tabSettings)
	keyRunes(t, m, "e")
	if !strings.Contains(m.status, "/x/peers.yaml") {
		t.Errorf("status = %q, want the path named", m.status)
	}
}

// TestSettingsEditWithoutStoreSaysSo: without a save callback the edit stays in
// memory and the status line says it was not saved — never a silent
// persistence promise.
func TestSettingsEditWithoutStoreSaysSo(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.SetHubSettings(func() (HubSettings, error) { return HubSettings{Theme: "auto"}, nil }, nil, nil)
	m.goTab(tabSettings)
	keyEnter(m) // theme row is row 4; move there
	for i := 0; i < 4; i++ {
		keyRunes(t, m, "j")
	}
	keyEnter(m)
	if !strings.Contains(m.status, "not saved") {
		t.Errorf("status = %q, want a not-saved note", m.status)
	}
}

// TestSettingsReportLoadFailure: a settings read failure is reported rather
// than pretending there are no settings.
func TestSettingsReportLoadFailure(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.SetHubSettings(func() (HubSettings, error) { return HubSettings{}, errTestSettings }, nil, nil)
	m.goTab(tabSettings)
	if !strings.Contains(m.View(), "settings read failed") {
		t.Errorf("settings page does not report the read failure:\n%s", m.View())
	}
}

var errTestSettings = errString("permission denied: settings.yaml")

type errString string

func (e errString) Error() string { return string(e) }

// TestSettingsKeymapToggleAndEdit: keymap is editable (default ↔ vim-like) and
// refuses an unknown value.
func TestSettingsKeymapToggleAndEdit(t *testing.T) {
	m, saved := settingsModel(t, HubSettings{Keymap: "default"})
	for i := 0; i < 5; i++ {
		keyRunes(t, m, "j")
	}
	if m.settingsSel != 5 {
		t.Fatalf("settingsSel = %d, want the keymap row (5)", m.settingsSel)
	}
	keyEnter(m)
	m.settingsInput = "bogus"
	keyEnter(m)
	if len(*saved) != 0 {
		t.Fatalf("a bad keymap was persisted: %+v", *saved)
	}
	m.settingsInput = "vim-like"
	keyEnter(m)
	if len(*saved) != 1 || (*saved)[0].Keymap != "vim-like" {
		t.Errorf("saved keymap = %+v", *saved)
	}
}

// TestSettingsQuit: `q` quits from the settings tab.
func TestSettingsQuit(t *testing.T) {
	m, _ := settingsModel(t, HubSettings{})
	if quit := m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}); !quit {
		t.Error("`q` did not quit from the settings tab")
	}
}

// TestSettingsHelpOverlayStillPhrasesQuestionMark: `?` opens help when no
// edit field is focused; while editing it is text.
func TestSettingsHelpWhileEditingIsText(t *testing.T) {
	m, _ := settingsModel(t, HubSettings{DefaultPeer: ""})
	keyRunes(t, m, "j")
	keyRunes(t, m, "j")
	keyEnter(m) // open the default-peer field
	keyRunes(t, m, "?")
	if m.helpOpen {
		t.Error("`?` opened help while the settings edit field was focused")
	}
	if m.settingsInput != "?" {
		t.Errorf("`?` was not typed into the field: %q", m.settingsInput)
	}
}
