package tui

import (
	"errors"
	"fmt"
	"sort"
	"strconv"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
)

// The tabs (NAVI-661, ADR 0050): the four surfaces this client offers, in a
// fixed order so the number keys are stable. Home is index 0, so the existing
// `1` binding keeps meaning "go home".
//
// The labels are a package constant rather than a model field because they do
// not depend on the navi: a remote client and an in-process one show the same
// four tabs. What varies per navi is the NAME in the footer, not the tabs.
var tabLabels = []string{"home", "navis", "chats", "queue", "settings"}

// Tab indices, named so the dispatch does not count positions. The tab bar is
// fixed and always visible, in this order, selected by 1-5 (ADR 0058; UX doc
// "The five tabs"): home is index 0 so `1` is always "home"; `current` became
// **chats**, and **navis** is new.
const (
	tabHome = iota
	tabNavis
	tabChats
	tabQueue
	tabSettings
)

// activeTab reports which tab the current screen belongs to. Pushed screens
// (detail, live, input) do not have a tab of their own — they retain the tab
// they were opened from, so the bar does not flicker to an unrelated tab while
// the reader is looking at something else.
func (m *tuiModel) activeTab() int {
	switch m.mode {
	case ModeCurrent:
		return tabChats
	case ModeNavis:
		return tabNavis
	case ModeLive:
		// A conversation opened from a row is a PUSHED page, not the `current`
		// tab: it keeps the tab it came from highlighted, so "open this thought"
		// does not read as "go to current".
		if m.tabFrom >= 0 {
			return m.tabFrom
		}
		return tabChats
	case ModeSettings:
		return tabSettings
	case ModeNaviPage:
		// A pushed navi page keeps the tab it was entered from (home or
		// navis); unknown origin falls back to home.
		if m.tabFrom >= 0 {
			return m.tabFrom
		}
		return tabHome
	case ModeDetail, ModeInput:
		// A pushed screen keeps the tab it came from. `tabFrom` is set on
		// open; the queue is the honest default when it is unknown, because
		// both pushed screens are reached from a row there (and the staged
		// enqueue flow starts on the queue when `n` is pressed there).
		if m.tabFrom >= 0 {
			return m.tabFrom
		}
		return tabQueue
	}
	if m.mode == ModeHome {
		return tabHome
	}
	return tabQueue
}

// naviName is the footer's identity text. It prefers the name the transport
// supplied (in-process: the composition root's own name) and falls back to the
// locally configured label. It never invents a name: an unknown navi renders no
// name rather than a placeholder that reads like one.
func (m *tuiModel) naviName() string {
	if m.naviLabel != "" {
		return m.naviLabel
	}
	return ""
}

// goTab switches to a tab by index. Selecting the tab you are already on is a
// no-op rather than a reset, so `1` never discards a pushed screen the reader
// did not ask to leave... except that pressing the tab DOES mean "take me
// there", so an on-tab press leaves the pushed screen and returns to the tab's
// own surface. That is the behaviour a tab bar promises.
func (m *tuiModel) goTab(i int) {
	if i < 0 || i >= len(tabLabels) {
		return
	}
	// Leaving a pushed screen: clear the transient state the tabs do not own.
	m.menuOpen = false
	m.actionMenu = nil
	m.pendingConfirm = nil
	m.confirmID = ""
	m.helpOpen = false
	m.filtering = false
	m.detail = nil
	m.tabFrom = -1
	// Leaving the navi page drops its steer target; the page re-derives it on
	// its next draw.
	m.naviSteerID = ""

	switch i {
	case tabHome:
		m.mode = ModeHome
		m.inputFocused = false
		m.dagFocus = true
		// Re-derive the chain cursor: the queue may have moved.
		m.trackRunning("")
	case tabNavis:
		m.mode = ModeNavis
		m.inputFocused = false
		m.dagFocus = false
		m.loadPeers()
	case tabChats:
		// The chats tab is the foreground conversations TABLE (NAVI-749): its
		// rows are the chats, and `enter` on a row opens the conversation as a
		// pushed screen. No text field on arrival.
		m.mode = ModeCurrent
		m.inputFocused = false
		m.dagFocus = false
		m.chatsSel = 0
	case tabQueue:
		m.mode = ModeList
		m.inputFocused = false
		m.dagFocus = false
	case tabSettings:
		m.mode = ModeSettings
		m.inputFocused = false
		m.dagFocus = false
		m.loadNaviConfig()
	}
}

// firstAwaiting returns the first awaiting_input conversation on the page, in
// page order: the fallback target for the navi page's running region when
// nothing is running, so a waiting foreground thought is reachable rather than
// looking like an empty screen.
func (m *tuiModel) firstAwaiting() (string, bool) {
	for _, row := range m.list.Rows {
		if m.statusOf(row.ID) == "awaiting_input" {
			return row.ID, true
		}
	}
	return "", false
}

// tabKey handles the number keys that select a tab. It is checked before the
// per-screen dispatch so a tab is always one keystroke away on the browsing
// screens.
//
// It YIELDS to a focused text field, because a digit is data there: the staged
// enqueue flow asks for a priority number, and stealing `2` for the `current`
// tab made that flow silently enqueue at the default priority. The rule is the
// package's standing one — while a field has focus, a printable rune is a
// character — and the way to reach a tab from a text field is `esc` first.
// Home itself has no text field (`current` is where typing happens), so on the
// grid the digits are always tabs.
func (m *tuiModel) tabKey(k tea.KeyMsg) bool {
	// A digit is a TAB on every browsing screen. It is yielded to a text field
	// only where the digit is genuinely data: the staged enqueue flow, whose
	// priority step asks for a number ("2" must mean priority 2, not the current
	// tab). The steer box is prose, so it does NOT keep the digits — otherwise
	// the tab bar is unreachable from `current`, which is where a reader spends
	// most of their time.
	if m.mode == ModeInput {
		return false
	}
	// A confirmation is a modal decision: the digits are not tabs while it is
	// up (the overlay answers y/n), so a stray `4` cannot silently dismiss it
	// and land on the queue with the action dropped.
	if m.pendingConfirm != nil {
		return false
	}
	if len(k.Runes) != 1 {
		return false
	}
	switch k.Runes[0] {
	case '1':
		m.goTab(tabHome)
	case '2':
		m.goTab(tabNavis)
	case '3':
		m.goTab(tabChats)
	case '4':
		m.goTab(tabQueue)
	case '5':
		m.goTab(tabSettings)
	default:
		return false
	}
	return true
}

// naviConfigTypeName is the name of the read-only `navi_config` object type
// the navi exposes (NAVI-705). It is a cross-package contract like the
// `thought` type name, so the TUI names it directly rather than importing the
// composition root.
const naviConfigTypeName = "navi_config"

// loadNaviConfig fetches the `navi_config` singleton from the object surface
// when the settings tab is entered. Three outcomes are remembered so the page
// can say which happened rather than blaming a missing type for a failed read:
//
//   - the read succeeded: naviConfig is set;
//   - the surface exposes no navi_config type (ErrUnknownType): configMissing
//     is true, and the page says the type is not exposed;
//   - the read failed for any other reason (auth, transport): configErr holds
//     the error and the page shows it.
//
// configLoaded records that an attempt was made, so a surface without the type
// is not re-queried on every rendered frame.
func (m *tuiModel) loadNaviConfig() {
	m.configLoaded = true
	m.naviConfig = nil
	m.configMissing = false
	m.configErr = nil
	if m.objects == nil {
		m.configMissing = true
		return
	}
	objs, _, err := m.objects.List(naviConfigTypeName, object.Query{Limit: 1})
	if err != nil {
		if errors.Is(err, object.ErrUnknownType) {
			m.configMissing = true
			return
		}
		m.configErr = err
		return
	}
	if len(objs) == 0 {
		m.configMissing = true
		return
	}
	cfg := objs[0]
	m.naviConfig = &cfg
}

// bodySettings is the `settings` tab: the navi's effective configuration as
// the read-only `navi_config` object (NAVI-705). When the surface exposes no
// such type, or the read failed, the page says which rather than rendering a
// blank panel or claiming values it does not have.
func (m *tuiModel) bodySettings(f frame) []string {
	out := []string{
		"",
		" " + m.theme.Title("settings"),
		"",
	}
	if m.naviConfig == nil {
		m.loadNaviConfig()
	}
	switch {
	case m.naviConfig != nil:
		out = append(out, m.settingsLines(f)...)
	case m.configErr != nil:
		out = append(out, " "+m.theme.Subtle("navi_config read failed: ")+
			truncate(sanitizeLine(m.configErr.Error()), f.innerWidth()-26, "…"))
	default:
		out = append(out, " "+m.theme.Subtle("no navi_config type exposed."))
		if name := m.naviName(); name != "" {
			out = append(out, "", " "+m.theme.Subtle("attached to: ")+m.theme.Title(name))
		}
	}
	for len(out) < f.bodyHeight() {
		out = append(out, "")
	}
	return out
}

// settingsLines renders the navi_config object's fields as labelled sections,
// using the object surface's own field labels (the detail view pattern) so a
// field is named exactly as its descriptor names it.
func (m *tuiModel) settingsLines(f frame) []string {
	cfg := m.naviConfig
	t, err := m.typesOf(naviConfigTypeName)
	var fields []object.Field
	if err == nil {
		fields = t.Fields
	} else {
		// No cached descriptor to name the fields with: fall back to the
		// object's own field keys (sorted for a stable order) rather than
		// reporting "no configuration" while the data is right there.
		keys := make([]string, 0, len(cfg.Fields))
		for k := range cfg.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fields = append(fields, object.Field{Name: k, Label: k, Kind: object.KindString})
		}
	}
	// Key-value rows: label (fixed width) then value, aligned.
	labelW := 18
	if f.innerWidth() < 60 {
		labelW = 12
	}
	var out []string
	for _, fl := range fields {
		if fl.Name == "id" || fl.Sensitive {
			continue
		}
		v, ok := cfg.Fields[fl.Name]
		if !ok {
			continue
		}
		val := settingsValue(v)
		if val == "" {
			continue
		}
		out = append(out, " "+fit(m.theme.Subtle(fl.Label), labelW)+" "+
			truncate(sanitizeLine(val), f.innerWidth()-labelW-2, "…"))
	}
	if len(out) == 0 {
		out = append(out, " "+m.theme.Subtle("(no configuration reported)"))
	}
	return out
}

// typesOf finds a descriptor by name in the cached type set.
func (m *tuiModel) typesOf(name string) (object.Type, error) {
	for _, t := range m.types {
		if t.Name == name {
			return t, nil
		}
	}
	return object.Type{}, errNoType
}

// errNoType is returned by typesOf when the surface does not expose a type.
var errNoType = errors.New("tui: type not exposed")

// settingsValue formats one config field value for the settings page: a
// readable string for the kinds a config carries. Numbers and strings print
// plainly; an empty string is skipped by the caller.
func settingsValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(v)
	}
}
