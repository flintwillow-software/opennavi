// Package tui implements the Bubble Tea portal client: the
// human door into the house — a terminal UI bound to the navi's
// thought queue through the portal surface (NAVI-318). The same model
// runs in-process (binary run, NAVI-320) or against the gateway
// attachment; the transport sits behind one seam. The queue is only
// ever touched through the portal — never directly under q.mu — and
// the feed mailbox is drained by a push pump (Pump) woken by the
// mailbox itself, so a slow UI never blocks the queue fanout and an
// idle portal is never blind (ADR 0019 decision 5).
//
// This package uses the Charm stack: bubbletea (the runtime),
// lipgloss (styling, layout, rune-width measurement), and bubbles
// (viewport, textarea, help). Bubble Tea was the repo's first
// third-party dependency, an explicitly approved, documented exception
// scoped to NAVI-319 (case-study thought-loop, Open Design Point #4);
// ADR 0038 decision 1 supersedes that "Bubble Tea only" scoping, so the
// exception is now to the Charm stack as a whole — still confined to
// this package. The no-new-deps convention holds everywhere else.
package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/portal/view"
	"github.com/flintwillow-software/opennavi/thought"
)

// DefaultFeedCap bounds the TUI's subscription mailbox (bounded
// drop-oldest; ReadAfter reports gaps as a UI notice).
const DefaultFeedCap = 1024

// Transport is the portal attachment seam: it is the unified portal stream
// (ADR 0019) — one stream per portal carrying the observation feed, the
// object surface, and creation. The same model serves in-process and remote
// because both bindings deliver the same contract; control ops return
// result-or-error for immediate UI feedback (stream acks arrive on the feed
// where the portal emits them).
type Transport = portal.Stream

// ── in-process transport ───────────────────────────────────────────────

// inProcessTransport attaches directly to the runtime through the
// component handles (NAVI-352): control through the thought-system
// handle, observation through the bounded subscription. The console user
// is the trusted principal pre-IAM, so control is direct. It is
// live-only: transcript restore applies to every portal and is tracked
// separately (NAVI-353).
type inProcessTransport struct {
	ts      thought.ThoughtSystem
	objects object.Surface
	feed    portal.Subscription
}

// NewInProcess builds the in-process transport from the portal's Deps: the
// thought-system handle for control, the runtime's observation source for the
// live feed, and the typed-object surface for everything the model renders
// (ADR 0017). A navi always exposes its own aggregates, so a TUI hosted by
// one always has a surface.
func NewInProcess(deps portal.Deps) (*inProcessTransport, error) {
	if deps.ThoughtSystem == nil {
		return nil, errors.New("tui: in-process transport requires a thought system")
	}
	if deps.Observation == nil {
		return nil, errors.New("tui: in-process transport requires an observation source")
	}
	if deps.Objects == nil {
		return nil, errors.New("tui: in-process transport requires an object surface")
	}
	return &inProcessTransport{
		ts:      deps.ThoughtSystem,
		objects: deps.Objects,
		feed:    deps.Observation.Subscribe(DefaultFeedCap),
	}, nil
}

func (t *inProcessTransport) Feed() portal.Subscription { return t.feed }

// Objects is the navi's typed-object surface, handed through Deps.
func (t *inProcessTransport) Objects() object.Surface { return t.objects }

// Close releases the feed subscription. Safe more than once.
func (t *inProcessTransport) Close() error {
	t.feed.Close()
	return nil
}

// newThoughtID builds a session-created thought id (pattern: the fg- ids).
func newThoughtID() string {
	return fmt.Sprintf("tui-%d", time.Now().UTC().UnixNano())
}

// Enqueue creates a session thought: foreground-tagged so it claims the
// foreground slot, with optional priority (1-10; out-of-range or
// 0 keeps the default 4) and not-before time.
func (t *inProcessTransport) Enqueue(prompt string, prio int, deferUntil time.Time) error {
	now := time.Now().UTC()
	if prio < 1 || prio > 10 {
		prio = 4
	}
	return t.ts.Enqueue(&thought.Thought{
		ID:         newThoughtID(),
		Prompt:     prompt,
		Priority:   prio,
		Status:     thought.ThoughtPending,
		Foreground: true,
		DeferUntil: deferUntil,
		CreatedAt:  now,
		UpdatedAt:  now,
	})
}

// ── remote transport (gateway stream attachment) ─────────────────────────

// NewRemote opens the unified stream at base (http://host:port of a gateway
// portal) presenting the credential creds produces, and returns the stream
// client. The client IS the transport: it implements portal.Stream
// (Feed/Objects/Enqueue/Close) and object.Surface, so a remote front-end is
// handed the same contract an in-process one is (ADR 0017/0019). OpenStream
// returns once the opening snapshot has arrived, so descriptors are ready
// before the model renders. A nil source presents no credential — which a
// development gateway accepts and a real one refuses (fail closed).
func NewRemote(base string, creds portal.CredentialSource) (*gateway.Client, error) {
	if base == "" {
		return nil, fmt.Errorf("tui: remote transport requires a base URL")
	}
	c := gateway.NewClient(base, creds)
	// Background, not a timeout: the stream must outlive this call (OpenStream
	// bounds only the opening snapshot).
	if err := c.OpenStream(context.Background()); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// objectThought is the wire name of the thought type the navi exposes
// (navi.TypeThought; the TUI cannot import the composition root).
const objectThought = "thought"

func stringField(obj object.Object, name string) string {
	v, _ := obj.Fields[name].(string)
	return v
}

func stringListField(obj object.Object, name string) []string {
	switch raw := obj.Fields[name].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Pump drives a Bubble Tea loop from a portal stream's feed. It runs on its
// own goroutine — never the queue's emitting goroutine — and is woken by the
// mailbox (portal.Waker) rather than a timer, so an idle portal is woken the
// instant an event lands and no cadence is chosen (ADR 0019 decision 5).
//
// A slow UI only loses its own events: send blocks on the program's message
// queue while the bounded, drop-oldest mailbox keeps the producer free, so a
// stuck UI reports a gap instead of stalling the navi. The cursor filter in
// Update keeps a duplicate delivery harmless (NAVI-380).
func Pump(ctx context.Context, feed portal.Subscription, send func(tea.Msg)) {
	cursor := 0
	for {
		wake := notifyChan(feed)
		evs, next, lost := feed.ReadAfter(cursor)
		if next > cursor {
			cursor = next
		}
		if len(evs) > 0 || lost {
			select {
			case <-ctx.Done():
				return
			default:
			}
			send(feedMsg{evs: evs, next: cursor, lost: lost})
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

// notifyChan returns the feed's push signal. A subscription that cannot wake
// a consumer yields a channel that never fires, so the pump drains once and
// waits (the caller chose a non-waking subscription).
func notifyChan(feed portal.Subscription) <-chan struct{} {
	if wk, ok := feed.(portal.Waker); ok {
		return wk.Notify()
	}
	return nil
}

// ── the model ────────────────────────────────────────────────────────────

// ModeKind selects the rendered screen.
type ModeKind string

const (
	// ModeHome is the TAB of the same name: a grid of chain tiles, as many as
	// fit (ADR 0050, superseding ADR 0038 decision 3). It is the default screen
	// because it answers the first question — what is running and what follows.
	ModeHome ModeKind = "home"
	// ModeCurrent is the `chats` tab (NAVI-749; UX doc §3): the cross-navi
	// table of foreground conversations. A conversation itself is a pushed
	// screen (ModeLive), reached with enter from the table.
	ModeCurrent ModeKind = "current"
	// ModeList is the `queue` tab: the thought table, enter opening a row in
	// current.
	ModeList ModeKind = "list"
	// ModeSettings is the `settings` tab: declared and honest about being empty
	// until there is something to configure.
	ModeSettings ModeKind = "settings"
	// ModeNavis is the `navis` tab (ADR 0058; UX doc §2): the fleet directory —
	// every configured peer, its kind, status, queue/memory facts, how it was
	// reached (local / relay:<name>), and its endpoint. It is a HUB screen, not
	// a per-navi one: it names many peers.
	ModeNavis ModeKind = "navis"
	// ModeNaviPage is the pushed navi page (NAVI-748; UX doc §2a): one navi in
	// full — queue DAG, running thought, queue, read-only config. It is a
	// pushed screen, not a tab, and keeps the tab it was entered from
	// highlighted (home or navis).
	ModeNaviPage ModeKind = "navipage"
	// ModeDetail and ModeLive are pushed screens reached from a tab (a
	// non-chat object's detail, and a thought opened from an outer tile or the
	// queue). They are not tabs themselves.
	ModeDetail ModeKind = "detail"
	ModeLive   ModeKind = "live"
	ModeInput  ModeKind = "input"
)

// badge is the live overlay for one object: state the descriptor carries but
// the event stream updates faster than a surface re-read (status), plus
// derived or transient state the descriptor does not carry at all — a derived
// blocked flag (ADR 0015), a checkpoint marker (sensitive, so absent from the
// served object), and a running preview (NAVI-335). The columns and cells come
// from the toolkit; the badge decorates them.
type badge struct {
	status     string
	blocked    bool
	activity   string
	at         time.Time // last activity time — the render computes the age (ticking clock)
	checkpoint bool      // thought carries a checkpoint (parked/resumable)
}

// thoughtUsage is one thought's latest token/turn accounting as the
// observation stream reported it (NAVI-703). ContextTokens is the prompt size
// the provider measured for the last round trip (the numerator of the context
// meter); ContextBudget is the thought's budget in tokens (0 = no budget
// declared, so the meter shows the count with no percentage); Turn/MaxTurns
// are the run's round-trip position (MaxTurns 0 before the first turn).
type thoughtUsage struct {
	ContextTokens int
	ContextBudget int
	Turn          int
	MaxTurns      int
}

// feedMsg delivers a drained mailbox batch to the model. next is the
// cursor the batch ends at; Update advances the model's cursor with it
// (NAVI-380 — the pump's goroutine must not touch the model).
type feedMsg struct {
	evs  []portal.Event
	next int
	lost bool
}

// unseen drops the events at or before the consumer cursor. Mailbox
// sequences are assigned in delivery order, so already-applied events
// form a prefix — the filter is allocation-free.
func unseen(evs []portal.Event, cursor int) []portal.Event {
	start := 0
	for start < len(evs) && evs[start].Seq < cursor {
		start++
	}
	return evs[start:]
}

// tuiModel is the Bubble Tea model: pure state + Init/Update/View, so
// all of it is unit-testable without a terminal (the tea program is
// only assembled by Run).
type tuiModel struct {
	transport Transport
	feed      portal.Subscription
	cursor    int
	// objects is the typed-object surface the model renders and acts through
	// (ADR 0017) — the same contract in-process and remote.
	objects object.Surface
	// types is the exposed descriptor set (loaded once the surface answers)
	// and typeIdx selects which one the list renders, so every exposed type is
	// reachable without a per-type screen. typesErr is why the last load
	// failed, so an empty screen can say why.
	types    []object.Type
	typesErr error
	typeIdx  int
	// list is the selected type's page, resolved by the toolkit; items keeps
	// the objects it carried so the live overlay can read fields the declared
	// columns do not include.
	list  view.List
	items map[string]object.Object
	// badges is the live overlay keyed by object id; detail is the open
	// object's descriptor-driven view (ModeDetail).
	badges map[string]badge
	detail *view.Detail
	// naviConfig is the `navi_config` object the settings tab renders
	// (NAVI-705), fetched from the object surface when the tab is entered.
	// nil before the first fetch or when the surface exposes no such type.
	naviConfig *object.Object
	// configLoaded records that a navi_config fetch was attempted, so the
	// settings page does not re-query a surface without the type every frame.
	configLoaded bool
	// The navis tab (UX doc §2): the fleet directory the hub peers supply. peers
	// is the current rows; navisSel is the selected row index; peersFn pulls
	// them and peersRefresh triggers the hub's refresh (SetPeers installs them).
	peers        []PeerRow
	navisSel     int
	peersFn      func() []PeerRow
	peersRefresh func()
	// favouriteToggle persists a favourite pin (the hub's settings file) when
	// one is installed; nil means the pin is local to this process.
	favouriteToggle func(name string) bool
	// attachHook lets the caller (the hub runtime) supply a peer stream when a
	// navi page opens for a peer the fleet has no stream for yet (an attach
	// that re-dials). Nil falls back to the fleet's already-open stream.
	attachHook func(name string) (PeerStream, error)
	// clipper copies text to the terminal clipboard when installed (the
	// navis-tab `c` connect command, NAVI-748); nil puts it on the status bar.
	clipper func(text string)
	// navisFilter / navisFilterText are the navis tab's active filter and the
	// bar text it was parsed from (NAVI-748).
	navisFilter     navisFilter
	navisFilterText string
	// The home fleet grid (NAVI-747): homeSel is the selected box index, and
	// naviPage is the peer the pushed navi page (NAVI-748) is showing.
	homeSel  int
	naviPage PeerRow
	// naviRegion is which of the navi page's four regions is focused (UX doc
	// §2a) and naviSteerID is the thought its running region is showing — the
	// target a steer typed there goes to.
	naviRegion  int
	naviSteerID string
	// chatThought is the thought whose transcript the shared chat component
	// currently holds, so a region that redraws every frame does not re-reset
	// the component to the same conversation.
	chatThought string
	// chatsSel is the selected row of the chats table (NAVI-749); chatPins is
	// the local pin set (`f` pins a chat; pinned chats sort first).
	chatsSel int
	chatPins map[string]bool
	// enqueueFromTab is the tab the staged enqueue flow was started from, so
	// finishing (or cancelling) returns there rather than always to the queue.
	enqueueFromTab int
	// The settings tab (NAVI-751): the hub's own settings snapshot, the row
	// selected, the in-place edit field, and the caller-supplied seam
	// (SetHubSettings).
	hubSettings        *HubSettings
	settingsErr        error
	settingsLoaded     bool
	settingsSel        int
	settingsEditing    bool
	settingsInput      string
	settingsLoad       func() (HubSettings, error)
	settingsSave       func(HubSettings) error
	settingsOpenEditor func(path string) error
	// nowFn is the clock the age renders read (a stale box's "last seen 4m").
	// Nil until installed; a nil clock falls back to time.Now.
	nowFn func() time.Time
	// configMissing is true when the surface exposes no navi_config type (as
	// opposed to a read that failed, which lands in configErr).
	configMissing bool
	configErr     error
	sel           int
	// listTop is the first row the queue table draws: the body is clipped at
	// the frame's height (frame.render keeps the first r.main lines), so a
	// page taller than the region MUST pick a window and move it with the
	// selection. Without it the marker walked off the bottom of the screen and
	// every row below the fold was unreachable — there was no scrolling at
	// all. Maintained by bodyList.
	listTop int
	mode    ModeKind
	liveID  string
	// homeID is the thought the HOME tab tracks — the CHAIN CURSOR's node. On
	// home it is what the tile grid's selection rests on; it follows the queue
	// (see trackRunning) so the cursor is never stranded on a gone thought.
	// It is deliberately separate from liveID (a pushed conversation you
	// leave).
	homeID string
	// naviLabel is the name this navi declares, when the transport can supply
	// it (local in-process: the composition root's name). It is empty when the
	// name is not known, and the footer then omits the name rather than
	// inventing one.
	naviLabel string
	// tabFrom is the tab a PUSHED screen was opened from (-1 when none), so the
	// tab bar keeps marking that tab instead of jumping to an unrelated one
	// while the reader is looking at a detail or a live conversation.
	tabFrom int
	// dagFocus is whether home's chain grid owns the keyboard while the
	// `current`-style steer input does not: the arrows move the chain cursor.
	// Like inputFocused it is a focus state within a tab, not a screen mode.
	dagFocus bool
	// dagSelID is the chain node the grid cursor rests on, remembered by id so
	// a feed event that reorders the tiles cannot strand the cursor.
	dagSelID string
	// chainBudget is the row budget the last chain tile was given; the key
	// routing reads the same budget the render used.
	chainBudget int
	// inputFocused is whether the persistent steer/enqueue input owns the
	// keyboard. It is true on arrival (steering is the default gesture, ADR
	// 0038 decision 3) and `esc` on an empty buffer blurs it, so the plain
	// action letters can act on the focused object without leaving the screen.
	// This is a focus state WITHIN a screen, not a screen mode: the defect the
	// revamp removes is actions gated on `m.mode`, not on which widget is
	// focused.
	inputFocused bool
	// The fleet (NAVI-1041, ADR 0077): every navi peer the hub holds an open
	// stream for, keyed by name, in peer-list order; attached is the peer the
	// focused peer-scoped screen reads and writes through (see fleet.go).
	peersByName map[string]*peerState
	peerOrder   []*peerState
	attached    string
	// actionMenu is the leader (`ctrl+a`) menu: the focused object's declared
	// actions, so an action is reachable even while the input owns the
	// keyboard. Empty when the menu is closed.
	actionMenu []view.Action
	// menuOpen is true while the action menu is showing.
	menuOpen bool
	// pendingConfirm holds the declared action waiting for the operator's
	// yes/no, and confirmName the object it acts on. A descriptor that sets
	// Confirm: true dispatches ONLY through this overlay (ADR 0038 decision 8,
	// NAVI-591): the keystroke that chose the action opens the overlay, and
	// the action fires on an explicit `y`. Every path — the leader menu and
	// the plain action letters — goes through dispatchDeclared, so there is
	// no way to reach the write without the confirmation it declared.
	pendingConfirm *view.Action
	confirmID      string
	// board and graph are the focused type's PRIMARY view when it is a board
	// or a graph (view.Primary): objects grouped by a declared board hint, or
	// wired by the type's declared relations. Both come from the view toolkit
	// — nothing here is per-type (ADR 0017, ADR 0038 decision 2) — and both
	// are rebuilt on every list refresh alongside the list.
	board view.Board
	graph view.Graph
	// chat is the shared conversation component (NAVI-589, ADR 0038
	// decision 5): home's running thought and a thought opened from the queue
	// render through this one implementation, which owns the turns, the
	// scroll viewport, and the per-turn blocks. Presentation-only — the
	// stream stays the source of truth.
	chat chat
	// transcripts accumulates each thought's conversation from the event
	// stream, regardless of which view is open, so a thought enqueued
	// from the list still shows its response when opened after it ran.
	// In-session only; durable restore is NAVI-353.
	transcripts map[string][]turn
	// usage is the latest token/turn accounting the observation stream
	// reported for each thought (NAVI-703): the prompt size the provider
	// measured, the thought's context budget, and the run's round-trip
	// position. It feeds the context/turn meter on `current` and the
	// single-thought view.
	usage map[string]thoughtUsage
	// input is the editable buffer WITH its cursor (NAVI-661): the arrow keys
	// move the caret so a typo mid-sentence can be fixed, and edit operations
	// live in input's methods so both input paths agree.
	input input
	// active reports the running thought's inference activity in the
	// home view status line (NAVI-335).
	active   string
	activeID string
	inputID  string
	// enqueue input flow: when inputID is set the input line attaches a
	// message to that thought; otherwise it walks the enqueue prompt
	// stages (0 prompt, 1 priority, 2 defer minutes) and Enqueues.
	enqueue   bool
	stage     int
	enqPrompt string
	// enqNavi is the navi the staged enqueue flow started on (NAVI-750): `n`
	// on the queue table enqueues on the selected row's navi. Empty means the
	// attached navi.
	enqNavi string
	enqPrio int
	enqMin  int
	status  string
	lost    bool

	// width and height are the terminal size, from tea.WindowSizeMsg
	// (NAVI-588). NewModel seeds them with a standard terminal so a model
	// built before the first resize still renders; Bubble Tea then delivers
	// the real size on start and on every resize.
	width  int
	height int
	// theme is the single source of colour and text style (theme.go).
	theme theme
	// keys is the declared keymap: what a key does and what the help
	// advertises are the same data (NAVI-593, ADR 0038 decision 7).
	keys keyMap
	// help renders the footer help from the active bindings, truncating to
	// the terminal rather than overflowing it.
	help help.Model
	// helpOpen is the full-screen help overlay (`?`), which shows every
	// binding in the current context grouped as columns.
	helpOpen bool
	// debug shows the diagnostic chrome (form factor, terminal size) in the
	// header. Off by default: it is information about the renderer, not about
	// the navi, so it belongs behind a toggle rather than in every screen's
	// chrome.
	debug bool

	// filter is the queue page's active filter (NAVI-592, ADR 0038
	// decision 4). Its zero value is "no filter"; it is translated to the
	// surface's object.Query.Filter in refreshList, so filtering is the
	// surface's job and the TUI only decides what to ask for.
	filter queueFilter
	// sortBy is the queue page's ordering. The zero value is the surface's
	// own order (newest first), so an untouched queue is unchanged.
	sortBy sortKey
	// filtering is true while the `/` filter bar owns the keyboard, so a
	// printable rune edits the filter text rather than acting on a row.
	filtering bool
	// filterInput is the buffer the filter bar edits before it is applied.
	filterInput string
	// commanding/commandInput are the `:` filter command bar (NAVI-597): a
	// predicate line parsed into the SAME queueFilter the toggles produce.
	commanding   bool
	commandInput string
}

// NewModel builds the model over a transport.
func NewModel(tr Transport) *tuiModel {
	if tr == nil {
		return newModel(nil)
	}
	return newModel(tr)
}

// newModel is NewModel's body, tolerating a nil transport: the hub model with
// an EMPTY peer list (NewEmptyHubModel) has no stream to read, and its navis
// tab says the peer list is empty.
func newModel(tr Transport) *tuiModel {
	m := &tuiModel{
		transport:   tr,
		items:       make(map[string]object.Object),
		badges:      make(map[string]badge),
		transcripts: make(map[string][]turn),
		peersByName: make(map[string]*peerState),
		mode:        ModeHome,
		theme:       newTheme(),
		keys:        defaultKeyMap(),
		help:        newHelp(),
		// No pushed screen yet, so no origin tab. -1 rather than 0 so an
		// unknown origin is distinguishable from "opened from home".
		tabFrom: -1,
		// Home is a chain GRID, so the grid owns the keyboard on arrival
		// (NAVI-661): the first gesture on home is walking chains, not typing.
		// `2` reaches the steer box on `current`, and `enter` on a chain opens
		// the thought.
		inputFocused: false,
		dagFocus:     true,
		// A model built before the first tea.WindowSizeMsg (a unit test, or
		// the instant before Bubble Tea delivers the real size) renders at a
		// standard terminal rather than at 0×0. The real size arrives as a
		// WindowSizeMsg on start, so this is a floor, not an assumption.
		width:  defaultWidth,
		height: defaultHeight,
	}
	// The degenerate one-entry fleet: NewModel(tr) over one stream is the hub
	// model with a single peer (ADR 0077 decision 1). SetPeerStreams replaces
	// the fleet with the hub's own; the label is "local" until the caller names
	// the peer (the hub runtime passes the peer's own name). A nil transport
	// is the empty fleet (an empty peers.yaml): no attached peer.
	if tr != nil {
		m.peersByName["local"] = &peerState{
			Name:   "local",
			stream: tr,
			feed:   tr.Feed(),
			items:  make(map[string]object.Object),
		}
		m.peerOrder = []*peerState{m.peersByName["local"]}
		m.attached = "local"
		m.attachState(m.peersByName["local"])
		m.loadTypes()
	}
	return m
}

// listPage bounds the page the list renders.
const listPage = 200

// defaultWidth and defaultHeight are the size a model renders at before the
// terminal reports its own (see NewModel). 80×24 is the classic terminal and
// sits in the standard form factor.
const (
	defaultWidth  = 80
	defaultHeight = 24
)

// loadTypes caches the exposed descriptors. A remote surface fetches them
// as its opening snapshot, so a failure is recorded and retried on the next
// feed batch rather than leaving the list empty forever.
func (m *tuiModel) loadTypes() {
	if m.objects == nil {
		return
	}
	types, err := m.objects.Types()
	if err != nil {
		m.typesErr = err
		return
	}
	if len(types) > 0 {
		m.types = types
		m.typesErr = nil
		// Start on a type that can be listed. The first registered type is
		// not necessarily one — a navi may register a collection type
		// (a thought's transcript entries) before the type it belongs to.
		if !listable(m.types[m.typeIdx]) {
			for i := range m.types {
				if listable(m.types[i]) {
					m.typeIdx = i
					break
				}
			}
		}
	}
}

// currentType is the descriptor the list renders.
func (m *tuiModel) currentType() (object.Type, bool) {
	if len(m.types) == 0 || m.typeIdx >= len(m.types) {
		return object.Type{}, false
	}
	return m.types[m.typeIdx], true
}

// refreshList re-reads the selected type's page through the surface and
// resolves it with the toolkit, so the list is descriptor-driven (ADR 0017)
// and identical in-process and remote.
func (m *tuiModel) refreshList() {
	t, ok := m.currentType()
	if !ok || m.objects == nil {
		return
	}
	// The filter goes to the surface (equality and $in, applied before
	// paging so a filtered page stays full — ADR 0028). The two axes the
	// surface's Filter cannot express (a priority range and a prompt
	// substring) are applied here, after the page is read.
	objs, next, err := m.objects.List(t.Name, m.filter.query(listPage))
	if err != nil {
		// A failed read clears the page. Keeping the previous type's rows on
		// screen under the new type's title is the worst of both: the reader
		// sees data that does not belong to what the panel says it is.
		m.list = view.List{}
		m.items = make(map[string]object.Object)
		m.sel = 0
		m.status = "list " + t.Name + ": " + err.Error()
		return
	}
	if st := m.attachedState(); st != nil {
		// The attached peer's page is the one the focused screen reads; keep
		// it on the peer's state so an attach switch back to it re-merges the
		// same rows (fleet.go).
		st.items = make(map[string]object.Object, len(objs))
		for _, o := range objs {
			st.items[o.ID] = o
		}
		st.loaded = true
	}
	// The cross-navi tables (the thought queue tab, the chats table) are a
	// client-side merge of every fleet peer's loaded page (ADR 0077 decision
	// 3), each row tagged with the peer it came from. The NAVI PAGE's queue
	// region is NOT the cross-navi table: it is this peer's own page (the
	// attached peer's rows), so a page for one navi stays that navi's.
	// With one peer the merge is that peer's page — the same rows the
	// single-stream model read.
	if t.Name == objectThought && len(m.fleet()) > 1 && m.mode != ModeNaviPage {
		objs = m.fleetQueueRows(t)
		next = ""
	}
	objs = m.applyClientFilters(objs)
	objs = m.globalOrder(objs)
	m.list = view.ListOf(t, objs, next)
	// The primary view's own resolution (NAVI-591): a type that declares a
	// board or a graph renders as one, so the toolkit's grouping and edges are
	// resolved alongside the list rather than on the render path.
	m.board = boardOf(t, objs)
	m.graph = graphOf(t, objs)
	m.items = make(map[string]object.Object, len(objs))
	for _, o := range objs {
		m.items[o.ID] = o
	}
	// The overlay is keyed by (peer, object id) and outlives the page, so a
	// row the filter removed must not keep a stale badge. Prune to what is on
	// screen: a filtered-out thought's live status is not this page's to show.
	// A merged (multi-peer) page keeps each peer's badge: its row belongs to
	// that peer.
	if len(m.fleet()) <= 1 {
		for key := range m.badges {
			peer, id := splitPeerKey(key)
			if peer != "" && peer != m.attached {
				continue
			}
			if _, on := m.items[id]; !on {
				delete(m.badges, key)
			}
		}
	}
	if m.sel >= len(m.list.Rows) {
		m.sel = len(m.list.Rows) - 1
	}
	if m.sel < 0 {
		m.sel = 0
	}
	m.refreshBlocked()
}

// applyFilterInput commits the filter bar's buffer: it parses the text into a
// filter, reports a parse error without applying it, and re-reads the page so
// the surface does the filtering (NAVI-592).
func (m *tuiModel) applyFilterInput() {
	f, errMsg := parseFilter(m.filterInput)
	if errMsg != "" {
		m.status = "filter: " + errMsg
		return
	}
	m.filter = f
	m.sel = 0
	m.refreshList()
	if m.filter.active() {
		m.status = "filtered: " + m.filter.describe()
	} else {
		m.status = "filter cleared"
	}
}

// applyClientFilters drops objects the surface's Filter could not exclude:
// the priority range and the prompt substring (see filter.go for why those two
// are client-side). A row arriving mid-filter is evaluated here, so it is
// subject to the active filter the same way a served page is.
func (m *tuiModel) applyClientFilters(objs []object.Object) []object.Object {
	if m.filter.priorityMin == 0 && m.filter.priorityMax == 0 &&
		strings.TrimSpace(m.filter.text) == "" && strings.TrimSpace(m.filter.navi) == "" {
		return objs
	}
	out := make([]object.Object, 0, len(objs))
	for _, o := range objs {
		if !m.filter.matchesPriority(intField(o.Fields["priority"])) {
			continue
		}
		if !m.filter.matchesText(stringField(o, "prompt")) {
			continue
		}
		if !m.queueNaviFilterMatches(o.ID, m.filter.navi) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// Init seeds the first screen from the surface. The feed is driven by the
// portal's Pump, not by a timer, so Init arms no command (ADR 0019
// decision 5).
func (m *tuiModel) Init() tea.Cmd {
	m.loadTypes()
	m.refreshList()
	// Seed home from the surface: a thought already running when the TUI
	// opens is what home shows, so the screen is correct on the first frame
	// rather than only after the next lifecycle event.
	m.trackRunning("")
	return nil
}

// Update is the Elm update: keys and feed batches mutate the model.
// statusExpiredMsg clears the transient status line after it has been on screen
// long enough to read. It is a message rather than a timer library so the model
// stays pure: the Update below hands back a tea.Tick, and the tick arrives as a
// message like any other.
type statusExpiredMsg struct{ shown string }

// statusTTL is how long a status message stays up. Long enough to read a
// delivery ack or an error, short enough that the footer returns to the navi's
// name on its own.
const statusTTL = 4 * time.Second

func expireStatus(shown string) tea.Cmd {
	return tea.Tick(statusTTL, func(time.Time) tea.Msg {
		return statusExpiredMsg{shown: shown}
	})
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case statusExpiredMsg:
		// Only clear if nothing newer replaced it: a second message landing
		// during the window owns the line, and its own tick will clear it.
		if m.status == msg.shown {
			m.status = ""
		}
		return m, nil
	case tea.WindowSizeMsg:
		// The TUI is sized by the terminal, not by an assumed 80 columns
		// (NAVI-588). Bubble Tea delivers this once on start and again on
		// every resize.
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case tea.KeyMsg:
		before := m.status
		if m.key(msg) {
			return m, tea.Quit
		}
		// A key that set a new status arms its expiry. Diffing around the
		// dispatch is what lets the 32 assignment sites stay plain
		// `m.status = …` instead of each remembering to schedule a tick.
		if m.status != "" && m.status != before {
			return m, expireStatus(m.status)
		}
		return m, nil
	case PeerFeedMsg:
		// One fleet member's batch (ADR 0077 decision 1): folded into THAT
		// peer's namespaced page, with its own cursor.
		m.applyPeerFeed(msg)
		return m, nil
	case feedMsg:
		// Apply only events past the consumer cursor, and never move the
		// cursor backwards: a duplicate delivery of an applied range must
		// not re-append its turns (NAVI-380).
		raw := msg.evs
		msg.evs = unseen(msg.evs, m.cursor)
		if len(raw) > 0 && len(msg.evs) == 0 {
			msg.lost = false // a fully-applied duplicate reports no gap
		}
		if msg.next > m.cursor {
			m.cursor = msg.next
		}
		before := m.status
		m.applyFeed(msg)
		if m.status != "" && m.status != before {
			return m, expireStatus(m.status)
		}
		return m, nil
	}
	return m, nil
}

func (m *tuiModel) View() string { return m.render() }

// refreshBlocked derives the display-only "blocked" state: a pending object
// whose dependency has not completed (ADR 0015). "Blocked" is not a lifecycle
// status, so it is computed from the objects the page carries — the same way
// in-process and remote.
func (m *tuiModel) refreshBlocked() {
	status := make(map[string]string, len(m.list.Rows))
	for _, row := range m.list.Rows {
		status[row.ID] = m.statusOf(row.ID)
	}
	for _, row := range m.list.Rows {
		m.setBadge(row.ID, func(b *badge) {
			b.blocked = false
			if m.statusOf(row.ID) != string(thought.ThoughtPending) {
				return
			}
			for _, dep := range stringListField(m.items[row.ID], "depends_on") {
				if status[dep] != string(thought.ThoughtComplete) {
					b.blocked = true
					return
				}
			}
		})
	}
}

// statusOf reports an object's status: the live overlay when the event stream
// has updated it, else the declared field the surface served.
func (m *tuiModel) statusOf(id string) string {
	if b, ok := m.badgeOf(id); ok && b.status != "" {
		return b.status
	}
	return stringField(m.items[id], "status")
}

// objectOf returns the object for id from the attached peer's page or, for a
// merged row, from the peer's own loaded page.
func (m *tuiModel) objectOf(id string) (object.Object, bool) {
	if o, ok := m.items[id]; ok {
		return o, true
	}
	if name := m.peerNameOfRow(id); name != "" {
		if st := m.peerForNavi(name); st != nil {
			o, ok := st.items[id]
			return o, ok
		}
	}
	return object.Object{}, false
}

// badgeKey namespaces a badge by peer: a MULTI-peer fleet keys its badges
// (peer, id) so two navis with the same thought id never share a badge
// (fleet.go's peerKey). The single-peer model (NewModel, attached "local")
// keeps the bare id, so the single-stream tests and the model's overlay seam
// are unchanged.
func (m *tuiModel) badgeKey(id string) string {
	if len(m.fleet()) > 1 && m.attached != "" {
		return peerKey(m.attached, id)
	}
	return id
}

// setBadge merges the live overlay for one object of the ATTACHED peer.
func (m *tuiModel) setBadge(id string, mutate func(*badge)) {
	key := m.badgeKey(id)
	b := m.badges[key]
	mutate(&b)
	m.badges[key] = b
}

// badgeOf reads the live badge for an object: the row's own peer when the
// cross-navi merge tagged it (its navi field), else the attached peer's.
func (m *tuiModel) badgeOf(id string) (badge, bool) {
	if len(m.fleet()) > 1 {
		if name := m.peerNameOfRow(id); name != "" {
			if b, ok := m.badges[peerKey(name, id)]; ok {
				return b, true
			}
		}
	}
	key := m.badgeKey(id)
	b, ok := m.badges[key]
	return b, ok
}

func (m *tuiModel) age(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return fmt.Sprintf("%ds", int(time.Since(t).Seconds()))
}

// applyFeed folds one drained mailbox batch into the model.
func (m *tuiModel) applyFeed(f feedMsg) {
	// A surface may not have answered with its descriptors yet (a stream that
	// opened before the snapshot landed). Retry on each pushed batch until it
	// answers, then read the page once.
	if len(m.types) == 0 {
		m.loadTypes()
		if len(m.types) > 0 {
			m.refreshList()
		} else if m.typesErr != nil {
			// Say why the screen is empty: an unreachable portal and a navi
			// that exposes nothing look identical otherwise.
			m.status = "portal: " + m.typesErr.Error()
		}
	}
	if f.lost {
		m.lost = true
		m.status = "notice: portal stream dropped events (slow UI — gap)"
	}
	for _, ev := range f.evs {
		switch ev.Category {
		case portal.CategoryQueue:
			m.queueEvent(ev)
		case portal.CategoryAck:
			m.ackEvent(ev)
		case portal.CategoryAgent:
			m.agentEvent(ev)
		}
	}
}

func (m *tuiModel) queueEvent(ev portal.Event) {
	if ev.Kind == "stream_lost" {
		m.lost = true
		m.status = ev.Detail
		return
	}
	// An object this run never saw arrived: re-read the page so the row
	// carries its declared fields (the live overlay cannot invent them).
	if _, known := m.items[ev.ThoughtID]; !known {
		m.refreshList()
	}
	// Some queue events are signals, not lifecycle transitions:
	// dependents_blocked says a park blocked other thoughts (NAVI-709),
	// graph_changed says an edge or field was rewritten (ADR 0051), and
	// neither names a new status for the thought. They must not overwrite the
	// row's badge with their own kind name or land a bogus system line in the
	// chat — displayStatus returns "" for them.
	status := displayStatus(ev.Kind)
	if status != "" {
		m.setBadge(ev.ThoughtID, func(b *badge) {
			b.status = status
			b.at = time.Now().UTC()
		})
	}
	if ev.Kind == "completed" && m.activeID == ev.ThoughtID {
		m.active = ""
		m.activeID = ""
	}
	// A dependency's completion releases its dependents: recompute the
	// derived blocked state from the objects the page carries.
	m.refreshBlocked()
	// Home follows the running thought as the queue changes (ADR 0038
	// decision 3): when the tracked thought finishes, the next one takes its
	// place. This runs on every lifecycle event because the pane re-derives on
	// lifecycle rather than at start-up.
	m.trackRunning(ev.ThoughtID)
	// Lifecycle transitions render as system lines in the live chat
	// window (NAVI-330): started/paused/resumed/completed/failed/...
	if ev.Kind != "enqueued" && status != "" {
		if m.mode == ModeLive && ev.ThoughtID == m.liveID {
			m.addTurn(turn{role: TurnSystem, text: status})
		}
	}
}

// trackRunning keeps home pointed at the thought worth watching. It is called
// on every lifecycle event, so the tracked thought follows the queue rather
// than being chosen once at start-up — which is what makes home correct in any
// session (`MaxConcurrent` defaults to 2, so "one running" is not a start-up
// property).
//
// The rule has three parts, and the middle one matters as much as the others:
//
//  1. A thought that is still on the board (pending, running, or paused) stays
//     tracked. Pausing the thought you are watching must NOT make it vanish
//     from under you — you paused it in order to resume it, and home is where
//     you do that.
//  2. When the tracked thought reaches a terminal state (complete/failed/
//     cancelled), the next running one takes its place — but if none is
//     running, THE FINISHED CONVERSATION STAYS ON SCREEN. Watching a thought
//     finish and then reading its result is the whole point of home; blanking
//     the transcript at the moment it completes destroys the thing the reader
//     was waiting for. The status suffix says `complete`, and the empty state
//     is reached by starting something new (or by the thought leaving the
//     page).
//  3. Home only falls to its empty state when there is nothing left to show:
//     no running thought, and the tracked one has left the page entirely.
//
// The reader's INPUT BUFFER IS NEVER DISCARDED here — the buffer is their text,
// and dropping it because the queue advanced is the same class of defect as a
// key that does nothing. It re-targets on send instead, and the panel title
// names the current target so the re-target is visible.
func (m *tuiModel) trackRunning(changed string) {
	// The `current` tab follows the RUNNING thought, and that is decided here
	// rather than by the home-tracking rules below: those key on homeID, which
	// is empty on `current`, so their early guard ("a change to a non-running
	// thought cannot matter") skipped the exact case that matters — the thought
	// being watched finishing while the next one starts.
	//
	// An explicitly opened thought is a PUSHED page (ModeLive), not this tab, so
	// following the runner here never yanks a reader away from something they
	// chose.

	// A lifecycle change to some OTHER thought cannot move the tracked one
	// unless that thought is now running (it may become the next target) —
	// otherwise there is nothing to re-derive.
	if changed != "" && changed != m.homeID && m.statusOf(changed) != "running" {
		return
	}
	// Still on the board (pending/running/paused): stay on it.
	if m.homeID != "" && m.isOnBoard(m.homeID) {
		return
	}
	next, ok := m.firstRunning()
	if !ok {
		// Nothing is running. Keep a finished conversation on screen (rule 2);
		// only fall to the empty state when the tracked thought is gone from
		// the page, or there was never one.
		if m.homeID != "" && m.isOnPage(m.homeID) {
			return
		}
		m.homeID = ""
		m.chat.reset(nil)
		return
	}
	if next == m.homeID {
		return
	}
	m.homeID = next
	m.loadTranscript(next)
}

// isOnBoard reports whether a thought is still somewhere home should stay
// pointed: not terminal, and not unknown. A thought that has left the page
// entirely is treated as gone.
func (m *tuiModel) isOnBoard(id string) bool {
	if id == "" {
		return false
	}
	if !m.isOnPage(id) {
		return false
	}
	switch m.statusOf(id) {
	case "complete", "failed", "cancelled":
		return false
	}
	return true
}

// isOnPage reports whether a thought is one the page carries, regardless of
// status. It is the difference between "finished" and "gone": a completed
// thought is still readable, and home keeps showing it until the page no longer
// has it (or a new thought starts running).
func (m *tuiModel) isOnPage(id string) bool {
	if id == "" {
		return false
	}
	if _, known := m.items[id]; known {
		return true
	}
	// The transcript cache outlives the page entry: a thought that scrolled
	// off the page can still be read from what the stream accumulated.
	_, cached := m.transcripts[id]
	return cached
}

// firstRunning returns the id of a running thought, in page order. It reads
// the live overlay first (the stream's own view of status) and falls back to
// the declared field, so it works before the overlay has any entry for a
// thought.
func (m *tuiModel) firstRunning() (string, bool) {
	for _, row := range m.list.Rows {
		if m.statusOf(row.ID) == "running" {
			return row.ID, true
		}
	}
	return "", false
}

// displayStatus maps queue event kinds onto friendly thought statuses
// (the seed uses ThoughtStatus vocabulary; the stream delivers event
// kinds).
func displayStatus(kind string) string {
	switch kind {
	case "enqueued", "resumed":
		return "pending"
	case "started":
		return "running"
	case "paused", "preempted":
		return "paused"
	case "awaiting_input":
		// A conversation resting in awaiting_input is its own state (ADR 0050
		// decision 12), never collapsed into paused.
		return "awaiting_input"
	case "completed":
		return "complete"
	case "failed":
		return "failed"
	case "cancelled":
		return "cancelled"
	case "graph_changed", "dependents_blocked", "persist_failed":
		// Signals, not lifecycle statuses: they name no new state for the
		// thought (see queueEvent).
		return ""
	}
	return kind
}

func (m *tuiModel) ackEvent(ev portal.Event) {
	if ev.Kind == "message_routed" {
		// Steering deliveries render as user turns in the live chat
		// window, at the point they were injected (NAVI-330):
		// context-append and resume-with-message land a user turn; a
		// rejected delivery stays a status/rejection line.
		if ev.Delivery != "" && m.mode == ModeLive && ev.ThoughtID == m.liveID {
			label := "steered"
			if ev.Delivery == string(thought.PathRespond) {
				label = "replied"
			}
			m.addTurn(turn{role: TurnUser, text: "(" + label + " — " + ev.Delivery + ")"})
		}
		if ev.Delivery == "" {
			m.status = fmt.Sprintf("✗ %s: %s", ev.ThoughtID, ev.Detail)
		} else {
			m.status = fmt.Sprintf("✓ delivered to %s (%s)", ev.ThoughtID, ev.Delivery)
		}
		return
	}
	m.status = fmt.Sprintf("%s: %s", ev.ThoughtID, ev.Detail)
}

func (m *tuiModel) agentEvent(ev portal.Event) {
	// Accumulate the conversation for every thought (bounded), not only
	// the live one, so opening a completed thought's live view shows its
	// response (in-session; durable restore is NAVI-353).
	m.chatAgentEvent(ev)
	// Usage/turn accounting (NAVI-703): message_end carries the provider's
	// token counts and the budget, turn_start carries the run's round-trip
	// position. Both feed the context/turn meter on `current` and `live`.
	m.usageAgentEvent(ev)
	// List view (NAVI-335): consume agent events for RUNNING thoughts —
	// latest tool call or delta snippet for the queue table's Output column
	// (NAVI-702). Home's conversation is already fed by chatAgentEvent.
	if m.mode == ModeList {
		m.homeAgentEvent(ev)
	}
}

// usageAgentEvent folds the token/turn facts an agent event carries into the
// per-thought usage map (NAVI-703). Events with neither usage nor turn data
// are ignored, and a message_end without usage never clears a count already
// reported — the map only ever holds what the stream actually sent.
func (m *tuiModel) usageAgentEvent(ev portal.Event) {
	u := m.usage[ev.ThoughtID]
	switch ev.Kind {
	case "message_end":
		if ev.Usage == nil && ev.ContextBudget == 0 {
			return
		}
		if ev.Usage != nil {
			u.ContextTokens = ev.Usage.InputTokens
		}
		if ev.ContextBudget > 0 {
			u.ContextBudget = ev.ContextBudget
		}
	case "turn_start":
		if ev.Turn == 0 {
			return
		}
		u.Turn = ev.Turn
		if ev.MaxTurns > 0 {
			u.MaxTurns = ev.MaxTurns
		}
	default:
		return
	}
	if m.usage == nil {
		m.usage = make(map[string]thoughtUsage)
	}
	m.usage[ev.ThoughtID] = u
}

// chatAgentEvent feeds an agent event into its thought's accumulated
// transcript, and into the rendered turns when that thought is live.
func (m *tuiModel) chatAgentEvent(ev portal.Event) {
	tr := m.transcripts[ev.ThoughtID]
	add := func(t turn) {
		tr = append(tr, t)
		if len(tr) > maxLiveTurns {
			tr = tr[len(tr)-maxLiveTurns:]
		}
	}
	switch ev.Kind {
	case "content_delta":
		// Accumulate deltas into ONE assistant turn.
		if n := len(tr); n > 0 && tr[n-1].role == TurnAssistant {
			tr[n-1].text += ev.Detail
		} else {
			add(turn{role: TurnAssistant, text: ev.Detail})
		}
	case "reasoning_delta", "agent_reasoning_delta":
		// Reasoning content (ADR 0038 decision 9). The upstream event does
		// not exist yet (NAVI-590), so this case is unreachable today — it is
		// here so that landing the event is a change to the provider and the
		// agent rather than to this fold. Accumulates like assistant text.
		if n := len(tr); n > 0 && tr[n-1].role == TurnThinking {
			tr[n-1].text += ev.Detail
		} else {
			add(turn{role: TurnThinking, text: ev.Detail, collapsed: false})
		}
	case "turn_start", "agent_start":
		add(turn{role: TurnSystem, text: ev.Kind})
	case "tool_call":
		add(turn{role: TurnTool, tool: m.clip(ev.Detail, 40), collapsed: true})
	case "tool_result":
		// A result lands on the trailing tool turn when there is one, so a
		// call and its result are ONE block rather than two.
		if n := len(tr); n > 0 && tr[n-1].role == TurnTool && tr[n-1].toolOut == "" {
			tr[n-1].toolOut = ev.Detail
		} else {
			add(turn{role: TurnTool, tool: "result", toolOut: ev.Detail, collapsed: true})
		}
	case "agent_end":
		add(turn{role: TurnSystem, text: "agent ended"})
	case "error":
		add(turn{role: TurnSystem, text: "error: " + m.clip(ev.Detail, 60)})
	default:
		add(turn{role: TurnSystem, text: ev.Kind})
	}
	m.transcripts[ev.ThoughtID] = tr
	// The shared chat renders whichever thought is on screen: the open one in
	// live, the tracked one on home (ADR 0038 decision 5, one renderer).
	//
	// sync, not reset: reset is for OPENING a conversation and pins the view
	// to the tail, so calling it on every streamed event put `following` back
	// to true several times a second and the next render yanked a scrolled-
	// back reader to the bottom — scrolling a live conversation was
	// impossible.
	if m.mode == ModeLive && m.liveID == ev.ThoughtID {
		m.chat.sync(tr)
	}
}

// homeAgentEvent updates the running thought's Output-column preview
// (NAVI-335, NAVI-702) from agent events.
func (m *tuiModel) homeAgentEvent(ev portal.Event) {
	// The preview is a SINGLE-LINE queue/footer string, so control characters
	// are neutralized BEFORE clipping: a newline carried in a content delta
	// would otherwise split the footer/header row in two and shift the whole
	// frame, which is how the thought output ended up painted over the chrome
	// (NAVI-704). sanitizeLine leaves UTF-8 intact, so it is safe before the
	// width-aware clip.
	preview := ""
	switch ev.Kind {
	case "content_delta":
		preview = m.clip(sanitizeLine(ev.Detail), 24)
	case "tool_call":
		preview = "⚙ " + m.clip(sanitizeLine(ev.Detail), 20)
	case "tool_result":
		preview = "→ " + m.clip(sanitizeLine(ev.Detail), 20)
	case "agent_end":
		preview = "done"
	default:
		return // lifecycle-ish agent events stay off the preview
	}
	if _, known := m.items[ev.ThoughtID]; known {
		m.setBadge(ev.ThoughtID, func(b *badge) {
			b.activity = preview
			b.at = time.Now().UTC()
		})
	}
	m.activeID = ev.ThoughtID
	m.active = preview
}

// addTurn appends a chat turn to the open conversation, and mirrors it into
// the thought's accumulated transcript so it survives a re-open. The chat
// component owns the scrollback bound.
func (m *tuiModel) addTurn(t turn) {
	m.chat.append(t)
	// Mirror into the conversation's transcript so a later re-attach renders
	// the same turns this screen is showing. It keys on the id of the thought
	// the chat is actually rendering — `current`'s or a pushed live one's —
	// rather than only liveID: on `current` liveID is empty, so the turn was
	// appended to the chat but never recorded, and the next loadTranscript
	// re-seeded from the stale transcript and showed the turn twice.
	if m.transcripts == nil {
		return
	}
	if id := m.conversationID(); id != "" {
		m.transcripts[id] = m.chat.turns
	}
}

// clip shortens s to at most n display columns. It is width-aware, not
// byte-aware, so it never splits a multi-byte rune (the NAVI-588 bug: the
// old byte slice corrupted any clipped CJK or emoji value).
func (m *tuiModel) clip(s string, n int) string {
	return truncate(s, n, "…")
}

// sanitizeLine neutralizes control characters before SINGLE-LINE
// rendering (NAVI-333): an embedded newline/CR/tab in a prompt would
// terminate the row early and fuse the next row onto the same
// physical line. Rune-aware (strings.Map), so UTF-8 content is left
// intact; render-only — the queue/persistence data never changes.
// The live CHAT view may legitimately wrap multi-line assistant
// content, so sanitization is scoped to single-line contexts (queue
// rows, status/input lines, and non-assistant chat lines).
func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// enterLive opens a thought's conversation: the persisted transcript detail,
// read through the object surface and resolved by the toolkit, so a completed
// thought opened after the fact shows its full conversation and the in-process
// and remote paths render the same thing (ADR 0017). Live events accumulate on
// top of the seed.
//
// It is the pushed detail screen; HOME is the default screen that tracks the
// running thought instead (see trackRunning).
func (m *tuiModel) enterLive(thoughtID string) {
	m.liveID = thoughtID
	m.mode = ModeLive
	m.inputFocused = true
	m.loadTranscript(thoughtID)
}

// loadTranscript loads a thought's conversation into the shared chat
// component, using the accumulated stream when there is one and the persisted
// transcript otherwise. It is the one place a conversation is attached to the
// chat, so home and live cannot drift.
func (m *tuiModel) loadTranscript(thoughtID string) {
	m.chatThought = thoughtID
	if tr := m.transcripts[thoughtID]; len(tr) > 0 {
		// The accumulated stream may have started mid-run: the prompt opens
		// the conversation when nothing else does.
		if tr[0].role != TurnUser {
			tr = append([]turn{{role: TurnUser, text: m.promptOf(thoughtID)}}, tr...)
			m.transcripts[thoughtID] = tr
		}
		m.chat.reset(tr)
		return
	}
	tr := m.seedTurns(thoughtID)
	m.transcripts[thoughtID] = tr
	m.chat.reset(tr)
}

// seedTurns reads a thought's transcript through the surface and maps it to
// turns. A navi with no datastore (or a thought with no persisted history yet)
// yields just the prompt, so an empty transcript still renders something.
func (m *tuiModel) seedTurns(thoughtID string) []turn {
	var out []turn
	surf, _, serr := m.surfaceFor(thoughtID)
	if serr != nil {
		// A down peer's conversation is simply not readable; the prompt (from
		// the loaded page) still renders, and the status line says why.
		m.status = "transcript " + thoughtID + ": " + serr.Error()
		surf = nil
	}
	if surf != nil {
		if t, ok := m.typeByName(objectThought); ok {
			detail := "transcript"
			if v, ok := view.Hint(t, object.ViewChat); ok && v.Detail != "" {
				detail = v.Detail
			}
			chat, err := view.ReadChat(surf, t.Name, thoughtID, detail, object.Query{Limit: listPage})
			if err != nil {
				// A failed transcript read is not silent: a completed thought
				// whose conversation will not load is a defect the reader should
				// see rather than a blank panel they must interpret.
				m.status = "transcript " + thoughtID + ": " + err.Error()
			} else {
				out = turnsOf(chat)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, turn{role: TurnUser, text: m.promptOf(thoughtID)})
	}
	return out
}

// turnsOf converts toolkit chat turns into the model's rendering turns.
func turnsOf(chat view.Chat) []turn {
	out := make([]turn, 0, len(chat.Turns))
	for _, t := range chat.Turns {
		// A seeded tool turn starts collapsed, exactly as a live one does: a
		// tool result is machine output that can be thousands of lines, so an
		// opened transcript must not open by dumping all of it. The live path
		// sets this in chatAgentEvent; the two must agree or the same
		// conversation renders differently depending on when it is opened.
		switch {
		case t.Role == "tool" || (t.Tool != "" && t.Output != ""):
			out = append(out, turn{role: TurnTool, tool: t.Tool, toolOut: t.Output, collapsed: true})
		case t.Tool != "" && t.Text == "":
			out = append(out, turn{role: TurnTool, tool: t.Tool, toolIn: t.Input, collapsed: true})
		default:
			role := TurnAssistant
			switch t.Role {
			case "user":
				role = TurnUser
			case "system":
				role = TurnSystem
			case "thinking":
				role = TurnThinking
			}
			out = append(out, turn{role: role, text: t.Text})
		}
	}
	return out
}

// promptOf returns a thought's prompt from the listed page (falling back to the
// id, so a conversation always has an opening turn).
func (m *tuiModel) promptOf(thoughtID string) string {
	if s := stringField(m.items[thoughtID], "prompt"); s != "" {
		return s
	}
	return thoughtID
}

// typeByName finds an exposed descriptor.
func (m *tuiModel) typeByName(name string) (object.Type, bool) {
	for _, t := range m.types {
		if t.Name == name {
			return t, true
		}
	}
	return object.Type{}, false
}

// key handles a key press; returns true when the user quits.
func (m *tuiModel) key(k tea.KeyMsg) bool {
	// The confirmation overlay (ADR 0038 decision 8) owns the keyboard while it
	// is up: an explicit `y` confirms, anything else cancels. It is checked
	// FIRST — before help, the tab bar, and the input — so while a declared
	// `Confirm: true` action is being asked about, no other key can hide the
	// question (a `?` behind which `y` would still fire) or reach the action
	// another way. ctrl+c still quits: there is always a way out.
	if m.pendingConfirm != nil {
		return m.confirmKey(k)
	}

	// The help overlay owns the keyboard while it is open: any key closes it
	// (a reader who opened it wants to get back, not to navigate from it).
	// `q` and ctrl+c still quit, so there is always a way out.
	if m.helpOpen {
		if matchesAny(k, m.keys.Quit) {
			return true
		}
		m.helpOpen = false
		return false
	}

	// The `:` filter command bar owns the keyboard while it is open (NAVI-597):
	// printable runes edit the predicate line; enter parses it into the same
	// queueFilter the toggles produce (or reports a syntax error); esc cancels.
	if m.commanding {
		switch k.String() {
		case "ctrl+c":
			return true
		case "esc", "escape":
			m.commanding = false
			m.commandInput = ""
		case "enter":
			m.commanding = false
			m.applyFilterCommand()
		case "backspace":
			if r := []rune(m.commandInput); len(r) > 0 {
				m.commandInput = string(r[:len(r)-1])
			}
		case "up", "down", "left", "right", "tab":
			// No cursor movement in the bar yet.
		default:
			if len(k.Runes) > 0 {
				m.commandInput += string(k.Runes)
			}
		}
		return false
	}
	// The filter bar owns the keyboard while it is open (NAVI-592): a
	// printable rune edits the filter text, and only explicit keys act. This
	// is the same rule the input follows — while a text field has focus, a
	// command letter is a character.
	if m.filtering {
		switch k.String() {
		case "ctrl+c":
			return true
		case "esc", "escape":
			// Abandon the edit: restore the text the bar opened with, so esc
			// is a true cancel rather than an implicit apply.
			if m.mode == ModeNavis {
				m.filterInput = m.navisFilterText
			} else {
				m.filterInput = m.filter.text
			}
			m.filtering = false
		case "enter":
			if m.mode == ModeNavis {
				m.applyNavisFilterInput()
			} else {
				m.applyFilterInput()
			}
			m.filtering = false
		case "backspace":
			if r := []rune(m.filterInput); len(r) > 0 {
				m.filterInput = string(r[:len(r)-1])
			}
		case "up", "down", "left", "right", "tab":
			// No cursor movement in the bar yet.
		default:
			if len(k.Runes) > 0 {
				m.filterInput += string(k.Runes)
			}
		}
		return false
	}
	// The tab bar is one keystroke away on EVERY screen (NAVI-661), including
	// while a text field has focus: a digit typed into the steer box would
	// otherwise make the tabs unreachable. This is checked before the input
	// rules below for exactly that reason.
	if m.tabKey(k) {
		return false
	}
	// `?` opens the overlay — but NOT while the steer input has focus, because
	// `?` is a character people type ("does this work?"), and swallowing it
	// would make the input unable to express a question. This is the same rule
	// the action letters follow: while the input owns the keyboard, printable
	// runes are text. `esc` reaches the blurred state, where `?` opens help.
	if matchesAny(k, m.keys.Help) && !m.inputOwnsKeyboard() {
		m.helpOpen = true
		return false
	}
	// Input mode owns the keyboard: every printable rune goes into the
	// buffer and only explicit control keys act. Command keys (q/n/a/p/s/…)
	// must never fire while typing — a real terminal delivers them one
	// rune per KeyMsg, so the command switch below would otherwise swallow
	// them (and q would quit mid-message).
	if m.mode == ModeInput {
		switch k.String() {
		case "ctrl+c":
			return true
		case "esc", "escape":
			m.mode = ModeList
			if m.enqueueFromTab == tabChats {
				m.mode = ModeCurrent
			}
			m.input = m.input.Reset()
			m.inputID = ""
			m.enqueue = false
			m.stage = 0
		case "enter":
			m.submitInput()
		case "backspace":
			m.input = m.input.Backspace()
		case "delete", "ctrl+d":
			m.input = m.input.Delete()
		case "left":
			m.input = m.input.Left()
		case "right":
			m.input = m.input.Right()
		case "home", "ctrl+a":
			m.input = m.input.Home()
		case "end", "ctrl+e":
			m.input = m.input.End()
		case "ctrl+u":
			m.input = m.input.KillToStart()
		case "ctrl+k":
			m.input = m.input.KillToEnd()
		case "up", "down", "tab":
			// Vertical movement has no meaning in a one-line field, and `tab`
			// is the focus key, so neither edits the buffer.
		default:
			if len(k.Runes) > 0 {
				m.input = m.input.Insert(string(k.Runes))
			}
		}
		return false
	}

	// The action menu (leader `ctrl+a`) is open: a letter picks one of the
	// focused object's DECLARED actions. It owns the keyboard while open, so
	// the same letter cannot both pick from the menu and type into the input.
	if m.menuOpen {
		return m.menuKey(k)
	}

	// The leader opens the menu for the focused object. `ctrl+a` is not a
	// printable rune, so it is reachable even while the input owns the
	// keyboard — that is what makes an action possible without leaving the
	// steer field. It is checked before the input so it always wins.
	if matchesAny(k, m.keys.Actions) {
		m.openActionMenu()
		return false
	}

	// Home is the chain grid (NAVI-661): its cursor owns the keyboard, so the
	// arrows walk chains and `enter` opens the selected thought on `current`.
	// There is no text field here, which is why this is checked before the
	// conversation path — home has no steer box to protect.
	if m.mode == ModeHome {
		return m.homeKey(k)
	}
	if m.mode == ModeNaviPage {
		return m.naviPageKey(k)
	}

	// The navis tab (ADR 0058; UX doc §2) is a plain table with no text field:
	// the arrows / jk walk the fleet rows, `r` re-dials (hub refresh), `f`
	// toggles the local favourite pin. It is checked before the generic
	// dispatch so `r`/`f` do not collide with other actions.
	if m.mode == ModeNavis {
		return m.navisKey(k)
	}

	// The settings tab is the hub's own settings, edited in place (NAVI-751):
	// arrows/jk walk rows, enter edits or toggles, e opens peers.yaml. No
	// surface text field except the in-place edit, which owns the keyboard
	// while it is open.
	if m.mode == ModeSettings {
		return m.settingsKey(k)
	}

	// The chats tab is a table of foreground conversations (NAVI-749): its
	// keys walk the rows, open a conversation, pin, or start a new chat — no
	// text field of its own, so it is dispatched before the conversation path.
	if m.mode == ModeCurrent {
		return m.chatsKey(k)
	}

	// The conversation screen (a pushed `live` conversation, or the navi
	// page's running region) carries a persistent input. While it has focus
	// every printable rune is text: a reader steering a thought writes prose,
	// and swallowing `s` to pause would make the input unusable — the same
	// defect as an advertised key that does nothing, in the other direction.
	// Actions are reached with the leader above, or by blurring the input with
	// `esc` (below) and using the plain letters.
	if m.mode == ModeLive {
		return m.conversationKey(k)
	}

	// The dispatch matches against the SAME bindings the help renders, so a key
	// cannot be advertised and handled differently (NAVI-593).
	switch {
	case matchesAny(k, m.keys.Quit):
		return true
	case matchesAny(k, m.keys.Home):
		m.goHome()
	case matchesAny(k, m.keys.Debug):
		// Toggle the diagnostic header (form factor, terminal size).
		m.debug = !m.debug
	case matchesAny(k, m.keys.Back) && m.mode == ModeDetail:
		m.mode = ModeList
		m.detail = nil
	case matchesAny(k, m.keys.Up):
		if m.mode == ModeList && m.sel > 0 {
			m.sel--
		}
	case matchesAny(k, m.keys.Down):
		if m.mode == ModeList && m.sel < len(m.list.Rows)-1 {
			m.sel++
		}
	case matchesAny(k, m.keys.Open) && m.mode == ModeList:
		if id, ok := m.focused(); ok {
			m.open(id)
		}
	case matchesAny(k, m.keys.Types) && m.mode == ModeList:
		if next, ok := m.nextListableType(); ok {
			m.typeIdx = next
			m.sel = 0
			m.detail = nil
			m.refreshList()
			m.status = "type: " + m.typeLabel(m.typeIdx)
		}
	case matchesAny(k, m.keys.Filter) && m.mode == ModeList:
		// `/` opens the filter bar seeded with the current text, so an
		// existing filter is editable rather than only replaceable.
		m.filtering = true
		m.filterInput = m.filter.text
	case matchesAny(k, m.keys.Command) && m.mode == ModeList:
		// `:` opens the filter COMMAND bar (NAVI-597), seeded with the toggle
		// state's predicate form so the command edits it rather than
		// replacing it.
		m.commanding = true
		m.commandInput = m.filter.commandText()
	case matchesAny(k, m.keys.Sort) && m.mode == ModeList:
		m.sortBy = nextSort(m.sortBy)
		m.refreshList()
		m.status = "sort: " + sortLabel(m.sortBy)
	case matchesAny(k, m.keys.ClearFilter) && m.mode == ModeList:
		if m.filter.active() {
			m.filter.clear()
			m.refreshList()
			m.status = "filter cleared"
		} else {
			m.status = "no filter to clear"
		}
	case matchesAny(k, m.keys.New) && m.mode == ModeList:
		m.enqueue = true
		m.inputID = ""
		m.stage = 0
		m.input = m.input.Reset()
		// `n` enqueues on the SELECTED ROW'S navi (UX doc §4): the row under
		// the cursor names the navi, falling back to the attached one when the
		// table is empty.
		m.enqNavi = m.naviName()
		if len(m.list.Rows) > 0 && m.sel >= 0 && m.sel < len(m.list.Rows) {
			if n := m.naviName(); n != "" {
				m.enqNavi = m.queueNaviOf(m.list.Rows[m.sel].ID)
			}
		}
		m.mode = ModeInput
	case matchesAny(k, m.keys.Attach) && m.mode == ModeList && len(m.list.Rows) > 0:
		m.enqueue = false
		m.inputID = m.list.Rows[m.sel].ID
		m.stage = 0
		m.input = m.input.Reset()
		m.mode = ModeInput
	default:
		// The action letters are bound to the FOCUSED OBJECT in every mode,
		// not to list mode (ADR 0038 decision 7).
		return m.actionKey(k)
	}
	return false
}

// isActionLetter reports whether a key is one of the plain action bindings.
// It is what lets a blurred conversation distinguish "pause this thought"
// (`s`) from "start writing a word containing s" — the action letters are
// reserved while blurred, and any other rune resumes typing.
func (m *tuiModel) isActionLetter(k tea.KeyMsg) bool {
	return matchesAny(k, m.keys.Pause, m.keys.Stop, m.keys.Resume, m.keys.Cancel, m.keys.End,
		m.keys.Retry, m.keys.RisePri, m.keys.DropPri)
}

// actionKey dispatches the plain action letters on the focused object. It is
// the shared tail of the keymap: the same letters mean the same thing on the
// queue, in detail, and on a conversation whose input is blurred.
func (m *tuiModel) actionKey(k tea.KeyMsg) bool {
	// `end` is the explicit portal close of an awaiting conversation (ADR 0050
	// decision 10), read from the declared binding so the footer and the
	// dispatch cannot disagree.
	if matchesAny(k, m.keys.End) {
		m.actOnFocused("end")
		return false
	}
	// `stop` is the active-cancel gesture on a running thought (ADR 0050
	// decision 10): it stops the turn's inference, not the conversation.
	if matchesAny(k, m.keys.Stop) {
		m.actOnFocused("stop")
		return false
	}
	switch k.String() {
	case "p", "P":
		id, ok := m.focused()
		if !ok {
			return false
		}
		prio := intField(m.items[id].Fields["priority"])
		if k.String() == "p" {
			prio = maxPriority(prio - 1)
		} else {
			prio = minPriority(prio + 1)
		}
		m.doAction("bump", id, prio)
	case "s":
		m.actOnFocused("pause")
	case "r":
		m.actOnFocused("resume")
	case "c":
		m.actOnFocused("cancel")
	case "R":
		m.actOnFocused("retry")
	}
	return false
}

// actOnFocused dispatches a zero-argument action on the focused object, or
// says why it did not. The status line carries the reason — an inert key with
// no explanation is the defect this replaces, and the check mirrors the menu's
// guard so the two agree about what applies.
//
// It resolves the action through the focused type's DECLARED actions and hands
// it to dispatchDeclared, so the plain letters are the same descriptor-driven
// path as the leader menu — including the `Confirm` guard (ADR 0038 decision
// 8). A verb the descriptor carries dispatches with its declared Confirm flag
// and args. A verb the descriptor does not carry is still sent (the surface is
// the authority on what it accepts, and refuses with an error that lands in
// the status line), but its Confirm flag is false: a descriptor that did not
// declare a confirmation has not asked for one.
func (m *tuiModel) actOnFocused(action string) {
	id, ok := m.focused()
	if !ok {
		m.status = "nothing focused for " + action
		return
	}
	if !actionApplies(action, m.statusOf(id)) {
		m.status = action + " does not apply to " + id + " (" + m.statusOf(id) + ")"
		return
	}
	a := view.Action{Name: action, Label: action}
	if t, ok := m.currentType(); ok {
		for _, declared := range view.Actions(t) {
			if declared.Name == action {
				a = declared
				break
			}
		}
	}
	m.dispatchDeclared(id, a)
}

// conversationKey handles a key on a screen with the persistent input (home,
// live). The input has focus by default; `esc` on an empty buffer blurs it, so
// the plain action letters become reachable without leaving the screen.
func (m *tuiModel) conversationKey(k tea.KeyMsg) bool {
	// Quit and the leader always win, focused or not.
	if k.String() == "ctrl+c" || (matchesAny(k, m.keys.Quit) && !m.inputFocused) {
		return true
	}
	// `tab` toggles focus explicitly, for a reader who does not want to clear
	// or leave anything.
	if matchesAny(k, m.keys.Focus) {
		m.inputFocused = !m.inputFocused
		return false
	}

	if !m.inputFocused {
		// Blurred: the scroll/fold keys stay the chat's, the ACTION LETTERS act
		// on the focused object, and any other printable rune re-focuses the
		// input and starts typing — so typing is never a mode you must
		// re-enter. The action letters are checked BEFORE the generic rune
		// case; otherwise every letter would re-focus and type, and the action
		// keys would be unreachable on the very screen this issue is about.
		switch {
		case chatHandles(k):
			m.chat.update(k)
			return false
		case matchesAny(k, m.keys.Back):
			m.leaveConversation()
			return false
		case matchesAny(k, m.keys.Send):
			m.inputFocused = true
			return false
		}
		if m.isActionLetter(k) {
			return m.actionKey(k)
		}
		if len(k.Runes) > 0 {
			m.inputFocused = true
			m.input = m.input.Insert(string(k.Runes))
			return false
		}
		return false
	}

	// Focused: printable runes are text, and only the keys that can never be
	// text act.
	switch {
	case matchesAny(k, m.keys.Blur):
		// Clear a non-empty buffer first; on an empty buffer `esc` BLURS the
		// input (staying on the screen) rather than leaving, so the action
		// letters are one key away. A second `esc` leaves the conversation.
		if m.input.String() != "" {
			m.input = m.input.Reset()
			return false
		}
		m.inputFocused = false
		return false
	case matchesAny(k, m.keys.Send):
		// Enter submits: steering on a running thought, enqueuing on home's
		// empty state. A newline needs a modifier, which is what a one-line
		// field implies.
		m.submitConversation()
		return false
	case matchesAny(k, m.keys.ClearIn):
		m.input = m.input.KillToStart()
		return false
	}
	// Editing keys, in their cursor-aware form: backspace deletes BEFORE the
	// caret and delete after it, so a typo mid-sentence is fixable.
	switch k.String() {
	case "backspace":
		m.input = m.input.Backspace()
		return false
	case "delete", "ctrl+d":
		m.input = m.input.Delete()
		return false
	case "left":
		m.input = m.input.Left()
		return false
	case "right":
		m.input = m.input.Right()
		return false
	case "home", "ctrl+a":
		m.input = m.input.Home()
		return false
	case "end", "ctrl+e":
		m.input = m.input.End()
		return false
	case "ctrl+k":
		m.input = m.input.KillToEnd()
		return false
	}
	if chatHandles(k) {
		m.chat.update(k)
		return false
	}
	if len(k.Runes) > 0 {
		m.input = m.input.Insert(string(k.Runes))
		return false
	}
	return false
}

// inputOwnsKeyboard reports whether a text input currently has focus, in which
// case a printable rune is text and must not be claimed as a command. It is
// the ONE predicate the dispatch consults for that rule, so the help key, the
// action letters, and any future printable binding cannot disagree about it.
func (m *tuiModel) inputOwnsKeyboard() bool {
	// The filter bar is a text field too (NAVI-592): while it is open a
	// printable rune is filter text, so `?` must type a question mark rather
	// than open help — the same rule the steer input follows.
	if m.filtering || m.commanding {
		return true
	}
	if m.mode == ModeInput {
		return true
	}
	// The settings tab's in-place edit field is a text field too (NAVI-751).
	if m.mode == ModeSettings && m.settingsEditing {
		return true
	}
	// The steer box lives on the pushed conversation (ModeLive) and on the
	// navi page's running region; home and the chats table have no text field.
	// This is the ONE place the "a printable rune is text" rule is decided, so
	// leaving a focused box out here would have made `?` open help over it.
	if m.mode == ModeLive {
		return m.inputFocused
	}
	if m.mode == ModeNaviPage && m.naviRegion == int(naviRegionRunning) {
		return m.inputFocused
	}
	return false
}

// leaveConversation returns from a conversation screen to the queue list,
// which is the navigable index.
func (m *tuiModel) leaveConversation() {
	m.mode = ModeList
	m.detail = nil
	m.inputFocused = true
}

// goHome returns to the home screen. Home is the default screen (ADR 0038
// decision 3) and must be reachable from wherever you are, or the default is
// a place you can only visit once. The tab bar of decision 4 is not built yet
// (NAVI-593), so this is the binding until it is; `1` is the tab bar's own
// home key, so it survives that change.
func (m *tuiModel) goHome() {
	m.mode = ModeHome
	m.detail = nil
	m.menuOpen = false
	m.actionMenu = nil
	m.pendingConfirm = nil
	m.confirmID = ""
	m.inputFocused = true
	// Re-derive the tracked thought: the queue may have moved while the list
	// was open.
	m.trackRunning("")
}

// submitConversation handles enter on a conversation screen. The input is
// CONTEXTUAL (ADR 0038 decision 3): a message box when there is a live target
// (pending, running, paused or an awaiting conversation), an enqueue box when
// there is none — so there is never a message field with no target.
func (m *tuiModel) submitConversation() {
	switch m.mode {
	case ModeNaviPage:
		// The running region's steer box: the target is the thought that
		// region is showing.
		if m.naviSteerID != "" && m.naviThoughtSteerable(m.naviSteerID) {
			m.sendSteerTo(m.naviSteerID)
			return
		}
	case ModeLive:
		if m.liveID != "" {
			m.sendSteer()
			return
		}
	}
	if m.homeID != "" {
		m.sendSteer()
		return
	}
	m.enqueueStep()
}

// openActionMenu builds the leader menu from the FOCUSED object's declared
// actions. It is descriptor-driven, so it needs no per-type binding and a new
// object type gets the menu for free (ADR 0038 decisions 2 and 7).
func (m *tuiModel) openActionMenu() {
	id, ok := m.focused()
	if !ok {
		m.status = "nothing focused"
		return
	}
	t, ok := m.currentType()
	if !ok {
		return
	}
	actions := m.actionsFor(t, id)
	if len(actions) == 0 {
		m.status = "no actions for " + id
		return
	}
	m.actionMenu = actions
	m.menuOpen = true
	m.status = "actions for " + id
}

// menuKey handles a key while the action menu is open: a letter dispatches the
// matching declared action, esc closes.
func (m *tuiModel) menuKey(k tea.KeyMsg) bool {
	if k.String() == "ctrl+c" {
		return true
	}
	if k.String() == "esc" || k.String() == "escape" {
		m.menuOpen = false
		m.actionMenu = nil
		m.status = ""
		return false
	}
	if len(k.Runes) == 1 {
		letter := string(k.Runes)
		id, ok := m.focused()
		if !ok {
			m.menuOpen = false
			m.actionMenu = nil
			return false
		}
		for _, a := range m.actionMenu {
			if menuLetter(a.Name) == letter {
				m.menuOpen = false
				m.actionMenu = nil
				m.dispatchDeclared(id, a)
				return false
			}
		}
		m.status = "no action on " + letter
		return false
	}
	return false
}

// actionsFor resolves the actions a type grants for one object: the
// descriptor's declared actions, minus the ones whose guard the object fails
// (a completed thought has nothing to pause) and minus the ones that already
// have a dedicated input. The filter is what keeps the menu honest — a menu
// entry that cannot work, or whose advertised key is taken by another entry,
// is the same defect as an advertised key that does nothing.
func (m *tuiModel) actionsFor(t object.Type, id string) []view.Action {
	out := make([]view.Action, 0, len(t.Actions))
	seen := make(map[string]bool, len(t.Actions))
	for _, a := range t.Actions {
		// `steer` and `respond` are deliberately absent: the persistent input IS
		// their UI, and their natural letters collide with `s` pause and `r`
		// resume.
		if a.Name == "steer" || a.Name == "respond" {
			continue
		}
		if !actionApplies(a.Name, m.statusOf(id)) {
			continue
		}
		letter := menuLetter(a.Name)
		if letter == "" || seen[letter] {
			continue // no key left for it: an unreachable entry is a lie
		}
		seen[letter] = true
		out = append(out, view.Action{Name: a.Name, Label: a.Label, Confirm: a.Confirm, Args: a.Args})
	}
	return out
}

// actionApplies reports whether an action is meaningful for a status. It is a
// display-side guard only: the surface still validates every call, so this
// cannot grant an action, only hide one that would be rejected. It mirrors the
// queue's own rules — in particular `cancel` does NOT apply to a running
// thought (the queue refuses it: "pause it before cancelling"), so offering it
// there would advertise a key whose only outcome is an error.
func actionApplies(action, status string) bool {
	switch action {
	case "pause":
		return status == "running"
	case "resume":
		return status == "paused"
	case "cancel":
		return status == "pending" || status == "paused"
	case "end":
		// The explicit portal close applies only to an awaiting conversation;
		// stopping a running turn is a different gesture (ADR 0050 decision 10).
		return status == "awaiting_input"
	case "stop":
		// The active-cancel / stop gesture applies only to a running turn
		// (ADR 0050 decision 10).
		return status == "running"
	case "retry":
		return status == "failed"
	case "steer":
		return status == "running"
	case "respond":
		return status == "awaiting_input"
	}
	return true
}

// dispatchDeclared is the ONE path a declared action takes to the write
// surface, and the one place `Confirm` is enforced (ADR 0038 decision 8,
// NAVI-591). A descriptor that sets `Confirm: true` does not act on the
// keystroke that picked it: the action is held in `pendingConfirm` and the
// overlay asks. A descriptor that does not set it dispatches immediately.
//
// Both the leader menu and the plain action letters come through here, so a
// declaration cannot be bypassed by reaching the same verb another way.
func (m *tuiModel) dispatchDeclared(id string, a view.Action) {
	if a.Confirm {
		held := a
		m.pendingConfirm = &held
		m.confirmID = id
		m.status = actionName(a) + " " + id + " needs confirmation"
		return
	}
	m.performDeclared(id, a)
}

// performDeclared runs a declared action against the object surface, supplying
// the args the descriptor carries for it (the bump priority is special-cased
// because the argument is a delta the descriptor cannot express). It is called
// from dispatchDeclared and from the confirmation overlay only.
func (m *tuiModel) performDeclared(id string, a view.Action) {
	switch a.Name {
	case "bump":
		m.doAction("bump", id, maxPriority(intField(m.items[id].Fields["priority"])-1))
	default:
		m.doAction(a.Name, id, 0)
	}
}

// confirmKey answers the confirmation overlay. Only `y` confirms: every other
// key, including `n` and esc, cancels the pending action — a modal whose
// default is "go" is not a confirmation. ctrl+c still quits (the one key that
// is guaranteed to work everywhere), and like any other non-`y` key it
// cancels rather than dispatches.
func (m *tuiModel) confirmKey(k tea.KeyMsg) bool {
	quit := matchesAny(k, m.keys.Quit)
	a := m.pendingConfirm
	id := m.confirmID
	m.pendingConfirm = nil
	m.confirmID = ""
	if a == nil {
		return quit
	}
	switch k.String() {
	case "y", "Y":
		m.performDeclared(id, *a)
	default:
		m.status = actionName(*a) + " cancelled"
	}
	return quit
}

// bodyConfirm draws the confirmation overlay: the action, the object it will
// act on, and the keys that answer it. It is a full-screen body, like help
// and the action menu, so the question cannot be mistaken for a status line.
func (m *tuiModel) bodyConfirm(f frame) []string {
	a := m.pendingConfirm
	if a == nil {
		return nil
	}
	label := actionName(*a)
	out := []string{
		"",
		" " + m.theme.Title("confirm · "+sanitizeLine(label)),
		"",
		" " + m.theme.Subtle("this will act ") + m.theme.Confirm(sanitizeLine(label)) + m.theme.Subtle(" ") + sanitizeLine(m.confirmID),
		"",
		" " + m.theme.Marker("y") + " " + m.theme.Subtle("confirm") +
			"   " + m.theme.Marker("n") + " " + m.theme.Subtle("cancel"),
	}
	return out
}

// menuLetter is the key that picks a declared action from the leader menu. It
// matches the plain binding where one exists, so the leader is a way to reach
// the SAME keys rather than a second vocabulary to learn: pause/s, resume/r,
// cancel/c, retry/R (case preserved so `R` retry does not collide with `r`
// resume), bump/p. An unknown action falls back to its first letter, and a
// caller drops any entry whose letter is already taken rather than
// advertising a key that cannot fire.
func menuLetter(name string) string {
	switch name {
	case "pause":
		return "s"
	case "resume":
		return "r"
	case "cancel":
		return "c"
	case "end":
		return "e"
	case "stop":
		return "x"
	case "retry":
		return "R"
	case "bump":
		return "p"
	}
	if name == "" {
		return ""
	}
	return strings.ToLower(name[:1])
}

// sendSteer routes the input buffer to the FOCUSED thought through the one
// write path (object.Surface.Act, ADR 0019 decision 7) — the same call the
// list's attach flow uses, so there is no second way to reach the queue. On
// home the target is the tracked thought; in live it is the open one. They are
// the same thought whenever home opened it, and re-targeting on send is what
// keeps a buffer written against one thought from silently steering another
// (see trackRunning).
func (m *tuiModel) sendSteer() {
	m.sendSteerTo(m.liveID)
}

// sendSteerTo steers the named thought with the input buffer: the shared
// delivery path for the `live` conversation, `current`, and the navi page's
// running region.
func (m *tuiModel) sendSteerTo(target string) {
	msg := strings.TrimSpace(m.input.String())
	if msg == "" || target == "" {
		return
	}
	action := m.messageAction(target)
	if err := m.act(target, action, map[string]any{"message": msg}); err != nil {
		m.status = action + " failed: " + err.Error()
		return
	}
	// The buffer clears on send, not on the ack: the ack arrives on the stream
	// and lands as a turn, and holding the text until then would let a slow
	// round trip block the next message.
	m.status = m.messageStatus(action, target)
	m.input = m.input.Reset()
}

// messageAction picks the delivery action for a message addressed to id by the
// thought's state: a message to an awaiting conversation wakes it through
// Respond (path respond), while every other live state routes through steer
// (RouteMessage's lifecycle-dependent delivery — Context append for pending,
// steering for running, resume-with-message for paused). The choice is made
// here on the surface action path so a remote client and an in-process one
// both get the Respond semantics (ADR 0050 decision 6).
func (m *tuiModel) messageAction(id string) string {
	if m.statusOf(id) == string(thought.ThoughtAwaitingInput) {
		return "respond"
	}
	return "steer"
}

// messageStatus is the confirmation line for a delivered message.
func (m *tuiModel) messageStatus(action, id string) string {
	if action == "respond" {
		return "replied to " + id
	}
	return "steered " + id
}

// submitInput handles enter in input mode: an attach-message flow steers
// the selected thought; otherwise it advances the enqueue stages
// (prompt -> priority -> defer).
func (m *tuiModel) submitInput() {
	if m.inputID != "" {
		if strings.TrimSpace(m.input.String()) != "" {
			action := m.messageAction(m.inputID)
			if err := m.act(m.inputID, action, map[string]any{"message": m.input.String()}); err != nil {
				m.status = action + " failed: " + err.Error()
			} else {
				m.status = m.messageStatus(action, m.inputID)
			}
		}
		m.mode = ModeList
		m.input = m.input.Reset()
		m.inputID = ""
		return
	}
	m.enqueueStep()
}

func maxPriority(p int) int {
	if p < 1 {
		return 1
	}
	return p
}

// parsePrio parses a priority 1-10 (empty/invalid keeps the default 4).
func parsePrio(s string) int {
	if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32); err == nil && n >= 1 && n <= 10 {
		return int(n)
	}
	return 4
}

// parseMinutes parses a deferral in minutes (empty/invalid = 0).
func parseMinutes(s string) int {
	if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32); err == nil && n > 0 {
		return int(n)
	}
	return 0
}

// enqueueStep walks the new-thought input stages (prompt -> priority
// -> defer minutes) and enqueues through the transport; the enqueued
// event comes back on the stream and lands the row in the queue view.
//
// It is shared by the list's staged `n` flow and `current`'s input, so there is
// one enqueue path rather than two. It returns to the screen it started on; the
// stream then delivers the new thought and the chain grid picks it up.
func (m *tuiModel) enqueueStep() {
	from := m.enqueueFromTab
	finish := func() {
		m.enqueue = false
		m.stage = 0
		m.input = m.input.Reset()
		m.inputFocused = false
		if from == tabChats {
			m.mode = ModeCurrent
			return
		}
		m.mode = ModeList
	}
	switch m.stage {
	case 0:
		m.enqPrompt = m.input.String()
		m.input = m.input.Reset()
		if strings.TrimSpace(m.enqPrompt) == "" {
			m.status = "enqueue cancelled: prompt is required"
			finish()
			return
		}
		m.stage = 1
		// Stay in the input, focused, so the next field is typed straight
		// away: the staged flow is one continuous gesture, not three visits to
		// a mode.
		m.inputFocused = true
	case 1:
		m.enqPrio = parsePrio(m.input.String())
		m.input = m.input.Reset()
		m.stage = 2
		m.inputFocused = true
	case 2:
		m.enqMin = parseMinutes(m.input.String())
		var notBefore time.Time
		if m.enqMin > 0 {
			notBefore = time.Now().UTC().Add(time.Duration(float64(m.enqMin) * float64(time.Minute)))
		}
		tr := m.transport
		if st := m.peerForNavi(m.enqNavi); st != nil {
			tr = st.stream
		}
		var err error
		if tr != nil {
			err = tr.Enqueue(m.enqPrompt, m.enqPrio, notBefore)
		} else {
			err = fmt.Errorf("tui: no peer stream to enqueue on")
		}
		if err != nil {
			m.status = "enqueue failed: " + err.Error()
		} else {
			deferNote := ""
			if !notBefore.IsZero() {
				deferNote = " (deferred)"
			}
			on := ""
			if m.enqNavi != "" {
				on = " on " + m.enqNavi
			}
			m.status = fmt.Sprintf("enqueued%s at p%d%s", on, m.enqPrio, deferNote)
		}
		finish()
	}
}
func minPriority(p int) int {
	if p > 10 {
		return 10
	}
	return p
}

// focused returns the id of the object the actions act on — the FOCUSED
// OBJECT, not "the selected row in list mode" (ADR 0038 decision 7). This is
// the fix for the defect the revamp started from: `selected()` returned false
// outside list mode, so every action key was inert on the chat screen where a
// reader most wants to pause or cancel the thought they are watching.
//
// The focused object is, per screen:
//
//	list    — the highlighted row
//	home    — the tracked thought (the running one, or the picked overview row)
//	live    — the open thought (the conversation you are reading)
//	detail  — the open object
//	input   — the object the staged flow attaches to, if any
//
// It is a pure read: the dispatch path (m.act) is unchanged and remains the
// one write path (ADR 0019 decision 7).
func (m *tuiModel) focused() (string, bool) {
	switch m.mode {
	case ModeHome:
		if m.homeID != "" {
			return m.homeID, true
		}
		// Nothing running: home's empty state enqueues rather than acting, so
		// there is no focused object. A stale selection must not leak through.
		return "", false
	case ModeLive:
		if m.liveID != "" {
			return m.liveID, true
		}
		return "", false
	case ModeCurrent:
		// The chats table (NAVI-749): the selected row is the focused chat.
		if r, ok := m.chatsSelected(m.chatRows()); ok {
			return r.ID, true
		}
		return "", false
	case ModeDetail:
		if m.detail != nil && m.detail.Object.ID != "" {
			return m.detail.Object.ID, true
		}
		return "", false
	case ModeInput:
		if m.inputID != "" {
			return m.inputID, true
		}
		return "", false
	}
	if m.sel < 0 || m.sel >= len(m.list.Rows) {
		return "", false
	}
	return m.list.Rows[m.sel].ID, true
}

// intField reads an int field that may have crossed the wire as a number.
func intField(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// open renders an object: a type that declares a chat view opens the
// conversation (the thought case), anything else opens the sectioned detail
// view. Both come from the descriptor, so a new type needs no new screen.
func (m *tuiModel) open(id string) {
	t, ok := m.currentType()
	if !ok {
		return
	}
	// Opening something pushes a page ON TOP of the tab you were on, so the tab
	// bar keeps marking that tab rather than jumping to `current`. Without this
	// a queue row's enter looked like a navigation to the current-thought tab.
	m.tabFrom = m.activeTab()
	if _, isChat := view.Hint(t, object.ViewChat); isChat {
		m.enterLive(id)
		return
	}
	surf, _, err := m.surfaceFor(id)
	if err != nil {
		m.status = "detail " + id + ": " + err.Error()
		return
	}
	d, err := view.ReadDetail(surf, t.Name, id)
	if err != nil {
		m.status = "detail " + id + ": " + err.Error()
		return
	}
	m.detail = &d
	m.mode = ModeDetail
}

// doAction dispatches a declared action through the object surface (ADR 0017):
// the descriptor decides what a type supports, so the model does not hardcode
// verbs per type, and the same call works in-process and remote.
// act dispatches a declared action on one object of the selected type through
// the surface — the single write path (ADR 0019 decision 7). Creation is the
// only exception (`Enqueue`), because an object that does not exist yet has no
// id to act on.
func (m *tuiModel) act(id, action string, args map[string]any) error {
	t, ok := m.currentType()
	if !ok {
		return fmt.Errorf("tui: no object surface")
	}
	// The write goes to the PEER THE ROW BELONGS TO (NAVI-1043, ADR 0077
	// decision 3): the merged queue table carries rows from every peer, and a
	// row's `navi` field names whose stream to write through. A peer that is
	// down refuses with a message naming the peer and why, rather than writing
	// to another peer or silently doing nothing.
	surf, peer, err := m.surfaceFor(id)
	if err != nil {
		return err
	}
	if err := surf.Act(t.Name, id, action, args); err != nil {
		if peer != "" {
			return fmt.Errorf("%s: %w", peer, err)
		}
		return err
	}
	return nil
}

// surfaceFor resolves the object surface a write for id goes to: the peer the
// row belongs to when the page is a multi-peer merge (the row's navi field),
// else the attached peer's surface. A peer whose stream is down is refused
// with a message naming it (NAVI-1043).
func (m *tuiModel) surfaceFor(id string) (object.Surface, string, error) {
	if len(m.fleet()) > 1 {
		if name := m.peerNameOfRow(id); name != "" {
			st := m.peerForNavi(name)
			if st == nil || st.stream == nil {
				return nil, name, fmt.Errorf("%s: not connected", name)
			}
			if !peerUp(st.Status) && st.Status != "" {
				return nil, name, fmt.Errorf("%s: %s — %s", name, st.Status, "not connected")
			}
			return st.stream.Objects(), name, nil
		}
	}
	if m.objects == nil {
		return nil, m.queueNaviName(), fmt.Errorf("tui: no object surface")
	}
	return m.objects, "", nil
}

// peerNameOfRow returns the navi a row belongs to when the cross-navi merge
// tagged it, else "".
func (m *tuiModel) peerNameOfRow(id string) string {
	if o, ok := m.items[id]; ok {
		if n := stringField(o, naviField); n != "" {
			return n
		}
	}
	// A chat row (chats tab) may come from another peer's page; look it up by
	// id across the fleet.
	for _, st := range m.fleet() {
		if _, ok := st.items[id]; ok && st.Name != m.attached {
			return st.Name
		}
	}
	return ""
}

// doAction dispatches one of the list's action keys. The descriptor decides
// what a type supports, so the model does not hardcode verbs per type, and the
// same call works in-process and remote.
func (m *tuiModel) doAction(action, id string, prio int) {
	args := map[string]any{}
	if action == "bump" {
		args["priority"] = prio
	}
	if err := m.act(id, action, args); err != nil {
		m.status = fmt.Sprintf("%s %s failed: %v", action, id, err)
		return
	}
	m.status = fmt.Sprintf("%s → %s", action, id)
}

// render draws the current screen into the terminal-sized frame (NAVI-588).
// The frame owns the width, the height, and the chrome; a screen returns
// body lines and never emits its own rule or sizes itself.
func (m *tuiModel) render() string {
	f := newFrame(m.width, m.height, m.theme)

	// The TAB BAR and FOOTER are the outermost chrome (NAVI-661): the tabs say
	// what this client can show, the footer says which navi you are attached
	// to. A pushed screen still belongs to a tab, so the bar stays put while
	// ModeDetail/ModeLive/ModeInput are open — losing the tabs on `enter` would
	// make leaving a pushed screen a guess.
	f.tabs = tabLabels
	f.activeTab = m.activeTab()
	f.naviName = m.naviName()

	// The HEADER region: where you are on the left, the secondary facts on the
	// right. The facts are the thought's lifecycle and the view's own state
	// (following, trimmed) — the things worth a glance that are not identity.
	f.title = m.panelLabel()
	f.subtitle = m.headerSubtitle()
	f.subtitleStyle = m.conversationStatusStyle()
	// The header is drawn when it has EITHER half. A tab screen has no title
	// (the tab bar names it) but often has a subtitle worth keeping — a
	// lifecycle, a count, the queue's active filter — so keying this on the
	// title alone silently dropped that information.
	f.hasHeader = f.title != "" || f.subtitle != ""

	// The EDITOR region: present only on screens that take typing. The input
	// is CONTEXTUAL (ADR 0038 decision 3) — a steer box when a thought is
	// running, an enqueue box when none is — so there is never a steer field
	// with no target.
	// The editor is the `current` tab's (and a pushed live conversation's).
	// Home is a chain grid with no text field (NAVI-661), and the box appears
	// only for a thought that still takes a message — pending, running, paused,
	// or an awaiting conversation — so there is never a steer field with no live
	// target.
	switch {
	case m.mode == ModeLive:
		f.inputPrompt = m.conversationInputPrompt()
	case m.mode == ModeNaviPage && m.naviRegion == int(naviRegionRunning) && m.naviRunningSteerable():
		// The navi page's running region is `current` for this navi: the steer
		// box is present only while the thought takes a message (ADR 0049
		// decision 3), and only while that region is the focused one.
		f.inputPrompt = m.naviPageInputPrompt()
	}
	// The overlay takes the whole screen: no editor region under it. The box is
	// not reachable while help is open (any key closes it), so reserving five
	// rows for it cost the overlay the room it needed and pushed its closing
	// hint off the bottom.
	if m.helpOpen {
		f.inputPrompt = ""
	}
	if f.inputPrompt != "" {
		if m.inputFocused {
			// The caret is drawn AT the cursor, not appended to the text: the
			// reader can move it, so drawing it at the end would show them a
			// position that is not where their next keystroke lands.
			f.input = m.input.String()
			f.inputCaret = m.input.cur
		} else {
			// Blurred: no caret, so a reader is never guessing which widget owns
			// the keyboard.
			f.input = m.input.String()
			f.inputCaret = -1
		}
	}

	// The NOTICE region: the one thing worth interrupting for is an incomplete
	// view (a dropped stream). It gets its own line above the status bar
	// rather than being a suffix on the title.
	if m.lost {
		f.notice = "stream gap — the portal dropped events (slow UI); this view may be incomplete"
	}
	// The diagnostic readout is a notice too: it is information about the
	// renderer, not about the navi.
	if m.debug {
		f.notice = f.form().String() + " " + itoa(f.width) + "×" + itoa(f.height)
		if m.lost {
			f.notice = "stream gap · " + f.notice
		}
		f.noticeStyle = m.theme.Subtle
	}

	// The STATUS region: the transient message on the left, the generated help
	// on the right. The running activity line rides on the left when there is
	// one, so the thing a thought is DOING right now is visible without
	// opening it (NAVI-335).
	f.status = m.status
	// On a conversation screen the footer carries the LIFECYCLE (`live ·
	// following`), which used to sit in the header. A transient message still
	// wins while it is showing, since it expires on its own and the lifecycle
	// does not.
	if f.status == "" && m.mode == ModeLive {
		f.status = m.chatStatus()
	}
	// The queue's filter/sort rides the footer, immediately left of the keybind
	// hint: both are things the reader consults about the CONTROLS rather than
	// about the content.
	if m.mode == ModeList {
		f.notes = m.listNotes()
	}
	// Home reports how much work the grid is showing: the number of CHAINS (tiles)
	// and the number of thoughts in them. A per-tile label cannot say this — it
	// counts nodes, which reads as a chain count.
	if f.status == "" && m.mode == ModeHome {
		f.status = m.homeSummary()
	}
	if f.status == "" && m.mode == ModeNaviPage {
		f.status = m.naviPageSummary()
	}
	if m.mode == ModeList && m.status != "" {
		// The running thought's output is the table's last column now, not a
		// footer activity line (NAVI-702). A transient message still rides
		// the status bar.
		f.status = sanitizeLine(m.status)
	}
	f.help = m.helpText(f)

	// A terminal below the floor gets a notice rather than a corrupted row.
	if f.tooNarrow() {
		f.inputPrompt = ""
		f.notice = "terminal too narrow — need at least " + itoa(narrowFloor) + " columns, have " + itoa(f.width)
		f.noticeStyle = m.theme.Warn
		f.hasHeader = true
		return f.render("", []string{}, "")
	}

	return f.render("", m.bodyLines(f), "")
}

// headerSubtitle is the HEADER region's right-hand text: the secondary facts
// about what you are looking at. On a conversation that is the context/turn
// usage meter (NAVI-703); on the queue the running thought's output is the
// table's last column (NAVI-702), not a header line.
func (m *tuiModel) headerSubtitle() string {
	if m.mode == ModeLive {
		// The conversation's lifecycle (`live · following`) moved to the STATUS
		// BAR at the bottom: it is a running state, not a title, and the header
		// row it occupied was the gap between the chrome and the transcript.
		//
		// What IS here is the context/turn meter (NAVI-703): the one fact about
		// a running thought that is neither its identity nor its content, and
		// that the reader wants at a glance without opening anything. Both
		// conversation views (`current` and the single-thought `live` view)
		// share it through this one function.
		return m.usageMeter(m.conversationID())
	}
	if m.mode == ModeHome {
		return ""
	}
	// The queue's filter/sort moved to the STATUS BAR (left of the keybind
	// hint): it is a property of the screen's controls, not a title, and the
	// header row it occupied was a gap between the chrome and the table.
	// The running thought's output is no longer a header line either: it
	// rides the table's last column (NAVI-702).
	return ""
}

// usageMeter renders a thought's context and turn usage as a percentage and a
// bar (NAVI-703), for the header's right half on `current` and `live`. It
// returns empty when the stream has reported nothing for the thought (no
// usage yet, e.g. a completed transcript opened after the fact).
//
// Two meters, in one line:
//
//	ctx 42% ████░░░░░░  ·  turn 3/32 9% █░░░░░░░░░
//
// The bar is ten cells wide, filled by display width (lipgloss-safe block
// characters, colour-free so it survives NO_COLOR and a monochrome terminal
// reads the percentage). A budget of 0 (none declared) or MaxTurns of 0 (before
// the first turn) shows the count without a percentage rather than a made-up
// denominator.
func (m *tuiModel) usageMeter(id string) string {
	u, ok := m.usage[id]
	if id == "" || !ok {
		return ""
	}
	var parts []string
	if u.ContextTokens > 0 || u.ContextBudget > 0 {
		parts = append(parts, meterPart("ctx", u.ContextTokens, u.ContextBudget, "tokens"))
	}
	if u.MaxTurns > 0 {
		parts = append(parts, meterPart("turn", u.Turn, u.MaxTurns, ""))
	}
	return strings.Join(parts, "  ·  ")
}

// meterPart formats one percentage-and-bar meter (`label NN% ████░░░░░░`).
// count is the used amount and total the denominator; total <= 0 means the
// denominator is unknown, so only the count is shown. unit, when set, is
// appended to a count-only reading (`ctx 1234 tokens`).
func meterPart(label string, count, total int, unit string) string {
	if total <= 0 {
		if count <= 0 {
			return ""
		}
		s := label + " " + itoa(count)
		if unit != "" {
			s += " " + unit
		}
		return s
	}
	pct := count * 100 / total
	if pct > 100 {
		pct = 100
	}
	if pct < 0 {
		pct = 0
	}
	return label + " " + itoa(pct) + "% " + bar(pct)
}

// barWidth is the meter bar's width in display columns.
const barWidth = 10

// bar draws a horizontal meter bar of barWidth cells, filled to pct percent.
// Plain block characters, so it survives NO_COLOR and every terminal. The fill
// is floored (pct*barWidth/100), so a small non-zero percentage shows as an
// empty bar next to its number: the percentage is the precise reading, the bar
// the at-a-glance one.
func bar(pct int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := pct * barWidth / 100
	return strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)
}

// panelLabel is the label on the panel's top edge: the screen and the object
// it is showing, so the frame says where you are without a separate header.
func (m *tuiModel) panelLabel() string {
	switch m.mode {
	case ModeHome, ModeCurrent, ModeSettings, ModeNavis:
		// No title. These are the TAB SCREENS: the tab bar above already names
		// them, and repeating it in a header put a second label between the tabs
		// and the rule. What is left is the subtitle (a count, a lifecycle, the
		// view's state), which is information rather than a name.
		return ""
	case ModeLive:
		return "chat · " + m.liveID
	case ModeNaviPage:
		// The push keeps the tab it came from marked; the page's own title
		// lives in its body (NAVI-748) rather than in the header, so the stub
		// costs no row.
		return ""
	case ModeDetail:
		if m.detail != nil {
			return "detail · " + m.detail.Title
		}
		return "detail"
	case ModeInput:
		// No header: the tab bar above already says where you are and the
		// staged flow names itself at the bottom. A bare "input" title was
		// saying it a third time.
		return ""
	}
	// The queue is a TAB SCREEN, so it carries no title: the tab bar says
	// `queue`. Its STATE — an active filter and the sort key — moves to the
	// subtitle, which is the header's right half. That keeps the NAVI-592
	// contract (a filter that hides rows is never silent) without giving the
	// page a name it already has.
	return ""
}

// listNotes is the queue page's own state as a subtitle: the type being shown,
// an active filter, and a non-default sort. Empty when there is nothing to say.
func (m *tuiModel) listNotes() string {
	// No type name here. The table's own columns say what it is showing, and
	// the label cost a whole row between the chrome and the table — which is
	// what "there is still a gap" turned out to be. Only the STATE that is not
	// visible in the rows themselves belongs here: an active filter, a sort.
	var notes []string
	if m.filter.active() {
		notes = append(notes, "filter: "+m.filter.describe())
	}
	if m.sortBy != sortDefault {
		notes = append(notes, "sort: "+sortLabel(m.sortBy))
	}
	return strings.Join(notes, " · ")
}

// typeLabel is a type's name for a LIST context. The descriptor's own Label
// is singular — it names one object in a detail view ("Thought") — while a
// list view carries its own plural label ("Thoughts"). Using the singular for
// a list reads wrong ("the Thought list" for six thoughts), so the list
// view's label wins where the descriptor declares one.
func (m *tuiModel) typeLabel(idx int) string {
	if idx < 0 || idx >= len(m.types) {
		return "objects"
	}
	t := m.types[idx]
	if v, ok := view.Hint(t, object.ViewList); ok && v.Label != "" {
		return v.Label
	}
	if t.Label != "" {
		return t.Label
	}
	return t.Name
}

// nextListableType is the next type in declaration order that can be listed
// on its own, wrapping around. It returns false when there is no other one,
// so the switcher does not cycle onto a type it cannot render.
func (m *tuiModel) nextListableType() (int, bool) {
	n := len(m.types)
	if n == 0 {
		return 0, false
	}
	for step := 1; step <= n; step++ {
		i := (m.typeIdx + step) % n
		if listable(m.types[i]) {
			return i, i != m.typeIdx
		}
	}
	return m.typeIdx, false
}

// listable reports whether a type is meant to be listed on its own. A type
// with no list view is reached through another type's detail collection — the
// `entry` type is a thought's transcript, and its provider refuses a bare
// List — so the type switcher must not offer it. Cycling to it rendered the
// previous type's rows under the new type's title, because the failed List
// left the model's stale page in place.
func listable(t object.Type) bool {
	v, ok := view.Hint(t, object.ViewList)
	return ok && len(v.Columns) > 0
}

// bodyLines dispatches to the current screen and returns its body rows. The
// action menu, when open, is drawn OVER the screen's body: it is a transient
// overlay, not a screen, so it costs no mode and the reader keeps their
// context behind it.
func (m *tuiModel) bodyLines(f frame) []string {
	if m.helpOpen {
		return m.bodyHelp(f)
	}
	if m.pendingConfirm != nil {
		return m.bodyConfirm(f)
	}
	if m.menuOpen {
		return m.bodyActionMenu(f)
	}
	switch m.mode {
	case ModeDetail:
		return m.bodyDetail(f)
	case ModeHome:
		return m.bodyHomeFleet(f)
	case ModeNaviPage:
		return m.bodyNaviPage(f)
	case ModeCurrent:
		return m.bodyChats(f)
	case ModeSettings:
		return m.bodySettings(f)
	case ModeNavis:
		return m.bodyNavis(f)
	case ModeLive:
		return m.bodyLive(f)
	case ModeInput:
		return m.bodyInput(f)
	}
	return m.bodyListFor(f)
}

// bodyHelp is the full-screen help overlay (`?`): every binding live in the
// current context, grouped as columns. It is generated from the same keymap
// the dispatch uses, so it cannot list a key that does nothing — which is the
// whole reason the keymap is declared rather than compared (ADR 0038
// decision 7).
func (m *tuiModel) bodyHelp(f frame) []string {
	km := m.keyMapFor()
	title := "keybinds · " + m.tabName()
	out := []string{"", " " + m.theme.Title(title), ""}

	// The bindings are rendered HERE rather than through bubbles/help's
	// FullHelpView, for two reasons: that view right-aligns each column inside
	// its share of the width (which pushed the list away from the left edge),
	// and it pads to the frame rather than to the content. Laying the columns
	// out directly is a dozen lines and gives the left-justified list this
	// screen is for (NAVI-661).
	groups := km.FullHelp()
	// One column per group, sized to that group's widest binding.
	colW := 0
	for _, g := range groups {
		for _, b := range g {
			if w := bindingWidth(b); w > colW {
				colW = w
			}
		}
	}
	colW += 2 // gutter between columns (one column of air on each side)
	// Wrap the groups into as many columns as the width allows.
	perRow := f.innerWidth() / maxInt(1, colW)
	if perRow < 1 {
		perRow = 1
	}
	for start := 0; start < len(groups); start += perRow {
		end := start + perRow
		if end > len(groups) {
			end = len(groups)
		}
		row := groups[start:end]
		height := 0
		for _, g := range row {
			if len(g) > height {
				height = len(g)
			}
		}
		for i := 0; i < height; i++ {
			var line string
			for c, g := range row {
				if i < len(g) {
					line += fit(bindingCell(g[i], m.theme), colW)
				} else if c < len(row)-1 {
					line += strings.Repeat(" ", colW)
				}
			}
			out = append(out, " "+line)
		}
		if end < len(groups) {
			out = append(out, "")
		}
	}
	// The closing hint is PINNED to the bottom of the region. Appending it to a
	// list that already fills the frame let the renderer clip it away, so the
	// one line telling the reader how to get out was the line that vanished on
	// a small terminal.
	hint := " " + m.theme.Subtle("any key closes this")
	limit := f.bodyHeight() - 2 // a blank row and the hint
	if limit < 1 {
		limit = 1
	}
	if len(out) > limit {
		// Reserve the LAST body row for the "cut" notice, so adding it cannot
		// push the closing hint out of the frame (which is how the hint
		// disappeared on a short terminal).
		out = out[:limit-1]
		out = append(out, " "+m.theme.Subtle("… (terminal too short for every binding)"))
	}
	for len(out) < limit {
		out = append(out, "")
	}
	return append(out, "", hint)
}

// tabName is the active tab's label, used in the help overlay's title so the
// reader knows which context's bindings they are looking at.
func (m *tuiModel) tabName() string {
	i := m.activeTab()
	if i >= 0 && i < len(tabLabels) {
		return tabLabels[i]
	}
	return "keys"
}

// bindingKeyW is the width every key column is padded to, so the descriptions
// line up down a group regardless of how long each key string is ("?" vs
// "pgup/pgdn").
const bindingKeyW = 10

// bindingWidth is the display width of a binding as bindingCell renders it
// without colour. It MUST agree with bindingCell: the column width is the
// maximum of this, and a cell that renders wider than its measured width gets
// clipped to a couple of characters by the caller's fit. That is exactly what
// happened when the key was padded inside the cell and not counted here.
func bindingWidth(b key.Binding) int {
	h := b.Help()
	if h.Key == "" {
		return 0
	}
	keyW := maxInt(displayWidth(h.Key), bindingKeyW)
	return keyW + 1 + displayWidth(h.Desc)
}

// bindingCell renders one binding as `key  description`, left-aligned and
// width-correct (the key is styled, the description muted).
func bindingCell(b key.Binding, th theme) string {
	h := b.Help()
	if h.Key == "" {
		return ""
	}
	return th.Marker(fit(h.Key, bindingKeyW)) + " " + th.Subtle(h.Desc)
}

// bodyActionMenu draws the leader menu: the focused object and the actions its
// descriptor declares for it, each with the key that picks it. It is drawn
// from the descriptor rather than a per-type table, so a new object type gets
// a correct menu with no new binding (ADR 0038 decisions 2 and 7).
func (m *tuiModel) bodyActionMenu(f frame) []string {
	id, _ := m.focused()
	out := []string{
		"",
		" " + m.theme.Title("actions") + m.theme.Subtle(" · "+sanitizeLine(id)),
		"",
	}
	for _, a := range m.actionMenu {
		line := "   " + m.theme.Marker(menuLetter(a.Name)) + "  " + sanitizeLine(actionName(a))
		if a.Confirm {
			// The marker says this action asks before it acts, and it does:
			// dispatchDeclared holds it in the confirmation overlay (NAVI-591,
			// ADR 0038 decision 8).
			line += m.theme.Confirm("  !")
		}
		out = append(out, line)
	}
	out = append(out, "", " "+m.theme.Subtle("esc to close"))
	return out
}

// minSidebarWidth is the narrowest the queue sidebar may be before it is
// dropped. Below it the columns are too squeezed to read, and the queue is
// reachable as its own page, so nothing is lost.
const minSidebarWidth = 28

// statusW is the width of a compact row's status column. It fits the longest
// rendered lifecycle word (`cancelled`, `awaiting` for awaiting_input) so the
// column never reflows as states change.
const statusW = 9

// queuePane renders the queue as a sidebar: a titled list of the thoughts in
// the queue, marking the one home is tracking. It is deliberately compact —
// the full table with filters and sorting is its own page (NAVI-592) — so it
// shows the shape of the queue, not every field.
func (m *tuiModel) queuePane(w, rows int) []string {
	out := make([]string, 0, rows)
	if len(m.list.Rows) == 0 {
		return append(out, "", " "+m.theme.Subtle("queue empty"))
	}
	// A header row, so the column is legible as a list rather than a run of
	// ids. It names the count, which is the fact a sidebar is for.
	title := "queue · " + itoa(len(m.list.Rows))
	out = append(out, " "+m.theme.Title(title))
	if rows > 2 {
		out = append(out, m.theme.Subtle(" "+strings.Repeat("─", maxInt(1, w-1))))
	}
	// The rows themselves: a marker gutter, the prompt (what a reader
	// recognises), and the status. The id is deliberately absent — a sidebar
	// this narrow cannot show an id AND a prompt, and the prompt is what a
	// reader scans for.
	for i, row := range m.list.Rows {
		if len(out) >= rows {
			break
		}
		mark := " "
		if row.ID == m.homeID {
			mark = m.theme.Marker("▸")
		} else if i == m.sel && m.mode == ModeList {
			mark = m.theme.Marker("·")
		}
		prompt := cellValue(row, "prompt")
		if prompt == "" {
			prompt = row.ID
		}
		status := m.statusOf(row.ID)
		// The status is right-aligned in a fixed column so the states line up
		// and the eye can scan them, which is the whole reason the column
		// exists; the prompt takes what is left.
		room := w - 2 - statusW - 1
		if room < 4 {
			room = 4
		}
		// Status takes the RAW value and pads it itself (that is its contract:
		// it colours the value and lays the cell out, so the escape codes
		// never count toward the width). Pre-fitting here padded twice and
		// made the coloured and uncoloured renders differ in width.
		line := mark + " " + fit(prompt, room) + " " +
			m.theme.Status(status, statusCellLabel(status), statusW, alignRight)
		out = append(out, truncate(line, w, "…"))
	}
	return out
}

// bodyHomeEmpty is home with nothing running: the state the ADR calls the
// "new-thought page", in the shape of an editor's landing state. It offers
// enqueue inline rather than dead-ending, and it names the queue as the way to
// reach what has already run.
func (m *tuiModel) bodyHomeEmpty(f frame) []string {
	out := []string{
		"",
		" " + m.theme.Title("nothing is running"),
		"",
		" " + m.theme.Subtle("type a prompt below and press enter to enqueue a thought"),
	}
	if m.stage > 0 {
		// Mid-staging: say which field the input is asking for, so the
		// multi-step flow is legible rather than a sequence of bare prompts.
		out = append(out, "", " "+m.theme.Subtle(m.stageHint()))
	}
	// A short recap of the queue, so the empty state is informative rather
	// than blank: what ran, and how much of it there is. It is deliberately
	// not a table — the queue is its own page (NAVI-592) and home must not
	// grow a second, worse one.
	if n := len(m.list.Rows); n > 0 {
		// The hint names the real gesture: `esc` blurs the input (the reader is
		// typing here), and a second `esc` leaves for the queue. Saying "esc for
		// the queue" would advertise a key that does something else first.
		out = append(out, "",
			" "+m.theme.Subtle(itoa(n)+" thought"+plural(n)+" in the queue")+
				m.theme.Subtle(" — esc twice for the queue"))
	}
	return out
}

// enqueuePrompt labels the contextual input line for home's empty state, per
// stage, so the persistent field says what submitting will do.
func (m *tuiModel) enqueuePrompt() string {
	switch m.stage {
	case 1:
		return "priority ›"
	case 2:
		return "defer ›"
	}
	if m.enqNavi != "" {
		return "new on " + m.enqNavi + " ›"
	}
	return "new ›"
}

// stageHint describes the current enqueue stage for the empty state.
func (m *tuiModel) stageHint() string {
	switch m.stage {
	case 1:
		return "priority 1-10 (enter for the default 4)"
	case 2:
		return "defer minutes (enter for now)"
	}
	return "prompt"
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// helpText is the STATUS region's right-hand text.
//
// It does NOT render the key list any more (NAVI-661). A long footer clipped
// and concatenated on a narrow screen, and it grew every time a binding was
// added — the list is now in the `?` overlay, which has the room to show it
// left-justified in columns. The footer advertises only how to reach it.
//
// The action menu is the exception: while it is open its letters ARE the
// interaction, so they stay on the line. They are not in the keymap — they are
// the focused object's DECLARED actions, unknown until the menu is built — so
// the menu advertises itself instead.
func (m *tuiModel) helpText(f frame) string {
	if m.menuOpen {
		line := "actions:"
		for _, a := range m.actionMenu {
			line += " " + m.theme.Marker(menuLetter(a.Name)) + " " + m.theme.Subtle(actionName(a))
		}
		return m.theme.Subtle(truncate(line, maxInt(1, f.width/2), "…"))
	}
	return m.theme.Subtle(m.keys.Help.Help().Key + " to view keybinds")
}

// actionName is a declared action's label for the menu, falling back to the
// verb so an unlabelled action is still named.
func actionName(a view.Action) string {
	if a.Label != "" {
		return a.Label
	}
	return a.Name
}

// itoa is strconv.Itoa without the import at every call site in the
// renderer.
func itoa(n int) string { return strconv.Itoa(n) }

// bodyList draws the selected type's page from the descriptor-resolved
// columns, decorating each row with the live overlay (status, a derived
// blocked flag, a checkpoint marker, a running output column).
func (m *tuiModel) bodyList(f frame) []string {
	if _, ok := m.currentType(); !ok {
		return []string{" " + m.theme.Subtle("(waiting for the navi's object types…)")}
	}
	var out []string
	// The filter bar is the page's first line while it owns the keyboard
	// (NAVI-592): the reader sees the query they are typing, and the empty
	// state below says "no match" rather than "none exist" when a filter is
	// what emptied the page.
	if m.commanding {
		out = append(out, " "+m.theme.Title(":")+" "+m.commandInput+m.theme.Subtle("_"))
		out = append(out, " "+m.theme.Subtle("field=value · field in (a, b) — enter apply · esc cancel"))
	}
	if m.filtering {
		out = append(out, " "+m.theme.Title("/")+" "+m.filterInput+m.theme.Subtle("_"))
		out = append(out, " "+m.theme.Subtle("status: model: priority: navi: text: — enter apply · esc cancel"))
	}
	if len(m.list.Rows) == 0 {
		if m.filter.active() {
			return append(out, " "+m.theme.Subtle("(no match for "+m.filter.describe()+")"))
		}
		return append(out, " "+m.theme.Subtle("(no "+strings.ToLower(m.typeLabel(m.typeIdx))+" yet)"))
	}

	// The rows are a grid: a marker gutter, the declared columns separated by
	// a rule, and a trailing flags gutter. The grid draws the
	// header, the rule beneath it, and the rows from ONE column model, so the
	// header and the body cannot drift apart.
	g := m.buildGrid(f)
	out = append(out, g.header(m.theme)...)
	out = append(out, g.rule(m.theme))

	// The body is clipped at the frame's height, so the table shows a WINDOW
	// of rows and the window follows the selection. Each row is one line plus
	// a dotted separator above it (none above the window's first row), so k
	// rows need 2k-1 lines.
	total := len(m.list.Rows)
	rowsFor := func(lines int) int {
		if lines < 1 {
			return 0
		}
		return (lines + 1) / 2
	}
	avail := f.bodyHeight() - len(out)
	visible := rowsFor(avail)
	// Windowed: reserve the last body line for the position hint so the
	// reader can tell the page is cut and which slice they are looking at.
	windowed := visible < total
	if windowed {
		visible = rowsFor(avail - 1)
	}
	if visible < 1 {
		visible = 1
	}
	top := m.listTop
	if m.sel < top {
		top = m.sel
	}
	if m.sel >= top+visible {
		top = m.sel - visible + 1
	}
	if max := total - visible; top > max {
		top = max
	}
	if top < 0 {
		top = 0
	}
	m.listTop = top
	end := top + visible
	if end > total {
		end = total
	}
	for i := top; i < end; i++ {
		// A light dotted rule between rows, and none after the last. It says
		// "next record in the same table" where a full rule would read as a
		// new section, and it is a character rather than a colour, so it
		// survives NO_COLOR. Without it, consecutive rows are three lines of
		// text with nothing marking where one ends.
		if i > top {
			out = append(out, g.separator(m.theme))
		}
		out = append(out, g.row(m.theme, m, i, m.list.Rows[i])...)
	}
	if windowed {
		out = append(out, " "+m.theme.Subtle("rows "+itoa(top+1)+"–"+itoa(end)+" of "+itoa(total)))
	}
	return out
}

// grid is the resolved column model for the list: the columns, their widths,
// and their alignment. It is built once per frame and used for the header,
// the rule, and every row, so all three agree by construction.
type grid struct {
	cols    []laidOutColumn
	widths  []int
	markW   int
	gutterW int
}

// outputField is the queue table's trailing live-output column. It is not a
// declared descriptor field: the thought's current activity is model state the
// event stream updates faster than a surface re-read, so the TUI appends this
// column to the resolved list (NAVI-702). The field name cannot collide with a
// declared field — no navi declares `output` on the thought type today, and a
// collision would simply shadow the cell below.
const outputField = "output"

// outputColumn is the synthetic last column the queue table renders the
// running thought's live output in.
func outputColumn() view.Column {
	return view.Column{Field: outputField, Label: "Output", Kind: object.KindText}
}

// withOutputColumn appends the live-output column to the descriptor-resolved
// columns when the page has any activity to show (NAVI-702). A quiet page gets
// no column, so the table looks exactly as the descriptor describes it.
func (m *tuiModel) withOutputColumn(cols []view.Column) []view.Column {
	if len(cols) == 0 || !m.pageHasActivity() {
		return cols
	}
	for _, c := range cols {
		if c.Field == outputField {
			return cols
		}
	}
	out := make([]view.Column, 0, len(cols)+1)
	out = append(out, cols...)
	return append(out, outputColumn())
}

// outputCell is the value of the queue's live-output column for one row: the
// running thought's activity preview, empty for every other row. Single-line
// by construction — the preview is sanitized when it lands (NAVI-704).
func (m *tuiModel) outputCell(id string) string {
	b, _ := m.badgeOf(id)
	return b.activity
}

// buildGrid resolves the descriptor's columns against the frame.
func (m *tuiModel) buildGrid(f frame) grid {
	// The marker column is two cells: the selection glyph and a space.
	g := grid{markW: 2}
	g.cols = m.columnLayout(f.innerWidth())
	for _, c := range g.cols {
		g.widths = append(g.widths, c.width)
	}
	// The trailing gutter holds only the flags (checkpoint / verification). The
	// running thought's output is a table column now, not a gutter (NAVI-702).
	g.gutterW = flagsReserve
	return g
}

// colSep is the column separator. A single rule character with a space each
// side reads as a table without stealing much width.
const colSep = "│"

// header renders the column labels, aligned to match their column's kind and
// separated by the same rule as the rows.
func (g grid) header(th theme) []string {
	line := strings.Repeat(" ", g.markW)
	for i, c := range g.cols {
		if i > 0 {
			line += th.Subtle(" " + colSep + " ")
		}
		line += th.Subtle(alignCell(sanitizeLine(c.column.Label), c.width, c.align))
	}
	return []string{line}
}

// rule is the line under the header: a rule character spanning each column,
// joined at the column separators. It is what makes the rows read as a grid
// rather than as floating text.
func (g grid) rule(th theme) string {
	return th.Subtle(g.spine("─", "─", "┼"))
}

// spine builds a horizontal line across the grid: the marker column, each
// column's width, and the trailing gutter, joined at the column separators.
// The rule, the dotted separator, and the header all derive their shape from
// this one function, so they cannot disagree about where a column ends.
func (g grid) spine(fill, join, cross string) string {
	var b strings.Builder
	b.WriteString(strings.Repeat(fill, g.markW))
	for i, w := range g.widths {
		if i > 0 {
			b.WriteString(fill + cross + fill)
		}
		b.WriteString(strings.Repeat(fill, w))
	}
	b.WriteString(strings.Repeat(fill, g.gutterW))
	return b.String()
}

// separator is the light rule drawn between rows: a dotted line through each
// column, joined at the separators. It is deliberately lighter than the
// header rule so the header still reads as the table's edge.
func (g grid) separator(th theme) string {
	return th.Subtle(g.spine("·", "·", "┼"))
}

// row renders one data row: the marker gutter, each cell aligned by its
// column's kind (the live-output column included), and the flags.
func (g grid) row(th theme, m *tuiModel, i int, row view.Row) []string {
	b, _ := m.badgeOf(row.ID)

	mark := " "
	if i == m.sel {
		mark = th.Marker("▸")
	}
	line := mark + " "
	for ci, c := range g.cols {
		if ci > 0 {
			line += th.Subtle(" " + colSep + " ")
		}
		value := cellValue(row, c.column.Field)
		display := value
		if c.column.Field == "status" {
			value = m.statusOf(row.ID)
			display = statusCellLabel(value)
			if b.blocked {
				value = "blocked"
				display = value
			}
		}
		raw := sanitizeLine(display)
		if c.column.Field == "id" {
			raw = truncateLeft(raw, c.width, "…")
		}
		// The live-output column reads from the event overlay, not the
		// declared fields: it is the running thought's preview, blank on
		// every other row.
		if c.column.Field == outputField {
			raw = truncate(sanitizeLine(m.outputCell(row.ID)), c.width, "…")
		}
		// The navi column reads the transport's answer (which navi this row
		// came from), not a declared field — a thought does not carry it.
		if c.column.Field == naviField {
			raw = truncate(sanitizeLine(m.naviCell(row.ID)), c.width, "…")
		}
		cell := alignCell(raw, c.width, c.align)
		// Status is an enum: colour it so the eye finds a row's state without
		// reading every word. The text is identical either way.
		if c.column.Kind == object.KindEnum {
			cell = th.Status(sanitizeLine(value), cell, c.width, c.align)
		}
		line += cell
	}

	// The flags gutter: a checkpoint marker and a verification flag, always
	// reserved so a flag can never be squeezed off the edge.
	flags := "  "
	if b.checkpoint {
		flags = " C"
	}
	if v, _ := m.items[row.ID].Fields["verification"].(bool); v {
		flags += "V"
	} else {
		flags += " "
	}
	line += " " + th.Subtle(flags)

	return []string{line}
}

// alignCell pads a value to the column width according to its alignment.
//
// Truncation is from the LEFT for an identity column: a generated id puts its
// distinguishing characters at the end (`cli-1794295713624121722`), so cutting
// the tail would render every row as the same constant prefix and leave the
// reader unable to tell two records apart — which is what made a list of three
// different thoughts look like three copies of one row.
// alignCell lays a cell value out to exactly width display columns, aligned by
// the column's kind. It is lipgloss's own Align/Width/MaxWidth rather than
// hand-written space arithmetic: the style truncates by display width and pads
// to the same width, so a wide rune cannot shift the columns after it
// (NAVI-588) and the escape codes a styled cell carries never count toward the
// width.
func alignCell(s string, width int, a align) string {
	if width <= 0 {
		return ""
	}
	// Truncate before aligning, for the same reason fit does: Width WRAPS
	// overflow rather than clipping it, and a table cell that wrapped would
	// break the row.
	s = truncate(s, width, "…")
	return lipgloss.NewStyle().
		Width(width).
		Align(a.position()).
		Render(s)
}

// align is how a column's values sit within their width. Alignment follows
// the value's kind, because that is what makes a table scannable: numbers and
// dates line up on the right, short enums sit centred, text reads left.
type align int

const (
	alignLeft align = iota
	alignRight
	alignCenter
)

// position maps the column vocabulary onto lipgloss's, so the alignment a
// descriptor's field kind implies is expressed in the library's terms.
func (a align) position() lipgloss.Position {
	switch a {
	case alignRight:
		return lipgloss.Right
	case alignCenter:
		return lipgloss.Center
	}
	return lipgloss.Left
}

// alignFor picks the alignment for a field kind.
func alignFor(k object.Kind) align {
	switch k {
	case object.KindInt, object.KindFloat, object.KindTime:
		return alignRight
	case object.KindEnum, object.KindBool:
		return alignCenter
	}
	return alignLeft
}

// laidOutColumn is a declared column paired with the width it was given.
type laidOutColumn struct {
	column view.Column
	width  int
	align  align
}

// columnLayout sizes the descriptor's columns to the frame. It reserves room
// for the leading marker and the trailing flags, then distributes what is
// left. A text column absorbs the slack so a prompt has room to be read;
// everything else keeps a floor so a header stays legible.
func (m *tuiModel) columnLayout(frameWidth int) []laidOutColumn {
	const (
		// leading is the marker column: the selection glyph and the space
		// after it. The frame's own gutter is NOT included here — the layout
		// is given the inner width, which is already net of the rails.
		leading = 2
		gap     = 1
	)
	cols := m.list.Columns
	if len(cols) == 0 {
		return nil
	}

	// A column every row leaves empty is dropped before any sizing. Reserving
	// width for a column that renders nothing steals it from the columns that
	// do have something to say — the fixture's empty `model` was pushing the
	// `updated` date off the edge at 80 columns, and shrinking to `…` at 60.
	// A column that is empty for THIS page is not shown; the descriptor still
	// declares it, so a page that fills it shows it.
	cols = m.dropEmptyColumns(cols)
	if len(cols) == 0 {
		return nil
	}

	// The running thought's live output is the table's LAST column now
	// (NAVI-702), appended after the empty-column prune: its cells come from
	// the live overlay, not from the page, so the prune cannot judge it.
	cols = m.withOutputColumn(cols)
	if len(cols) == 0 {
		return nil
	}

	// The cross-navi table's navi column is prepended (NAVI-750; UX doc §4):
	// like the output column its cells come from the transport, not the page,
	// so the prune cannot judge it either. It leads the row so a reader sees
	// which navi a row came from first.
	cols = m.withNaviColumn(cols)

	// The flags gutter (checkpoint / verification markers) is part of every
	// row, so its room is reserved before the columns are sized — otherwise
	// the markers are the first thing squeezed off the edge, and a flag that
	// silently disappears is exactly the "advertised but does not work"
	// defect this revamp exists to remove.
	flags := flagsReserve

	// Each column after the first costs a separator: " " + rule + " ".
	seps := 0
	if len(cols) > 1 {
		seps = (len(cols) - 1) * 3
	}

	// avail is exactly the space the columns may occupy: the inner width less
	// the marker column, the inter-column separators, and the trailing gutter
	// (flags). Deriving it this way — rather than subtracting loose constants
	// — is what makes the row fill its width and the rule reach the rail.
	avail := frameWidth - leading - flags - seps
	if avail < 1 {
		avail = 1
	}

	// On a narrow terminal, drop low-value columns rather than squeeze every
	// one to illegibility: an id truncated to `t-pen…` and a status truncated
	// to `runni…` tell the reader less than three whole columns would. The
	// identity column and the text column are never dropped; the rest go from
	// the end until the survivors fit at their floors. The live-output column
	// is the page's one live signal, so it is kept like the identity column:
	// when it is the last column the prune drops the column before it rather
	// than the output itself.
	keep := make([]view.Column, len(cols))
	copy(keep, cols)
	// floor is the fewest columns the prune may leave: identity + text, plus
	// the output column when it is present — but never more than what is
	// actually there (a one-column descriptor + Output leaves two columns and
	// must not loop forever looking for a third).
	// The floor is the columns that may NEVER be pruned: identity + text,
	// plus the navi column when the cross-navi table prepended it, plus the
	// output column when it is present — but never more than what is actually
	// there.
	floor := 2
	for _, c := range keep {
		if c.Field == naviField {
			floor++
		}
	}
	if len(keep) > 0 && keep[len(keep)-1].Field == outputField {
		floor++
	}
	if floor > len(keep) {
		floor = len(keep)
	}
	for len(keep) > floor {
		if columnsMinTotal(keep, gap) <= avail {
			break
		}
		// Drop the last column that is NOT the live output: the output stays
		// the last column of the survivors. A table that is nothing but the
		// output column has nothing to drop.
		drop := len(keep) - 1
		if keep[drop].Field == outputField {
			drop--
		}
		if drop < 0 {
			break
		}
		keep = append(keep[:drop], keep[drop+1:]...)
	}
	cols = keep

	// Start every column at its natural width, capped. The inter-column
	// separators are accounted for separately (seps), so they are NOT added
	// here — adding both double-counted them and left the row short.
	out := make([]laidOutColumn, len(cols))
	total := 0
	textIdx := -1
	for i, c := range cols {
		w := naturalColumnWidth(c)
		if c.Field == naviField {
			// The navi column sizes to the navi's name (and its stale mark),
			// capped, rather than to the generic floor: a short name must not
			// steal the prompt's width, a long one stays readable.
			w = displayWidth(c.Label)
			if nw := displayWidth(m.naviCell("")); nw > w {
				w = nw
			}
			if w < minColumn {
				w = minColumn
			}
			if w > maxColumn {
				w = maxColumn
			}
		}
		out[i] = laidOutColumn{column: c, width: w, align: alignFor(c.Kind)}
		total += w
		// The live-output column is KindText but must NOT absorb the slack
		// the prompt column grows into: it is a fixed preview, not a
		// paragraph.
		if c.Kind == object.KindText && c.Field != outputField {
			textIdx = i
		}
	}

	// Too wide: shrink the text column first (it can spare width), then the
	// widest remaining column, never below a per-column floor.
	for total > avail {
		shrunk := false
		if textIdx >= 0 && out[textIdx].width > minTextColumn {
			out[textIdx].width--
			total--
			shrunk = true
		} else {
			// Shrink the widest column that is still above its own floor, so
			// width comes off the most generous column rather than off
			// whichever happens to be first — and so the identity column keeps
			// its wider floor while a date column gives up its slack.
			widest, widestW := -1, 0
			for i := range out {
				floor := columnFloor(out[i].column)
				if out[i].width <= floor {
					continue
				}
				if out[i].width > widestW {
					widest, widestW = i, out[i].width
				}
			}
			if widest >= 0 {
				out[widest].width--
				total--
				shrunk = true
			}
		}
		if !shrunk {
			break // every column is at its floor; the frame will clip
		}
	}

	// Room left over goes to the text column, so a wide terminal shows more
	// prompt rather than a stretched status column. When there is no text
	// column the last column takes it, so the row always fills its width —
	// an under-filled row leaves a dead gap before the right rail.
	grow := textIdx
	if grow < 0 {
		grow = len(out) - 1
	}
	if grow >= 0 {
		for total < avail {
			out[grow].width++
			total++
		}
	}
	return out
}

const (
	// minColumn is the narrowest a non-text column may be squeezed to.
	minColumn = 6
	// idColumnFloor is the narrowest an identity column may be squeezed to,
	// so an id stays recognisable rather than being cut to a prefix.
	idColumnFloor = 12
	// minTextColumn is the narrowest the text column may be squeezed to
	// before other columns start shrinking.
	minTextColumn = 12
	// maxColumn caps a column so one type cannot dominate a wide terminal.
	maxColumn = 40
)

const (
	// flagsReserve is the display columns held back for the row's marker
	// gutter (a checkpoint `C` and a verification `V`).
	flagsReserve = 4
)

// pageHasActivity reports whether any row on the current page has a running
// activity preview to draw. The column layout uses it to decide whether to
// append the live-output column, so a quiet page gets the width back.
func (m *tuiModel) pageHasActivity() bool {
	for _, row := range m.list.Rows {
		if b, _ := m.badgeOf(row.ID); b.activity != "" {
			return true
		}
	}
	return false
}

// columnsMinTotal is the total width a column set needs at its floors,
// including the inter-column gaps. The layout uses it to decide how many
// columns fit before it starts truncating them.
func columnsMinTotal(cols []view.Column, gap int) int {
	total := 0
	for _, c := range cols {
		total += columnFloor(c) + gap
	}
	if len(cols) > 0 {
		total -= gap
	}
	return total
}

// columnFloor is the narrowest a column may be rendered. The floor is the
// column's own label width where that is wider than the generic minimum,
// because a header truncated to `Priori…` tells the reader less than no column
// at all — a table whose headings are cut in half is worse than one with fewer
// headings. The identity column gets a wider floor still, since a row whose id
// is unreadable is not a row a reader can act on.
func columnFloor(c view.Column) int {
	floor := minColumn
	if w := displayWidth(c.Label); w > floor {
		floor = w
	}
	switch {
	case c.Kind == object.KindText:
		if minTextColumn > floor {
			floor = minTextColumn
		}
	case c.Kind == object.KindRef || c.Field == "id":
		if idColumnFloor > floor {
			floor = idColumnFloor
		}
	}
	return floor
}

// dropEmptyColumns removes columns whose value is empty in every row of the
// current page. The header label is not a reason to keep a column: a column
// whose every cell is blank is furniture.
func (m *tuiModel) dropEmptyColumns(cols []view.Column) []view.Column {
	if len(m.list.Rows) == 0 {
		return cols
	}
	out := make([]view.Column, 0, len(cols))
	for _, c := range cols {
		empty := true
		for _, row := range m.list.Rows {
			if strings.TrimSpace(cellValue(row, c.Field)) != "" {
				empty = false
				break
			}
		}
		// The identity column is never dropped, and neither is a column the
		// live overlay fills (status), because their emptiness here is an
		// artefact of what the page carried rather than of the type.
		if empty && c.Field != "id" && c.Field != "status" && c.Kind != object.KindText {
			continue
		}
		out = append(out, c)
	}
	return out
}

// naturalColumnWidth is a column's preferred width: a text column wants
// room, others size to their label with a floor.
func naturalColumnWidth(c view.Column) int {
	if c.Kind == object.KindText {
		return 30
	}
	w := displayWidth(c.Label)
	if w < 10 {
		w = 10
	}
	if w > maxColumn {
		w = maxColumn
	}
	return w
}

// cellValue reads one resolved cell from a toolkit row.
func cellValue(row view.Row, field string) string {
	for _, c := range row.Cells {
		if c.Field == field {
			return c.Value
		}
	}
	return ""
}

// bodyDetail draws one object's descriptor-resolved sections and the actions
// its type grants.
func (m *tuiModel) bodyDetail(f frame) []string {
	if m.detail == nil {
		return nil
	}
	d := m.detail
	label := d.Type.Label
	if label == "" {
		label = d.Type.Name
	}
	out := []string{" " + m.theme.Title(sanitizeLine(label)) + " · " + sanitizeLine(d.Title)}
	// The field-label column is sized to the frame so a long label cannot
	// push the value off the edge.
	labelW := 18
	if f.innerWidth() < 60 {
		labelW = 12
	}
	if labelW > f.innerWidth()/2 {
		labelW = f.width / 2
	}
	for _, s := range d.Sections {
		out = append(out, " "+m.theme.Subtle(sanitizeLine(s.Label)))
		for _, field := range s.Fields {
			line := "   " + fit(sanitizeLine(field.Label), labelW) + " " +
				truncate(sanitizeLine(field.Value), f.innerWidth()-4-labelW-1, "…")
			out = append(out, line)
		}
	}
	if len(d.Actions) > 0 {
		line := " actions:"
		for _, a := range d.Actions {
			name := sanitizeLine(a.Name)
			if a.Confirm {
				line += " " + m.theme.Confirm(name+"!")
			} else {
				line += " " + name
			}
		}
		out = append(out, line)
	}
	return out
}

// bodyInput draws the enqueue / attach input stage.
func (m *tuiModel) bodyInput(f frame) []string {
	// The staged flow is a HORIZONTAL breadcrumb at the BOTTOM of the screen,
	// under the field it describes: prompt → priority → defer, with the current
	// step marked and completed values shown. A vertical list at the top made
	// the reader look away from where they were typing, and a form's progress
	// belongs next to its input, not above it.
	steps := []string{"prompt", "priority", "defer"}
	crumb := " "
	for i, name := range steps {
		if i > 0 {
			crumb += m.theme.Subtle("  ›  ")
		}
		switch {
		case i == m.stage:
			crumb += m.theme.Marker("▸ ") + m.theme.Title(name)
		case i < m.stage:
			val := ""
			switch i {
			case 0:
				if m.enqPrompt != "" {
					val = " (" + truncate(m.enqPrompt, 24, "…") + ")"
				}
			case 1:
				val = " (" + itoa(m.enqPrio) + ")"
			case 2:
				val = " (" + itoa(m.enqMin) + " min)"
			}
			crumb += m.theme.Good("✓ ") + m.theme.Subtle(name+val)
		default:
			crumb += m.theme.Subtle(name)
		}
	}

	// The field sits low on the screen — just above the breadcrumb — so the
	// reader's eye lands near the bottom edge where they are typing rather than
	// on an empty region above it.
	label := "prompt"
	switch {
	case m.inputID != "":
		label = "attach to " + sanitizeLine(m.inputID)
	case m.enqueue:
		// The staged enqueue flow names the stage (and the navi it is on,
		// NAVI-750): `new on bastilli ›`, `priority ›`, `defer ›`.
		label = m.enqueuePrompt()
	}
	if !strings.HasSuffix(label, "›") {
		label += " ›"
	}

	innerW := f.innerWidth() - 2
	if innerW < 1 {
		innerW = 1
	}
	text := sanitizeLine(m.input.String())
	segs := wrapRunes(text, innerW)
	field := make([]string, 0, len(segs))
	for i, seg := range segs {
		if i == len(segs)-1 {
			seg += m.theme.Marker("█")
		}
		field = append(field, "  "+seg)
	}
	if len(field) == 0 {
		field = append(field, "  "+m.theme.Marker("█"))
	}

	// Blank rows push the block to the bottom of the region.
	block := make([]string, 0, len(field)+4)
	block = append(block, " "+m.theme.Subtle(label))
	block = append(block, field...)
	block = append(block, " "+m.theme.border(strings.Repeat("─", f.innerWidth())))
	block = append(block, crumb)

	if pad := f.bodyHeight() - len(block); pad > 0 {
		lead := make([]string, pad)
		return append(lead, block...)
	}
	return block
}

// bodyLive draws the conversation through the shared chat component: the
// component renders the turn blocks and owns the scroll position, and this
// only supplies the header and the viewport size.
func (m *tuiModel) bodyLive(f frame) []string {
	// No header line here: the panel's top edge already names the conversation
	// (`chat · <id>`), and repeating it inside the panel was the same defect
	// the list had. The state that header carried — whether the view is
	// following the tail, and whether the scrollback has been trimmed — is in
	// the panel title's status suffix instead (see chatStatus).
	//
	// The viewport gets the body's share, so the conversation fills whatever
	// the terminal gives it rather than losing a row to a title it already
	// has.
	//
	// An opened thought is the same conversation component PLUS the object's
	// declared detail fields in a side pane (ADR 0038 decision 5, NAVI-591).
	return m.conversationBody(f, m.liveID)
}

// chatStatus is the state suffix the panel title shows while a conversation is
// open. It leads with the THOUGHT'S LIFECYCLE STATUS — running, paused,
// complete, failed — because that is the thing the reader is watching and the
// screen otherwise never says it: the title names the thought and the
// conversation shows its content, but nothing said whether it was still
// working. The colour follows the same mapping a table cell uses
// (theme.statusStyle), so a status means one thing across the TUI.
//
// After the status comes the view's own state: whether the viewport follows the
// tail, and whether the scrollback window has dropped turns.
func (m *tuiModel) chatStatus() string {
	if m.mode != ModeLive {
		return ""
	}
	id := m.conversationID()
	if id == "" {
		return "idle"
	}
	status := m.conversationStatus(id)
	if m.chat.followSuspended() {
		// The indicator is the promise that the view will not yank the reader
		// to the bottom while they are reading history — and that it will
		// resume once they return.
		status += " · following paused (ctrl+f)"
	} else {
		status += " · following"
	}
	if n := m.chat.trimNotice(); n != "" {
		status += " " + n
	}
	return status
}

// conversationInputPrompt labels the editor on a conversation screen. An
// awaiting conversation's box is a REPLY that wakes the thought through Respond
// (ADR 0050 decision 12), not a steer into running work, so the label says so;
// the other live states keep the steer label.
func (m *tuiModel) conversationInputPrompt() string {
	if id := m.conversationID(); id != "" && m.statusOf(id) == string(thought.ThoughtAwaitingInput) {
		return "reply ›"
	}
	return "steer ›"
}

// conversationID is the thought the open conversation is showing: the tracked
// one on home, the opened one in live. Empty when neither.
func (m *tuiModel) conversationID() string {
	if m.mode == ModeLive {
		return m.liveID
	}
	return ""
}

// conversationStatus names the lifecycle state of the thought a conversation
// is showing. It reads the live overlay first and the declared field second
// (statusOf), so it is correct for a running thought the stream is updating and
// for a transcript read after the fact.
func (m *tuiModel) conversationStatus(id string) string {
	switch m.statusOf(id) {
	case "running":
		// "live" is load-bearing: a running thought's conversation is being
		// appended to, while an opened completed one is a transcript read.
		return "live"
	case "pending":
		return "queued"
	case "paused":
		return "paused"
	case "awaiting_input":
		// Its own state, distinct from paused: the conversation is dormant and
		// waiting for the operator's reply (ADR 0050 decision 12).
		return "awaiting input"
	case "complete":
		return "complete"
	case "failed":
		return "failed"
	case "cancelled":
		return "cancelled"
	case "":
		return "unknown"
	}
	return m.statusOf(id)
}

// conversationStatusStyle is the style the panel title's status suffix is drawn
// in, chosen from the thought's lifecycle so the state is legible at a glance.
// Nil on a screen with no conversation, which renders the suffix plain.
func (m *tuiModel) conversationStatusStyle() func(string) string {
	if m.mode != ModeLive {
		return nil
	}
	id := m.conversationID()
	if id == "" {
		return m.theme.Subtle
	}
	st := m.theme.statusStyle(m.statusOf(id))
	return func(s string) string { return m.theme.apply(st, s) }
}

// ── run entry ───────────────────────────────────────────────────────────

// Run drives the TUI over tr until the user quits; the tea program
// keeps its own signal handler DISABLED — the navi runtime's signal
// ctx owns SIGINT (park-with-checkpoint semantics).
func Run(tr Transport) error {
	model := NewModel(tr)
	p := tea.NewProgram(model,
		tea.WithAltScreen(),
		tea.WithoutSignalHandler(),
	)
	if _, err := p.Run(); err != nil {
		return err
	}
	return nil
}
