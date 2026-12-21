package navi

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// Names of the navi's built-in object types (ADR 0017).
const (
	// TypeThought is the thought/transcript aggregate.
	TypeThought = "thought"
	// TypeEntry is one transcript entry, reached through the thought type's
	// `transcript` detail collection.
	TypeEntry = "entry"
	// TypeMemory is the memory aggregate.
	TypeMemory = "memory"
	// TypeTrustEvent is the trust ledger: the trust decisions the navi made
	// (ADR 0027). It is read-only and separate from the navi's own state.
	TypeTrustEvent = "trust_event"
	// TypePeer is the declared peer roster (NAVI-629, ADR 0031 decision 7;
	// ADR 0042 decisions 2-3). It is read-only, and it exists only when the
	// navi declares peers — a peerless navi has no roster to show.
	TypePeer = "peer"
	// TypeNaviConfig is the navi's effective configuration as a read-only
	// object (NAVI-705): the values this running navi actually serves with,
	// so a portal (the TUI's settings page) can show them through the same
	// object surface every other screen reads, with no private data path.
	TypeNaviConfig = "navi_config"
)

// DetailTranscript is the thought type's transcript detail collection.
const DetailTranscript = "transcript"

// Page bounds for the built-in providers.
const (
	defaultPage = 100
	maxPage     = 500
)

// builtinTypes returns the registrations for the navi's own aggregates. They
// are exposed by default — the navi owns them, so a portal renders them
// without the author declaring anything — and read through the navi's own
// views, RAM-first (ADR 0017 decisions 3 and 9).
func (n *Navi) builtinTypes() []TypeRegistration {
	thoughts := &thoughtProvider{n: n}
	regs := []TypeRegistration{
		{Type: thoughtType(), Provider: thoughts, Act: thoughts.act},
		{Type: entryType(), Provider: entryProvider{}},
		{Type: memoryType(n), Provider: &memoryProvider{n: n}},
		{Type: trustEventType(), Provider: trustEventProvider{n: n}},
		{Type: naviConfigType(), Provider: naviConfigProvider{n: n}},
	}
	// The peer roster is exposed only when peers are declared: a navi with no
	// peers has no roster, and adding an always-empty `peer` type would put a
	// peer network on a peerless navi's surface (ADR 0031 decision 3,
	// fail-closed).
	if n.peerList.Len() > 0 {
		regs = append(regs, TypeRegistration{Type: peerType(), Provider: peerProvider{n: n}})
	}
	return regs
}

// ── thought ─────────────────────────────────────────────────────────────

func thoughtType() object.Type {
	return object.Type{
		Name:  TypeThought,
		Label: "Thought",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, Section: "identity"},
			{Name: "prompt", Label: "Prompt", Kind: object.KindText, Section: "core"},
			{Name: "context", Label: "Context", Kind: object.KindText, Section: "core"},
			{Name: "status", Label: "Status", Kind: object.KindEnum, Section: "state",
				Enum: []string{"pending", "running", "paused", "awaiting_input", "complete", "failed", "cancelled"}},
			{Name: "priority", Label: "Priority", Kind: object.KindInt, Section: "state"},
			{Name: "result", Label: "Result", Kind: object.KindText, Section: "state"},
			{Name: "provider", Label: "Provider", Kind: object.KindString, Section: "run"},
			{Name: "model", Label: "Model", Kind: object.KindString, Section: "run"},
			{Name: "mode", Label: "Mode", Kind: object.KindString, Section: "run"},
			{Name: "foreground", Label: "Foreground", Kind: object.KindBool, Section: "run"},
			{Name: "skills", Label: "Skills", Kind: object.KindList, ItemKind: object.KindString, Section: "run"},
			{Name: "depends_on", Label: "Depends on", Kind: object.KindList, ItemKind: object.KindRef,
				RefType: TypeThought, Section: "relations"},
			// Attribution (ADR 0022 decision 2, ADR 0027): who caused this
			// thought and the chain that scheduled it. Read-only and NOT
			// sensitive — the interaction record is what a portal reads, not
			// working state.
			{Name: "origin", Label: "Origin", Kind: object.KindString, Section: "attribution", ReadOnly: true},
			{Name: "lineage", Label: "Lineage", Kind: object.KindList, ItemKind: object.KindRef,
				RefType: TypeThought, Section: "attribution", ReadOnly: true},
			// Derived from the thought's metadata role (the map itself is
			// sensitive): a plan's verification is a different kind of work,
			// and a portal distinguishes it without reading working state.
			{Name: "verification", Label: "Verification", Kind: object.KindBool,
				Section: "run", ReadOnly: true},
			{Name: "defer_until", Label: "Defer until", Kind: object.KindTime, Section: "schedule"},
			{Name: "created_at", Label: "Created", Kind: object.KindTime, Section: "timestamps"},
			{Name: "updated_at", Label: "Updated", Kind: object.KindTime, Section: "timestamps"},
			// Not exposed by default: agent working state, a free-form map,
			// and host paths. The surface omits sensitive fields (ADR 0006/0008).
			{Name: "assembled", Label: "Assembled context", Kind: object.KindText, Section: "internal",
				Sensitive: true, ReadOnly: true},
			{Name: "checkpoint", Label: "Checkpoint", Kind: object.KindJSON, Section: "internal",
				Sensitive: true, ReadOnly: true},
			{Name: "metadata", Label: "Metadata", Kind: object.KindJSON, Section: "internal",
				Sensitive: true, ReadOnly: true},
			{Name: "log_path", Label: "Log path", Kind: object.KindString, Section: "internal",
				Sensitive: true, ReadOnly: true},
		},
		Relations: []object.Relation{
			{Name: "depends_on", Label: "Depends on", Target: TypeThought, Kind: object.RelationMany},
		},
		Details: []object.Detail{
			{Name: DetailTranscript, Label: "Transcript", Type: TypeEntry, Key: "thought_id"},
		},
		Actions: []object.Action{
			{Name: "steer", Label: "Steer", Args: rawSchema(`{
				"type": "object",
				"properties": {"message": {"type": "string", "description": "Message to deliver to the running thought"}},
				"required": ["message"]
			}`)},
			// respond is the awaiting-conversation delivery path (ADR 0050
			// decision 6): the message wakes the conversation instead of
			// enqueueing a new thought.
			{Name: "respond", Label: "Respond", Args: rawSchema(`{
				"type": "object",
				"properties": {"message": {"type": "string", "description": "Message to wake the awaiting conversation with"}},
				"required": ["message"]
			}`)},
			// stop is the portal's active-cancel gesture (ADR 0050 decision 10):
			// it aborts the running turn's inference and parks the thought
			// paused with its partial output persisted, never cancelled.
			{Name: "stop", Label: "Stop"},
			{Name: "pause", Label: "Pause"},
			{Name: "resume", Label: "Resume"},
			{Name: "cancel", Label: "Cancel", Confirm: true},
			// end is the explicit portal close of an awaiting conversation
			// (ADR 0050 decision 10): complete, never cancelled.
			{Name: "end", Label: "End conversation", Confirm: true},
			{Name: "bump", Label: "Bump priority", Args: rawSchema(`{
				"type": "object",
				"properties": {"priority": {"type": "integer", "minimum": 1, "maximum": 10}},
				"required": ["priority"]
			}`)},
			{Name: "retry", Label: "Retry"},
		},
		Views: []object.View{
			{Kind: object.ViewList, Label: "Thoughts", Columns: []string{"id", "prompt", "status", "priority", "model", "updated_at"}},
			{Kind: object.ViewDetail, Label: "Thought"},
			{Kind: object.ViewChat, Label: "Conversation", Detail: DetailTranscript},
		},
	}
}

// thoughtProvider serves thought objects from the queue: RAM is the source of
// truth (ADR 0011), so a navi with no datastore still serves them. The
// transcript detail falls through to the bound datastore, which is the only
// place history outlives the process.
type thoughtProvider struct{ n *Navi }

func (p *thoughtProvider) List(q object.Query) ([]object.Object, string, error) {
	if p.n.Thoughts == nil {
		return []object.Object{}, "", nil
	}
	all := p.n.Thoughts.GetThoughts()
	sort.SliceStable(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	// Filter BEFORE paging, so a page stays full and the cursor is an index
	// into the filtered list — a scope a provider ignored would be dropped
	// silently (ADR 0028).
	objs := make([]object.Object, 0, len(all))
	for _, t := range all {
		objs = append(objs, p.n.thoughtObject(t))
	}
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p *thoughtProvider) Get(id string) (object.Object, error) {
	if p.n.Thoughts == nil {
		return object.Object{}, object.ErrNotFound
	}
	t, err := p.n.Thoughts.GetThought(id)
	if err != nil {
		return object.Object{}, err
	}
	return p.n.thoughtObject(t), nil
}

func (p *thoughtProvider) Detail(id, detail string, q object.Query) ([]object.Object, string, error) {
	if detail != DetailTranscript {
		return nil, "", object.ErrUnknownDetail
	}
	view := p.n.transcripts
	if view == nil {
		return []object.Object{}, "", nil // no datastore: no persisted history
	}
	entries, err := view.LoadTranscript(id)
	if errors.Is(err, datastore.ErrTranscriptNotFound) {
		return []object.Object{}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	start, end := pageWindow(len(entries), q)
	out := make([]object.Object, 0, end-start)
	for _, e := range entries[start:end] {
		out = append(out, entryObject(e, id))
	}
	return out, nextCursor(end, len(entries)), nil
}

// effectiveOrigin is a thought's originator as the record shows it: the
// principal that caused it, or the navi's own service principal when nothing
// attributed it (ADR 0022 decision 3). Exposing the EFFECTIVE value is what
// makes a row-level scope on `origin` match system-originated work rather than
// hiding it from the navi that did it.
func (n *Navi) effectiveOrigin(t *thought.Thought) string {
	if !t.Origin.IsZero() {
		return t.Origin.String()
	}
	return n.serviceRef().String()
}

func (n *Navi) thoughtObject(t *thought.Thought) object.Object {
	return object.Object{
		Type:    TypeThought,
		ID:      t.ID,
		Version: t.UpdatedAt.UnixNano(),
		Fields: map[string]any{
			"id": t.ID, "prompt": t.Prompt, "context": t.Context, "result": t.Result,
			"status": string(t.Status), "priority": t.Priority,
			"provider": t.Provider, "model": t.Model, "mode": t.Mode,
			"foreground": t.Foreground, "skills": t.Skills, "depends_on": t.DependsOn,
			// Attribution: the principal that caused the thought and the chain
			// that scheduled it (ADR 0022 decision 2, ADR 0027).
			"origin": n.effectiveOrigin(t), "lineage": t.Lineage,
			// Derived, non-sensitive state a portal must not lose: a plan's
			// verification is semantically distinct from a normal thought, and
			// the free-form metadata it is recorded in stays omitted.
			"verification": t.IsVerification(),
			"defer_until":  t.DeferUntil, "created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
			// Sensitive: present here, stripped by the surface's projection.
			"assembled": t.Assembled, "checkpoint": string(t.Checkpoint),
			"metadata": t.Metadata, "log_path": t.LogPath,
		},
	}
}

// ── entry (detail-only) ─────────────────────────────────────────────────

func entryType() object.Type {
	return object.Type{
		Name:  TypeEntry,
		Label: "Transcript entry",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString},
			{Name: "thought_id", Label: "Thought", Kind: object.KindRef, RefType: TypeThought},
			{Name: "role", Label: "Role", Kind: object.KindEnum,
				Enum: []string{"user", "assistant", "tool", "system"}},
			{Name: "message", Label: "Message", Kind: object.KindText},
			{Name: "tool_call_id", Label: "Tool call", Kind: object.KindString},
			{Name: "tool_name", Label: "Tool", Kind: object.KindString},
			{Name: "tool_input", Label: "Tool input", Kind: object.KindJSON},
			{Name: "time", Label: "Time", Kind: object.KindTime},
		},
	}
}

// entryProvider exists only so the entry descriptor is registered; entries are
// reached through a thought's `transcript` detail, never listed on their own.
type entryProvider struct{}

func (entryProvider) List(object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnsupported
}

func (entryProvider) Get(string) (object.Object, error) {
	return object.Object{}, object.ErrUnsupported
}

func (entryProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnsupported
}

func entryObject(e datastore.Entry, thoughtID string) object.Object {
	fields := map[string]any{
		"id": e.ID, "thought_id": thoughtID, "role": string(e.Role), "message": e.Message,
		"tool_call_id": e.ToolCallID, "tool_name": e.ToolName, "time": e.Time,
	}
	if len(e.ToolInput) > 0 {
		fields["tool_input"] = string(e.ToolInput)
	}
	return object.Object{Type: TypeEntry, ID: e.ID, Fields: fields}
}

// ── memory ──────────────────────────────────────────────────────────────

// memoryType declares the memory aggregate's row scope (ADR 0053 decision 5):
// a principal sees its own partition and the navi-wide common bucket, and no
// other principal's partition. The readable set is expressed as the declared
// scope field plus the navi's own service principal as a shared value (ADR
// 0028's rule widened by object.Scope.Shared).
func memoryType(n *Navi) object.Type {
	scope := &object.Scope{Field: "subject"}
	if ref := n.serviceRef(); !ref.IsZero() {
		scope.Shared = []string{ref.String()}
	}
	return object.Type{
		Name:  TypeMemory,
		Label: "Memory",
		ID:    "id",
		Scope: scope,
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString},
			{Name: "scope", Label: "Scope", Kind: object.KindEnum,
				Enum: []string{"session", "user", "navi", "memories"}},
			{Name: "subject", Label: "Subject", Kind: object.KindString},
			{Name: "content", Label: "Content", Kind: object.KindText},
			{Name: "source", Label: "Source", Kind: object.KindString},
			{Name: "tags", Label: "Tags", Kind: object.KindList, ItemKind: object.KindString},
			{Name: "importance", Label: "Importance", Kind: object.KindFloat},
			{Name: "expires_at", Label: "Expires", Kind: object.KindTime},
			{Name: "created_at", Label: "Created", Kind: object.KindTime},
			{Name: "updated_at", Label: "Updated", Kind: object.KindTime},
		},
		Views: []object.View{
			{Kind: object.ViewList, Columns: []string{"scope", "subject", "content", "importance"}},
			{Kind: object.ViewDetail},
		},
	}
}

// memoryProvider serves the memory aggregate through the navi's memory view.
// The view is unbound when no datastore is declared, in which case the type
// is simply empty rather than failing a portal's read.
type memoryProvider struct{ n *Navi }

func (p *memoryProvider) List(q object.Query) ([]object.Object, string, error) {
	recs, err := p.recall(q)
	if err != nil {
		return nil, "", err
	}
	objs := make([]object.Object, 0, len(recs))
	for _, r := range recs {
		objs = append(objs, memoryObject(r))
	}
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p *memoryProvider) Get(id string) (object.Object, error) {
	// The provider fetches the one row by id; the surface's declared row scope
	// is the backstop that reports a row out of reach as ABSENT (ADR 0028
	// decision 5, ADR 0053 decision 5).
	recs, err := p.n.Datastores.Handle().Memory().Recall(datastore.RecallQuery{ID: id})
	if errors.Is(err, datastore.ErrUnbound) {
		return object.Object{}, object.ErrNotFound
	}
	if err != nil {
		return object.Object{}, err
	}
	for _, r := range recs {
		if r.ID == id {
			return memoryObject(r), nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (p *memoryProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// recall reads the records the query's subject filter admits. The surface
// ANDs the declared row scope into q.Filter (ADR 0028 decision 2), so the
// provider queries only the readable partitions — own plus navi-wide — rather
// than the whole table; a filter naming no readable subject fails closed.
func (p *memoryProvider) recall(q object.Query) ([]datastore.MemoryRecord, error) {
	m := p.n.Datastores.Handle().Memory()
	subjects, constrained := filterSubjects(q.Filter)
	if constrained && len(subjects) == 0 {
		return nil, nil
	}
	if len(subjects) == 0 {
		recs, err := m.Recall(datastore.RecallQuery{})
		if errors.Is(err, datastore.ErrUnbound) {
			return nil, nil
		}
		return recs, err
	}
	var out []datastore.MemoryRecord
	for _, subject := range subjects {
		recs, err := m.Recall(datastore.RecallQuery{Subject: subject})
		if errors.Is(err, datastore.ErrUnbound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Importance != out[j].Importance {
			return out[i].Importance > out[j].Importance
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

// filterSubjects extracts the subject constraint from a query filter: a string
// value, a list, or an `$in` map. The second result reports whether a subject
// constraint was present at all, so an unreadable one fails closed rather than
// falling back to "every record".
func filterSubjects(filter map[string]any) ([]principal.Ref, bool) {
	raw, ok := filter["subject"]
	if !ok {
		return nil, false
	}
	var values []string
	switch v := raw.(type) {
	case string:
		values = []string{v}
	case []string:
		values = v
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
	case map[string]any:
		if in, ok := v["$in"]; ok {
			return filterSubjects(map[string]any{"subject": in})
		}
		return nil, true
	default:
		return nil, true
	}
	out := make([]principal.Ref, 0, len(values))
	seen := map[principal.Ref]bool{}
	for _, s := range values {
		ref, err := principal.ParseLegacy(s)
		if err != nil || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out, true
}

func memoryObject(r datastore.MemoryRecord) object.Object {
	return object.Object{
		Type:    TypeMemory,
		ID:      r.ID,
		Version: r.UpdatedAt.UnixNano(),
		Fields: map[string]any{
			"id": r.ID, "scope": string(r.Scope), "subject": r.Subject.String(), "content": r.Content,
			"source": r.Source, "tags": r.Tags, "importance": r.Importance,
			"expires_at": r.ExpiresAt, "created_at": r.CreatedAt, "updated_at": r.UpdatedAt,
		},
	}
}

// ── pagination ──────────────────────────────────────────────────────────

// pageWindow resolves a Query's opaque cursor and limit against a total.
func pageWindow(total int, q object.Query) (start, end int) {
	if n, err := strconv.Atoi(q.Cursor); err == nil && n > 0 {
		start = n
	}
	if start > total {
		start = total
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultPage
	}
	if limit > maxPage {
		limit = maxPage
	}
	end = start + limit
	if end > total {
		end = total
	}
	return start, end
}

// nextCursor returns the cursor for the page after end, or "" at the end.
func nextCursor(end, total int) string {
	if end >= total {
		return ""
	}
	return strconv.Itoa(end)
}

// rawSchema parses a JSON Schema literal for an action's arguments.
func rawSchema(s string) json.RawMessage { return json.RawMessage(strings.TrimSpace(s)) }

// ── trust_event ────────────────────────────────────────────────────────

// trustEventType is the trust ledger as a read-only type (ADR 0027): the trust
// decisions the navi made — who was authenticated, who was refused — kept
// separate from the navi-authored interaction record (the thought and its
// lineage). Reading it is a capability (`read:trust_event`), so a deployment
// decides who may audit trust, and an operator portal renders it like any other
// type rather than through a bespoke endpoint.
func trustEventType() object.Type {
	return object.Type{
		Name:  TypeTrustEvent,
		Label: "Trust event",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, Section: "identity"},
			{Name: "at", Label: "At", Kind: object.KindTime, Section: "decision"},
			{Name: "kind", Label: "Kind", Kind: object.KindEnum, Section: "decision",
				Enum: []string{string(TrustAuthenticated), string(TrustRefused)}},
			{Name: "principal", Label: "Principal", Kind: object.KindString, Section: "decision"},
			{Name: "scheme", Label: "Scheme", Kind: object.KindString, Section: "decision"},
			{Name: "detail", Label: "Detail", Kind: object.KindText, Section: "decision"},
		},
		Views: []object.View{{Kind: object.ViewList, Name: "trust-events", Label: "Trust events",
			Columns: []string{"at", "kind", "principal", "scheme"}}},
	}
}

// trustEventProvider serves the trust ledger, newest first. A ledger entry has
// no stable identity of its own — the ring has no durable key — so Get is
// unsupported and the ledger is read as a bounded list; a durable ledger is a
// follow-up (ADR 0027 open question 1).
type trustEventProvider struct{ n *Navi }

func (p trustEventProvider) List(q object.Query) ([]object.Object, string, error) {
	var events []TrustEvent
	if p.n != nil && p.n.trust != nil {
		events = p.n.trust.Ledger().Events()
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].At.After(events[j].At) })
	objs := make([]object.Object, 0, len(events))
	for i, ev := range events {
		objs = append(objs, trustEventObject(ev, i))
	}
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p trustEventProvider) Get(string) (object.Object, error) {
	return object.Object{}, object.ErrNotFound
}

func (p trustEventProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// trustEventObject projects one ledger entry. index is a display handle within
// the page, not a durable identity: the ledger is a ring.
func trustEventObject(ev TrustEvent, index int) object.Object {
	id := strconv.Itoa(index)
	return object.Object{
		Type: TypeTrustEvent,
		ID:   id,
		Fields: map[string]any{
			"id": id, "at": ev.At, "kind": string(ev.Kind),
			"principal": ev.Principal.String(), "scheme": ev.Scheme, "detail": ev.Detail,
		},
	}
}

// ── peer ────────────────────────────────────────────────────────────────

// peerType is the declared peer roster as a read-only type (NAVI-629, ADR 0031
// decision 7; ADR 0042 decisions 2-3). It is what makes "what a peer looks like
// on the object surface" concrete and testable BEFORE any transport exists —
// the roster is a declaration, so it renders through the same object surface a
// portal already reads, with no libp2p import.
//
// Every field is ReadOnly: the roster is a build-time declaration (ADR 0013),
// not working state a portal may edit. Trust mutation is a portal CAPABILITY
// gated by policy (ADR 0042 decision 11), not an object-surface write, so this
// type declares no actions — there is nothing here to mutate.
func peerType() object.Type {
	return object.Type{
		Name:  TypePeer,
		Label: "Peer",
		ID:    "ref",
		Fields: []object.Field{
			{Name: "ref", Label: "Reference", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "name", Label: "Name", Kind: object.KindString, Section: "identity", ReadOnly: true},
			// The peer's libp2p PeerID is NOT here: it derives from the peer's
			// key, which lives in the trust store (ADR 0042 decision 3), not on
			// the declaration. Exposing it would require reading the trust
			// store from the roster, which is the trust surface's job, not the
			// peer declaration's.
			{Name: "addrs", Label: "Addresses", Kind: object.KindList, ItemKind: object.KindString,
				Section: "reachability", ReadOnly: true},
			{Name: "scopes", Label: "Scopes", Kind: object.KindList, ItemKind: object.KindString,
				Section: "discovery", ReadOnly: true},
		},
		Views: []object.View{
			{Kind: object.ViewList, Name: "peers", Label: "Peers",
				Columns: []string{"name", "addrs", "scopes"}},
			{Kind: object.ViewDetail, Label: "Peer"},
		},
	}
}

// peerProvider serves the declared peer roster from the navi's own declaration
// — RAM is the source of truth, so a navi with no datastore still serves it.
// It is read-only: the roster is frozen at Run.
type peerProvider struct{ n *Navi }

func (p peerProvider) List(q object.Query) ([]object.Object, string, error) {
	var peers []*Peer
	if p.n != nil {
		peers = p.n.Peers()
	}
	objs := make([]object.Object, 0, len(peers))
	for _, peer := range peers {
		objs = append(objs, peerObject(peer))
	}
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p peerProvider) Get(id string) (object.Object, error) {
	if p.n != nil {
		for _, peer := range p.n.Peers() {
			if peer.Ref().String() == id {
				return peerObject(peer), nil
			}
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (p peerProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// peerObject projects one peer declaration. The id is the peer's reference, so
// a portal links to a peer the same way it links to any other object.
func peerObject(peer *Peer) object.Object {
	if peer == nil {
		return object.Object{Type: TypePeer}
	}
	return object.Object{
		Type: TypePeer,
		ID:   peer.Ref().String(),
		Fields: map[string]any{
			"ref":    peer.Ref().String(),
			"name":   peer.Name(),
			"addrs":  peer.Addrs(),
			"scopes": peer.Scopes(),
		},
	}
}

// ── navi_config ──────────────────────────────────────────────────────────

// naviConfigType is the navi's effective configuration as a read-only object
// (NAVI-705). It is a singleton: the object surface always serves exactly one
// row (id "config"), so a portal lists it like any other type and renders the
// values the navi is actually running with.
//
// Every field is ReadOnly — this is a report, not a control surface. Changing
// config is a restart/deploy, not an object write, so the type declares no
// actions. Values are the EFFECTIVE ones the navi resolved at assembly (the
// queue's normalised config, the default provider/model selection, the budget
// and turn cap it was compiled with), not the raw declarations.
func naviConfigType() object.Type {
	return object.Type{
		Name:  TypeNaviConfig,
		Label: "Navi config",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "name", Label: "Name", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "provider", Label: "Provider", Kind: object.KindString, Section: "model", ReadOnly: true},
			{Name: "model", Label: "Model", Kind: object.KindString, Section: "model", ReadOnly: true},
			{Name: "context_budget", Label: "Context budget", Kind: object.KindInt, Section: "model", ReadOnly: true},
			{Name: "max_turns", Label: "Max turns", Kind: object.KindInt, Section: "model", ReadOnly: true},
			{Name: "max_concurrent", Label: "Max concurrent", Kind: object.KindInt, Section: "queue", ReadOnly: true},
			{Name: "priority_slots", Label: "Priority slots", Kind: object.KindInt, Section: "queue", ReadOnly: true},
			{Name: "foreground_slots", Label: "Foreground slots", Kind: object.KindInt, Section: "queue", ReadOnly: true},
			{Name: "slot_exhaustion", Label: "Slot exhaustion", Kind: object.KindString, Section: "queue", ReadOnly: true},
			{Name: "webhook_addr", Label: "Webhook address", Kind: object.KindString, Section: "network", ReadOnly: true},
			{Name: "runtime_config", Label: "Runtime config", Kind: object.KindString, Section: "config", ReadOnly: true},
		},
		Views: []object.View{
			{Kind: object.ViewList, Name: "navi-config", Label: "Navi config",
				Columns: []string{"name", "provider", "model", "context_budget", "max_turns", "max_concurrent"}},
			{Kind: object.ViewDetail, Label: "Navi config"},
		},
	}
}

// naviConfigProvider serves the single navi_config row. It reads the values
// off the assembled navi (RAM is the source of truth), so it works for a navi
// with no datastore.
type naviConfigProvider struct{ n *Navi }

func (p naviConfigProvider) List(q object.Query) ([]object.Object, string, error) {
	objs := filterObjects([]object.Object{p.configObject()}, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p naviConfigProvider) Get(id string) (object.Object, error) {
	if id == "config" {
		return p.configObject(), nil
	}
	return object.Object{}, object.ErrNotFound
}

func (p naviConfigProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// configObject builds the singleton navi_config row from the navi's effective
// (assembled) values. A zero field means the navi was not asked to set it —
// the surface still serves the field as its zero value rather than guessing.
func (p naviConfigProvider) configObject() object.Object {
	objs := map[string]any{"id": "config"}
	if p.n == nil {
		return object.Object{Type: TypeNaviConfig, ID: "config", Fields: objs}
	}
	sel := p.n.Default()
	objs["name"] = p.n.name
	objs["provider"] = sel.Provider
	objs["model"] = sel.Model
	objs["context_budget"] = p.n.thoughtBudget
	objs["max_turns"] = effectiveMaxTurns(p.n.maxTurns)
	objs["webhook_addr"] = p.n.webhookAddr
	objs["runtime_config"] = p.n.runtimeFile
	if p.n.Thoughts != nil {
		cfg := p.n.Thoughts.Config()
		objs["max_concurrent"] = cfg.MaxConcurrent
		objs["priority_slots"] = cfg.PrioritySlots
		objs["foreground_slots"] = cfg.ForegroundSlots
		objs["slot_exhaustion"] = string(cfg.SlotExhaustion)
	}
	return object.Object{Type: TypeNaviConfig, ID: "config", Fields: objs}
}

// effectiveMaxTurns is the round-trip cap the run loop actually uses: the
// configured value, or the agent default when the navi set none.
func effectiveMaxTurns(n int) int {
	if n > 0 {
		return n
	}
	return agent.DefaultMaxTurns
}
