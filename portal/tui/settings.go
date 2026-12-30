package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// The settings tab (NAVI-751; UX doc §5 "Settings — the hub's own settings"):
// the HUB's own settings, editable in place and persisted to the hub's
// settings.yaml (hub/settings.go). It is about the hub, not any navi — a
// navi's provider, model, queue concurrency and webhook path are the navi's,
// and they show read-only on its page's config region (NAVI-748).
//
// The TUI does not import the hub: the caller supplies a snapshot getter, a
// persist callback and an "$EDITOR open" callback through SetHubSettings, the
// same shape SetPeers uses for the fleet.
//
// Rows (the UX doc's page, plus the default credential the issue names):
//
//	peers               <config>/peers.yaml      [edit]
//	favourites          bastilli, tutore         [edit]
//	default peer        bastilli                 [change]
//	default credential  user:operator            [change]
//	theme               auto | dark | light      [toggle]
//	keymap              default | vim-like       [change]
//	refresh             2s                       [edit]
//	telemetry           off | on                 [toggle]

// HubSettings is a snapshot of the hub's settings (hub/settings.go's
// Settings), the fields the settings tab shows and edits. It is a plain value
// so the caller (hub) maps to and from its own document.
type HubSettings struct {
	// PeersPath is the peer list's path, shown on the peers row. The hub does
	// not edit the file itself: the row's action opens it in $EDITOR.
	PeersPath string
	// Favourites is the local pin list home renders.
	Favourites []string
	// DefaultPeer is the peer an `opennavi portal <name>` command uses when no
	// --url and no --peer is given.
	DefaultPeer string
	// DefaultCredential is a credential REFERENCE (never a key) shown on its
	// row: empty when unset, a principal ref, or `token_env:<VAR>`.
	DefaultCredential string
	// Theme is auto | dark | light.
	Theme string
	// Keymap is default | vim-like.
	Keymap string
	// Refresh is how often the hub refreshes its peers.
	Refresh time.Duration
	// Telemetry is off | on.
	Telemetry string
}

// SetHubSettings installs the hub's settings seam: load reads the current
// snapshot, save persists an edited one, openEditor opens a file in $EDITOR
// (the peers row). Each may be nil: a nil load shows "no hub settings wired";
// a nil save edits in memory only and says so; a nil openEditor puts the path
// on the status line so it can be opened by hand — never a silent no-op.
func (m *tuiModel) SetHubSettings(load func() (HubSettings, error), save func(HubSettings) error, openEditor func(path string) error) {
	m.settingsLoad = load
	m.settingsSave = save
	m.settingsOpenEditor = openEditor
	m.loadHubSettings()
}

// loadHubSettings reads the hub settings snapshot when the tab is entered (or
// after an edit). It is called once per entry, not per frame.
func (m *tuiModel) loadHubSettings() {
	m.settingsLoaded = true
	m.settingsErr = nil
	if m.settingsLoad == nil {
		m.hubSettings = nil
		return
	}
	s, err := m.settingsLoad()
	if err != nil {
		m.settingsErr = err
		m.hubSettings = nil
		return
	}
	m.hubSettings = &s
	m.applyThemeSetting(s.Theme)
	if m.settingsSel >= len(settingsRows(*m.hubSettings)) {
		m.settingsSel = 0
	}
}

// applyThemeSetting applies the hub's theme setting to the renderer: `auto`
// leaves lipgloss' terminal-background detection alone, `dark`/`light` force
// the adaptive palette's side. The theme is rebuilt only when the model is
// rendering colour (a plain/golden model stays plain, so NO_COLOR and tests
// keep their escape-free output).
func (m *tuiModel) applyThemeSetting(setting string) {
	switch setting {
	case "dark":
		lipgloss.SetHasDarkBackground(true)
	case "light":
		lipgloss.SetHasDarkBackground(false)
	default:
		// auto: leave the detection as it is.
		m.theme.applyAuto()
		return
	}
	if m.theme.colored {
		m.theme = newThemeFor(true)
	}
}

// applyAuto re-enables the terminal background detection after a forced
// dark/light choice is changed back to auto.
func (t *theme) applyAuto() {
	if t.colored {
		*t = newThemeFor(true)
	}
}

// settingsRow is one labelled row of the settings page.
type settingsRow struct {
	key    string
	label  string
	value  string
	action string // "[edit]" / "[change]" / "[toggle]" / "[open]"
	// editable / togglable say what `enter` on the row does.
	editable bool
	toggle   bool
	open     bool
}

// settingsRows builds the page's rows from the snapshot. The order is the UX
// doc's, with the default credential the issue names beside the default peer.
func settingsRows(s HubSettings) []settingsRow {
	peers := s.PeersPath
	if peers == "" {
		peers = peersPathHint()
	}
	favs := strings.Join(s.Favourites, ", ")
	if strings.TrimSpace(favs) == "" {
		favs = "—"
	}
	defaultPeer := s.DefaultPeer
	if defaultPeer == "" {
		defaultPeer = "—"
	}
	cred := s.DefaultCredential
	if cred == "" {
		cred = "—"
	}
	theme := s.Theme
	if theme == "" {
		theme = "auto"
	}
	keymap := s.Keymap
	if keymap == "" {
		keymap = "default"
	}
	refresh := s.Refresh.String()
	if s.Refresh <= 0 {
		refresh = "2s"
	}
	telemetry := s.Telemetry
	if telemetry == "" {
		telemetry = "off"
	}
	return []settingsRow{
		{key: "peers", label: "peers", value: peers, action: "[open]", open: true},
		{key: "favourites", label: "favourites", value: favs, action: "[edit]", editable: true},
		{key: "default_peer", label: "default peer", value: defaultPeer, action: "[change]", editable: true},
		{key: "default_credential", label: "default credential", value: cred, action: "[change]", editable: true},
		{key: "theme", label: "theme", value: theme, action: "[toggle]", toggle: true},
		{key: "keymap", label: "keymap", value: keymap, action: "[change]", editable: true},
		{key: "refresh", label: "refresh", value: refresh, action: "[edit]", editable: true},
		{key: "telemetry", label: "telemetry", value: telemetry, action: "[toggle]", toggle: true},
	}
}

// bodySettings renders the settings tab: the hub's own settings, one labelled
// row each, the selected row marked, and the row being edited shown as an
// input field. With no wiring it says so rather than a blank page.
func (m *tuiModel) bodySettings(f frame) []string {
	out := []string{
		"",
		" " + m.theme.Title("settings"),
		"",
	}
	if !m.settingsLoaded && m.hubSettings == nil {
		m.loadHubSettings()
	}
	switch {
	case m.settingsErr != nil:
		out = append(out, " "+m.theme.Subtle("settings read failed: ")+
			truncate(sanitizeLine(m.settingsErr.Error()), maxInt(1, f.innerWidth()-26), "…"))
	case m.hubSettings == nil:
		out = append(out, " "+m.theme.Subtle("no hub settings wired — the hub owns settings.yaml"))
	default:
		rows := settingsRows(*m.hubSettings)
		if m.settingsSel >= len(rows) {
			m.settingsSel = len(rows) - 1
		}
		if m.settingsSel < 0 {
			m.settingsSel = 0
		}
		labelW := 20
		if f.innerWidth() < 60 {
			labelW = 12
		}
		actionW := 10
		for i, r := range rows {
			mark := " "
			if i == m.settingsSel {
				mark = m.theme.Marker("▸")
			}
			if i == m.settingsSel && m.settingsEditing {
				// The row being edited becomes the field: the value is the
				// buffer with the caret at its end, and the action hint says
				// how to commit or abandon.
				field := m.settingsInput + m.theme.Marker("█")
				out = append(out, " "+mark+fit(m.theme.Title(r.label), labelW)+" "+
					field+m.theme.Subtle("  enter save · esc cancel"))
				continue
			}
			// " " + mark + label + " " + value + " " + action
			valW := f.innerWidth() - labelW - actionW - 5
			if valW < 4 {
				valW = 4
			}
			line := " " + mark + fit(m.theme.Subtle(r.label), labelW) + " " +
				fit(sanitizeLine(r.value), valW) + " " + m.theme.Subtle(fit(r.action, actionW))
			out = append(out, truncate(line, f.innerWidth()-1, "…"))
		}
	}
	return padBody(out, f.bodyHeight())
}

// settingsKey routes the keyboard on the settings tab (UX doc §5): arrows/jk
// walk the rows, `enter` edits or toggles the selected row, `e` opens the peer
// list in $EDITOR, `esc` leaves an edit (or the tab via the generic path), `q`
// quits. While a row is being edited its field owns the keyboard, like the
// filter bar.
func (m *tuiModel) settingsKey(k tea.KeyMsg) bool {
	if m.settingsEditing {
		switch k.String() {
		case "ctrl+c":
			return true
		case "esc", "escape":
			m.settingsEditing = false
			m.settingsInput = ""
		case "enter":
			m.commitSettingsEdit()
		case "backspace":
			if r := []rune(m.settingsInput); len(r) > 0 {
				m.settingsInput = string(r[:len(r)-1])
			}
		case "up", "down", "tab":
			// No cursor movement in the field yet.
		default:
			if len(k.Runes) > 0 {
				m.settingsInput += string(k.Runes)
			}
		}
		return false
	}
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	rows := []settingsRow{}
	if m.hubSettings != nil {
		rows = settingsRows(*m.hubSettings)
	}
	switch k.String() {
	case "up", "k":
		if m.settingsSel > 0 {
			m.settingsSel--
		}
	case "down", "j":
		if m.settingsSel < len(rows)-1 {
			m.settingsSel++
		}
	case "enter":
		if m.settingsSel >= 0 && m.settingsSel < len(rows) {
			m.activateSettingsRow(rows[m.settingsSel])
		}
	case "e":
		m.openPeersInEditor()
	case "esc", "escape":
		return false
	case "a":
		m.openActionMenu()
	default:
		return false
	}
	return false
}

// activateSettingsRow performs the selected row's action: a togglable row
// cycles its value and persists it; an editable row opens its field with the
// current value; the peers row opens the file in $EDITOR.
func (m *tuiModel) activateSettingsRow(r settingsRow) {
	switch {
	case r.open:
		m.openPeersInEditor()
	case r.toggle:
		m.toggleSettingsRow(r.key)
	case r.editable:
		m.settingsEditing = true
		if r.value == "—" {
			m.settingsInput = ""
		} else {
			m.settingsInput = r.value
		}
	}
}

// toggleSettingsRow cycles a togglable setting and persists it: theme
// auto → dark → light → auto; telemetry off → on → off; keymap toggles
// default ↔ vim-like.
func (m *tuiModel) toggleSettingsRow(key string) {
	if m.hubSettings == nil {
		return
	}
	switch key {
	case "theme":
		switch m.hubSettings.Theme {
		case "auto", "":
			m.hubSettings.Theme = "dark"
		case "dark":
			m.hubSettings.Theme = "light"
		default:
			m.hubSettings.Theme = "auto"
		}
		m.applyThemeSetting(m.hubSettings.Theme)
		m.status = "theme: " + m.hubSettings.Theme
	case "telemetry":
		if m.hubSettings.Telemetry == "on" {
			m.hubSettings.Telemetry = "off"
		} else {
			m.hubSettings.Telemetry = "on"
		}
		m.status = "telemetry: " + m.hubSettings.Telemetry
	case "keymap":
		if m.hubSettings.Keymap == "vim-like" {
			m.hubSettings.Keymap = "default"
		} else {
			m.hubSettings.Keymap = "vim-like"
		}
		m.status = "keymap: " + m.hubSettings.Keymap
	default:
		return
	}
	m.persistSettings()
}

// commitSettingsEdit parses the field's text into the selected row's setting,
// persists it, and closes the field. A bad value (a refresh that is not a
// duration) is reported on the status line and keeps the field open.
func (m *tuiModel) commitSettingsEdit() {
	if m.hubSettings == nil {
		m.settingsEditing = false
		return
	}
	rows := settingsRows(*m.hubSettings)
	if m.settingsSel < 0 || m.settingsSel >= len(rows) {
		m.settingsEditing = false
		return
	}
	key := rows[m.settingsSel].key
	text := strings.TrimSpace(m.settingsInput)
	switch key {
	case "favourites":
		var favs []string
		for _, part := range strings.Split(text, ",") {
			if p := strings.TrimSpace(part); p != "" {
				favs = append(favs, p)
			}
		}
		m.hubSettings.Favourites = favs
		m.status = "favourites saved"
	case "default_peer":
		m.hubSettings.DefaultPeer = text
		m.status = "default peer saved"
	case "default_credential":
		m.hubSettings.DefaultCredential = text
		m.status = "default credential saved"
	case "refresh":
		if text == "" {
			m.hubSettings.Refresh = 2 * time.Second
		} else {
			d, err := time.ParseDuration(text)
			if err != nil || d < 0 {
				m.status = "refresh: bad duration " + text
				return
			}
			m.hubSettings.Refresh = d
		}
		m.status = "refresh saved"
	case "keymap":
		switch text {
		case "default", "vim-like":
			m.hubSettings.Keymap = text
			m.status = "keymap saved"
		default:
			m.status = "keymap must be default or vim-like (got " + text + ")"
			return
		}
	default:
		// Not an editable row: close the field without changing anything.
		m.settingsEditing = false
		return
	}
	m.settingsEditing = false
	m.persistSettings()
}

// persistSettings hands the edited snapshot to the caller's save callback
// (hub.SaveSettings). Without one the edit stays in memory and the status line
// says so — never a silent persistence promise.
func (m *tuiModel) persistSettings() {
	if m.hubSettings == nil {
		return
	}
	if m.settingsSave == nil {
		m.status += " (not saved: no settings store wired)"
		return
	}
	if err := m.settingsSave(*m.hubSettings); err != nil {
		m.status = "settings save failed: " + err.Error()
	}
}

// openPeersInEditor opens the peer list in $EDITOR through the caller's
// callback. Without one the path goes on the status line so it can be opened
// by hand — the hub never edits peers.yaml itself.
func (m *tuiModel) openPeersInEditor() {
	path := peersPathHint()
	if m.hubSettings != nil && m.hubSettings.PeersPath != "" {
		path = m.hubSettings.PeersPath
	}
	if m.settingsOpenEditor == nil {
		m.status = "peers: " + path + " (no editor wired)"
		return
	}
	if err := m.settingsOpenEditor(path); err != nil {
		m.status = "editor failed: " + err.Error()
		return
	}
	m.status = "opened " + path
}
