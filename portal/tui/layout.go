package tui

import "strings"

// The frame composes a screen from REGIONS rather than drawing one panel
// (NAVI-603). The shape is crush's (charmbracelet/crush
// internal/ui/model/ui.go, generateLayout/uiLayout):
//
//	header        what you are looking at, plus the secondary facts
//	-----------------------------------------------
//	main          the variable region: a conversation, a table, a status page
//	-----------------------------------------------
//	editor        its own region, only on screens that take typing
//	-----------------------------------------------
//	status        the generated help plus the transient status line
//
// Regions are lipgloss styles composed with JoinVertical (the NAVI-602
// pattern), not hand-drawn runes, and the editor is a REGION rather than a row
// inside the content — which is what lets a screen put a real input box at the
// bottom without it scrolling away with the content.
//
// The frame's contract is unchanged and is what every golden asserts: the
// output is exactly `height` lines, each exactly `width` display columns.
// Regions are sized from one place (regionRows) so the sum cannot drift.

// The chrome the frame spends on non-main regions. `main` is whatever is left,
// which is why it is the one region with no constant.
const (
	// frameHeaderRows is the header region: what the screen is showing and its
	// secondary facts. One row on a roomy terminal, dropped on a short one.
	frameHeaderRows = 1
	// frameTabsRows is the TAB BAR region: the navi's tabs, with the active
	// one marked (NAVI-661). It sits above the header because it is the
	// outermost statement of where you are.
	frameTabsRows = 1
	// frameFooterRows is the FOOTER region: the navi's name on the left and the
	// status on the right (NAVI-661). It is the identity bar, distinct from the
	// status/help line above it.
	frameFooterRows = 1
	// frameStatusRows is the NOTICE-adjacent status bar. It is gone as a
	// separate row: the status, the navi's name, and the keybind hint share ONE
	// footer bar (frameFooterRows), because three loose rows at the bottom read
	// as stray text rather than as chrome.
	frameStatusRows = 0
	// frameEditorMinRows is the smallest a usable input box can be: a border
	// top, one content row, a border bottom.
	frameEditorMinRows = 3
	// frameEditorRows is the editor's preferred height. It is a box with
	// padding, not a one-line field, so it needs a few rows to read as one.
	frameEditorRows = 5
	// frameGutter is the blank row between regions, so a border does not sit
	// flush against the region above it.
	frameGutter = 1
)

// minBodyRows is the floor the body is given even on a terminal too short to
// hold the chrome. Below this the frame clips rather than producing a
// negative height; the narrow/short notice is the renderer's job, not the
// frame's.
const minBodyRows = 3

// The form factors (ADR 0038 decision 6). Widths are terminal columns:
//
//	wide     >= 100  — tab bar plus the 66/33 home split
//	standard  60-99  — tab bar plus a single pane
//	narrow    < 60   — compressed chrome, three-line chat floor, a notice
const (
	// wideFloor is the width at or above which the home screen splits into
	// two panes.
	wideFloor = 100
	// narrowFloor is the hard floor: below it the TUI renders a best-effort
	// single pane and says the terminal is too narrow, rather than corrupting
	// the display.
	narrowFloor = 60
	// splitLeftFrac is the left pane's share of a wide home screen.
	splitLeftFrac = 0.66
)

// formFactor names the current layout regime for a width.
type formFactor int

const (
	formNarrow formFactor = iota
	formStandard
	formWide
)

func (f formFactor) String() string {
	switch f {
	case formWide:
		return "wide"
	case formStandard:
		return "standard"
	}
	return "narrow"
}

// formFactorFor classifies a terminal width.
func formFactorFor(width int) formFactor {
	switch {
	case width >= wideFloor:
		return formWide
	case width >= narrowFloor:
		return formStandard
	}
	return formNarrow
}

// frame is the sized render context a screen draws into.
type frame struct {
	width  int
	height int
	theme  theme

	// title is the HEADER region's left label: what this screen is showing
	// (`home · <id>`, `queue`, `status`). It is a real region now, not a label
	// on a border.
	title string
	// subtitle is the header's secondary text, right-aligned: the facts that
	// are worth a glance but are not the identity (`live · following`, a
	// count, a model). Coloured by subtitleStyle.
	subtitle string
	// subtitleStyle colours the subtitle. A conversation colours it by the
	// thought's lifecycle, so the state is legible at a glance.
	subtitleStyle func(string) string
	// hasHeader says whether the header region is drawn. It is present on
	// every screen that has something to say; the notice path drops it.
	hasHeader bool

	// input is the EDITOR region's content (the steer/enqueue text). Empty
	// with inputPrompt empty means the screen takes no typing and the editor
	// region is absent entirely.
	input string
	// inputPrompt labels the editor region (`steer ›`, `new ›`), so the
	// reader knows what submitting will do.
	inputPrompt string
	// inputCaret is the caret's rune offset into input, or -1 for "no caret"
	// (the field is blurred). It is an OFFSET rather than an inserted character
	// because the region WRAPS the text: an escape-styled caret inside the
	// string would be measured as a real cell at the wrong place and would shift
	// every following rune. The wrapper places it.
	inputCaret int

	// notice is a full-width attention line drawn above the status bar (a
	// dropped stream, an unreachable portal). It is a region of its own so a
	// warning is not buried in the help text.
	notice string
	// noticeStyle colours the notice.
	noticeStyle func(string) string

	// status is the STATUS region's left text: the transient message line.
	status string
	// help is the STATUS region's right text: the generated help (NAVI-593).
	help string

	// tabs are the TAB BAR's entries in order, and activeTab is the index of
	// the one currently showing (NAVI-661). An empty tabs slice drops the
	// region entirely — a pushed screen belongs to a tab and does not re-draw
	// the bar.
	tabs      []string
	activeTab int
	// naviName is the FOOTER's left text: the name of the navi this client is
	// attached to, as the navi reports it. It is never guessed locally.
	naviName string
	// notes is the FOOTER's right-hand text before the keybind hint: the
	// screen's own control state (the queue's active filter and sort).
	notes string
}

// panelPad is the gutter between the panel's rail and its content. One column
// is enough to read as a margin at terminal sizes; two would cost real width
// on a narrow terminal.
const panelPad = 1

// panelPadY is the blank rows between the panel's edges and its content. One
// row top and bottom keeps the content off the border without costing much
// height; on a short terminal the frame's minimum body still wins.
const panelPadY = 1

// maxInt is a local helper: the standard library's max is generic in newer
// Go, but this keeps the layout readable at the call sites.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// newFrame builds a frame for a terminal size, clamping to sane minimums so a
// zero or absurd size (some terminals report 0 before the first resize, and
// tests construct models directly) cannot produce a negative body height.
func newFrame(width, height int, t theme) frame {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	return frame{width: width, height: height, theme: t}
}

// innerWidth is the columns available to a screen's content.
//
// The frame is BORDERLESS (NAVI-661): there is no box drawn around the app, so
// the only cost is a left margin — the "output pad" convention pi and opencode
// both use. A full-viewport border made every screen read as a panel rather than
// as an application, which is what prompted this redesign.
func (f frame) innerWidth() int {
	w := f.width - contentPad*2
	if w < 1 {
		w = 1
	}
	return w
}

// contentPad is the universal left/right margin for screen content. One column
// is enough to keep text off the terminal edge without eating real width.
const contentPad = 1

// gutterRows is the blank row between the chrome and the content, so regions
// read as separate blocks without a rule between them.
const gutterRows = 1

// chromeRows is the non-main rows this frame spends. It reads regionRows, so
// the height a screen is handed and the height render produces are the same
// number by construction rather than by two matching sums.
func (f frame) chromeRows() int { return f.height - f.regionRows().main }

// bodyHeight is the rows the MAIN region gets: everything the chrome does not
// take, floored so a screen always has something to draw into.
func (f frame) bodyHeight() int {
	h := f.regionRows().main
	if h < minBodyRows {
		return minBodyRows
	}
	return h
}

// form is the current layout regime.
func (f frame) form() formFactor { return formFactorFor(f.width) }

// tooNarrow reports whether the terminal is below the form-factor floor
// (ADR 0038 decision 6, 60 columns). The renderer uses this to show a notice
// instead of a corrupted row.
func (f frame) tooNarrow() bool { return f.width < narrowFloor }

// tooShort reports whether there is no room for the chrome plus a usable
// body.
func (f frame) tooShort() bool { return f.height < f.chromeRows()+minBodyRows }

// render composes the screen from its regions, top to bottom:
//
//	header | main | (editor) | (notice) | status
//
// The regions are sized by regionRows and joined with JoinVertical, so the
// total is exactly the frame height by construction rather than by two
// arithmetic paths agreeing. Every line is fitted to the frame width, so a
// screen cannot overflow however long its content is.
func (f frame) render(header string, body []string, footer string) string {
	r := f.regionRows()
	blank := strings.Repeat(" ", f.width)
	rule := fit(" "+f.theme.border(strings.Repeat("\u2500", f.width-2)), f.width)

	// The frame is built as GROUPS, not a flat region list (NAVI-661). A gutter
	// between every adjacent region made the chrome look scattered — blank rows
	// between the tabs, the header, and its closing rule — and left the rule
	// reading as a divider floating below the header instead of the bottom of
	// the title bar. Gutters now separate the three groups only:
	//
	//	chrome   tabs + header + rule          (no internal gutters)
	//	body     the screen's content
	//	footer   rule + status bar             (no internal gutter)
	//
	// The composer is part of the body group, directly above its trailing rule.
	var groups [][]string

	// The chrome is the TAB BAR and the rule that closes it — nothing else. The
	// header belongs BELOW that rule: it names the content, so putting it
	// between the tabs and the rule made the rule land on the header's
	// baseline and the header read as part of the chrome.
	var chrome []string
	if r.tabs > 0 {
		chrome = append(chrome, f.tabsRegion())
	}
	if len(chrome) > 0 {
		chrome = append(chrome, rule)
		groups = append(groups, chrome)
	}

	// The content group opens with the header (the screen's own title, if it
	// has one) and then the body.
	var content []string
	if r.header > 0 {
		content = append(content, f.headerRegion())
	}
	for i := 0; i < r.main; i++ {
		var line string
		if i < len(body) {
			line = body[i]
		}
		content = append(content, fit(line, f.width))
	}
	if r.editor > 0 {
		content = append(content, f.editorRegion(r.editor)...)
	}
	if r.notice > 0 {
		st := f.noticeStyle
		if st == nil {
			st = f.theme.Warn
		}
		content = append(content, fit(" "+st(sanitizeLine(f.notice)), f.width))
	}
	groups = append(groups, content)

	var tail []string
	tail = append(tail, rule)
	if r.status > 0 {
		tail = append(tail, fit(f.statusRegion(), f.width))
	}
	if r.footer > 0 {
		tail = append(tail, fit(f.footerRegion(), f.width))
	}
	groups = append(groups, tail)

	lines := make([]string, 0, f.height)
	for i, g := range groups {
		// No gutter after the chrome: its closing rule is the boundary, and a
		// blank row beneath it pushed the table/transcript away from the chrome
		// for no gain. The gutter before the footer stays, so the closing rule
		// does not sit flush against the content.
		if i == 1 && len(f.tabs) > 0 {
			// content follows the chrome directly
		} else if i > 0 {
			for n := 0; n < frameGutter; n++ {
				lines = append(lines, blank)
			}
		}
		lines = append(lines, g...)
	}

	// The contract: exactly height lines of exactly width columns. A shortfall
	// is absorbed at the TOP, above the chrome, so the footer still lands on the
	// terminal's last line — padding at the end pushed it up and left a blank
	// row beneath it.
	if len(lines) > f.height {
		lines = lines[:f.height]
	}
	if short := f.height - len(lines); short > 0 {
		lead := make([]string, short)
		for i := range lead {
			lead[i] = blank
		}
		lines = append(lead, lines...)
	}
	for i, l := range lines {
		lines[i] = fit(l, f.width)
	}
	return strings.Join(lines, "\n")
}

// regionRows is the height of each region for this frame. It is the ONE place
// the regions are sized, so render's output cannot drift from what bodyHeight
// promises a screen: bodyHeight returns regionRows().main.
type regionHeights struct {
	tabs   int
	header int
	rules  int
	main   int
	editor int
	notice int
	status int
	footer int
}

func (f frame) regionRows() regionHeights {
	var h regionHeights
	h.status = frameStatusRows
	if f.notice != "" {
		h.notice = 1
	}
	// The editor is present only when the screen takes typing, and it is a
	// bordered box, so it needs the minimum to render as one. On a short
	// terminal the editor gives way before main does — you can read a
	// conversation you cannot type into, but not the reverse.
	if f.inputPrompt != "" {
		h.editor = frameEditorRows
	}
	if f.hasHeader {
		h.header = frameHeaderRows
	}
	if len(f.tabs) > 0 {
		h.tabs = frameTabsRows
	}
	// The footer is ALWAYS present. Gating it on the navi's name meant a client
	// that did not know (or had not yet been told) the name lost the keybind
	// hint as well — the one thing on the bar that is always useful.
	h.footer = frameFooterRows
	// A gutter sits between every pair of ADJACENT present regions, which is
	// what render emits. Counting them any other way leaves the frame short
	// (the status bar floats above the bottom) or long (it is clipped off).
	// main is always present, so it contributes a gutter after itself for each
	// region below it.
	// main is always present, so the region count is one more than the number
	// of optional regions that are present, and there is one gutter between
	// every adjacent pair.
	// Exactly TWO hairlines, always: one under the chrome and one above the
	// footer. Making the count depend on whether the composer survived the
	// height shedding meant the arithmetic and the render could disagree — a
	// phantom row that clipped the footer away. With a fixed two, the editor
	// supplies only its TOP rule and the frame's second rule serves as its
	// bottom edge.
	h.rules = 2
	// Count the regions render actually emits, and the gutters between them.
	// Every term here is a row count; a term that is present contributes BOTH
	// its rows and one gutter, except that the first region has no gutter above
	// it. Getting this wrong either floats the footer above the bottom (too
	// few rows) or clips it off (too many).
	// Gutters are between GROUPS (chrome | content | footer), matching render:
	// one between each pair of present groups, never inside a group.
	rows := h.tabs + h.header + h.rules + h.editor + h.notice + h.status + h.footer
	// Exactly one gutter is emitted: between the content and the footer. The
	// chrome's closing rule is the boundary above the content, so no blank row
	// goes there.
	gaps := frameGutter
	used := rows + gaps
	h.main = f.height - used
	// Too short: shed chrome in the order that loses the least. The editor is
	// reduced to its minimum box, then dropped; the header is dropped; the
	// notice is dropped last because it is the only thing that may be telling
	// the reader their view is incomplete.
	for h.main < minBodyRows && h.editor > 0 {
		drop := h.editor - frameEditorMinRows
		if drop <= 0 {
			drop = h.editor
			h.editor = 0
		} else {
			h.editor = frameEditorMinRows
		}
		h.main += drop
	}
	if h.main < minBodyRows && h.header > 0 {
		h.main += h.header + frameGutter
		h.header = 0
	}
	// The tab bar goes before the footer and after the header: without tabs
	// you lose navigation, without the footer you lose only the navi's name
	// and the status word.
	if h.main < minBodyRows && h.tabs > 0 {
		h.main += h.tabs + frameGutter
		h.tabs = 0
	}
	if h.main < minBodyRows && h.footer > 0 {
		h.main += h.footer + frameGutter
		h.footer = 0
	}
	if h.main < minBodyRows && h.notice > 0 {
		h.main += h.notice + frameGutter
		h.notice = 0
	}
	if h.main < 0 {
		h.main = 0
	}
	return h
}

// headerRegion is the header: the screen's identity on the left and its
// secondary facts on the right, on one row, separated by the full width.
func (f frame) headerRegion() string {
	left := f.theme.panelTitle(f.title)
	right := ""
	if f.subtitle != "" {
		st := f.subtitleStyle
		if st == nil {
			st = f.theme.Subtle
		}
		right = st(sanitizeLine(f.subtitle))
	}
	gap := f.width - displayWidth(left) - displayWidth(right) - 2
	if gap < 1 {
		// No room for both: drop the subtitle before the title, because the
		// title says where you are.
		right = ""
		gap = f.width - displayWidth(left) - 2
	}
	if gap < 0 {
		gap = 0
	}
	return fit(" "+left+strings.Repeat(" ", gap)+right, f.width)
}

// editorRegion draws the input area at the bottom of the screen.
//
// It has a TOP and BOTTOM rule and no side rails, which is what both pi and
// opencode do: a full box reads as a dialog you must dismiss, while two rules
// read as a composer docked to the bottom of the app. The top rule is the
// affordance — it says "this is where typing goes" without a prompt glyph
// competing with the label.
//
// The region is fixed-height (see regionRows) and WRAPS within it, showing the
// TAIL when the text outgrows the space: a composer cares about what they just
// typed, and the caret is at the end.
func (f frame) editorRegion(rows int) []string {
	if rows < frameEditorMinRows {
		rows = frameEditorMinRows
	}
	inner := rows - 1            // this region draws ONE rule; the frame supplies the other
	innerW := f.innerWidth() - 2 // one column of air inside the rules
	if innerW < 1 {
		innerW = 1
	}

	// The caret is drawn by splitting the text at its offset, so it occupies no
	// column of its own and the wrap breaks at the same places either way.
	body := f.input
	if f.inputCaret >= 0 && f.inputCaret <= len([]rune(body)) {
		r := []rune(body)
		body = string(r[:f.inputCaret]) + "\x00" + string(r[f.inputCaret:])
	}
	content := f.inputPrompt + " " + body
	wrapped := wrapRunes(content, innerW)
	if len(wrapped) > inner {
		wrapped = wrapped[len(wrapped)-inner:]
	}
	indent := strings.Repeat(" ", displayWidth(f.inputPrompt)+1)
	for i := 1; i < len(wrapped); i++ {
		wrapped[i] = indent + strings.TrimLeft(wrapped[i], " ")
	}
	caret := f.theme.Marker("\u2588")
	for i := range wrapped {
		wrapped[i] = strings.Replace(wrapped[i], "\x00", caret, 1)
	}

	// Top rule only: the frame's closing hairline is this region's bottom edge,
	// so drawing one here too would double it.
	rule := f.theme.border(strings.Repeat("\u2500", f.innerWidth()))
	out := make([]string, 0, rows)
	out = append(out, fit(" "+rule, f.width))
	for i := 0; i < inner; i++ {
		line := ""
		if i < len(wrapped) {
			line = wrapped[i]
		}
		out = append(out, fit("  "+line, f.width))
	}
	return out
}

// tabsRegion is the TAB BAR: the navi's tabs in order, the active one marked,
// separated by a rule-like gap so the bar reads as navigation rather than as a
// second title. The tabs are handed in by the model, so this region never
// guesses what a navi can show (NAVI-661).
//
// Narrow terminals get the honest degradation rather than a corrupted row: the
// bar drops trailing tabs it cannot fit and says how many it dropped, because a
// tab you cannot see is worse than a tab you know is there.
func (f frame) tabsRegion() string {
	if len(f.tabs) == 0 {
		return fit("", f.width)
	}
	if f.activeTab < 0 || f.activeTab >= len(f.tabs) {
		f.activeTab = 0
	}
	const sep = " │ "
	sepW := displayWidth(sep)
	parts := make([]string, 0, len(f.tabs))

	// Every tab has the same padding, so the bar is a row of equal-weight
	// items and the active one is marked by the chevrons rather than by
	// shifting its neighbours. The bar starts at the same left margin as the
	// header and the footer: three differently-indented rows is what made the
	// old chrome read as scattered text.
	// Each tab carries its hotkey, so the bar is discoverable without opening
	// the help overlay: `home [1]` tells the reader what it is and how to reach
	// it in one token.
	label := func(i int) string {
		key := "[" + itoa(i+1) + "]"
		if i == f.activeTab {
			return f.theme.Title(f.tabs[i] + " " + key)
		}
		return f.theme.Subtle(f.tabs[i]+" ") + f.theme.Marker(key)
	}

	used := 1 // left margin, matching the header and footer
	shown := 0
	for i := range f.tabs {
		piece := label(i)
		w := displayWidth(piece)
		if shown > 0 {
			w += sepW
		}
		if used+w > f.width {
			break
		}
		if shown > 0 {
			parts = append(parts, f.theme.Subtle(sep))
		}
		parts = append(parts, piece)
		used += w
		shown++
	}
	// Keep the ACTIVE tab visible: if the bar filled up before reaching it,
	// re-cut from the active tab so the reader always sees where they are.
	if shown <= f.activeTab {
		parts = parts[:0]
		used = 1
		piece := label(f.activeTab)
		parts = append(parts, piece)
		used += displayWidth(piece)
	}
	dropped := len(f.tabs) - shown
	if dropped > 0 && used+8 <= f.width {
		parts = append(parts, f.theme.Subtle("  +"+itoa(dropped)))
	}
	return fit(" "+strings.Join(parts, ""), f.width)
}

// footerRegion is the FOOTER: the navi's name, and — while one is live — the
// transient status, which temporarily REPLACES the name rather than sitting
// beside it.
//
// The status already has a home on the status line above; repeating it in the
// footer showed the same sentence twice on adjacent rows. The footer's job is
// identity, so a transient event borrows it and hands it back when it expires
// (the model clears the status after statusTTL).
func (f frame) footerRegion() string {
	// ONE bottom bar with three zones: the navi's name on the left, the
	// transient status in the middle, the keybind hint on the right. They used
	// to be two rows — a status line with the hint at its right, and a footer
	// with only the name — which read as loose text at the bottom of the screen
	// rather than as an application's chrome.
	left := " " + f.theme.panelTitle(sanitizeLine(f.naviName))
	if f.naviName == "" {
		left = ""
	}
	right := ""
	if f.help != "" {
		right = f.help + " "
	}
	if f.notes != "" {
		right = f.theme.Subtle(f.notes) + "   " + right
	}
	centre := ""
	if f.status != "" {
		centre = f.theme.statusStyle(f.status).Render(sanitizeLine(f.status))
	}

	// Fit in order of importance: the name identifies the session, the hint is
	// the way to discover everything else, and the status is transient (it
	// expires on its own), so the status yields first.
	room := f.width - displayWidth(left) - displayWidth(right)
	if room < displayWidth(centre)+2 {
		centre = ""
		room = f.width - displayWidth(left) - displayWidth(right)
	}
	if room < 1 {
		right = ""
		room = f.width - displayWidth(left) - displayWidth(centre)
	}
	if room < 0 {
		room = 0
	}
	// Centre the status in whatever is left, so it sits between the two rather
	// than hugging the name.
	pad := (room - displayWidth(centre)) / 2
	if pad < 0 {
		pad = 0
	}
	return fit(left+strings.Repeat(" ", pad)+centre+
		strings.Repeat(" ", maxInt(0, room-pad-displayWidth(centre)))+right, f.width)
}

// statusRegion is the status bar: the transient message on the left and the
// generated help on the right, so the bar always says both what just happened
// and what you can do.
func (f frame) statusRegion() string {
	left := ""
	if f.status != "" {
		left = " " + sanitizeLine(f.status)
	}
	right := ""
	if f.help != "" {
		right = f.help
	}
	// The help is dropped before the status: a transient message is about what
	// just happened, the help is always recoverable with `?`.
	room := f.width - displayWidth(left) - displayWidth(right)
	if room < 1 && right != "" {
		right = ""
		room = f.width - displayWidth(left)
	}
	if room < 0 {
		room = 0
	}
	return fit(left+strings.Repeat(" ", room)+right, f.width)
}

// splitColumns divides available width into a left pane of leftFrac and a
// right pane, with a one-column gap, for the wide form factor's 66/33 home
// split (ADR 0038 decision 3). It returns the two pane widths; a caller that
// finds either too small should fall back to a single pane rather than render
// a squeezed one.
func splitColumns(available int, leftFrac float64) (left, right int) {
	const gap = 1
	if available <= gap+2 {
		return available, 0
	}
	inner := available - gap
	left = int(float64(inner) * leftFrac)
	if left < 1 {
		left = 1
	}
	right = inner - left
	return left, right
}

// joinColumns lays out two panes side by side, each padded to its column
// width, for at most height rows. It is the horizontal composition the home
// screen uses; a pane with no rows contributes blank lines so the columns
// stay aligned.
func (f frame) joinColumns(left []string, leftW int, right []string, rightW int, rows int) []string {
	out := make([]string, 0, rows)
	for i := 0; i < rows; i++ {
		var l, r string
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		line := fit(l, leftW)
		if rightW > 0 {
			line += " " + fit(r, rightW)
		}
		out = append(out, line)
	}
	return out
}
