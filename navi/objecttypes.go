package navi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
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
	// TypeWebhookEvent is the webhook events log (NAVI-433, ADR 0029 decision
	// 3): one inbound webhook delivery per record — time, source, route, the
	// provider delivery id, the verification outcome, the outcome and the
	// resulting thought id. Read-only, bounded, never the secret or the body.
	TypeWebhookEvent = "webhook_event"
	// TypePeer is the declared peer roster (NAVI-629, ADR 0031 decision 7;
	// ADR 0042 decisions 2-3). It is read-only, and it exists only when the
	// navi declares peers — a peerless navi has no roster to show.
	TypePeer = "peer"
	// TypePeerState is the LIVE peer transport state (NAVI-594, ADR 0031
	// decisions 2, 5, 8, 9; ADR 0042 decision 5). It is a different aggregate
	// from TypePeer: `peer` is the declared roster (a build-time fact), while
	// peer_state projects what the P2P transport actually maintains at run
	// time — who this navi has heard from, over which link, and when. It is
	// read-only, and it exists only when the navi declares a peer transport.
	TypePeerState = "peer_state"
	// TypeNaviConfig is the navi's effective configuration as a read-only
	// object (NAVI-705): the values this running navi actually serves with,
	// so a portal (the TUI's settings page) can show them through the same
	// object surface every other screen reads, with no private data path.
	TypeNaviConfig = "navi_config"
	// TypeServiceDeclaration is the service THIS navi serves, as a read-only
	// object (NAVI-947, settling ADR 0064 open question 3; ADR 0017 decisions
	// 2-3; ADR 0038 decision 2; ADR 0069): the composed `service.Declaration` —
	// the service name, its version, and its operations — projected through the
	// same object surface every other screen reads, so a portal shows "what
	// this navi exposes" with no bespoke screen and no reach into the service
	// provider. It is read-only, declares no actions, and creates no capability
	// (reading a type is already authorized by the existing `read:<type>` gate);
	// it exists only when the navi serves a service — a navi that serves none
	// has no declaration to show (fail closed).
	TypeServiceDeclaration = "service_declaration"
	// TypePresence is the navi's OWN presence as a read-only object
	// (NAVI-954, ADR 0060 decision 7): the navi's principal reference, the
	// scopes it publishes to, the addresses it is reachable at, and when its
	// presence was last asserted. It is a SINGLETON (id = the navi's own
	// reference), always registered — every navi has a presence — and
	// addressable only at `navi/<n>/presence`, which grants `read:presence`,
	// distinct from `navi/<n>/types/*` and `navi/<n>/tools/*`. Read-only,
	// no actions (see objecttypes_presence.go).
	TypePresence = "presence"
	// TypeServiceOperation is one operation of the served declaration, reached
	// through the service_declaration type's `operations` detail collection
	// (NAVI-947). Its fields are the operation's name, its declared kind
	// (`response` or `stream`), and the `call:<service>.<op>` capability it is
	// authorized as. Read-only, no actions.
	TypeServiceOperation = "service_operation"
)

// DetailTranscript is the thought type's transcript detail collection.
const DetailTranscript = "transcript"

// DetailOperations is the service_declaration type's operations detail
// collection (NAVI-947): one service_operation object per declared operation,
// reached through the ordinary Detail route like a thought's transcript.
const DetailOperations = "operations"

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
		{Type: webhookEventType(), Provider: webhookEventProvider{n: n}},
		{Type: naviConfigType(), Provider: naviConfigProvider{n: n}},
		// The navi's OWN presence is ALWAYS registered: every navi has a
		// presence, and "can a principal see that this navi exists" is exactly
		// the question ADR 0060 decision 7 makes a grant (unlike the peer_state
		// opt-in). Reading it is gated by `read:presence` — the path
		// `navi/<n>/presence` — which is NOT reachable through types/*.
		{Type: presenceType(), Provider: presenceProvider{n: n}},
	}
	// The peer roster is exposed only when peers are declared: a navi with no
	// peers has no roster, and adding an always-empty `peer` type would put a
	// peer network on a peerless navi's surface (ADR 0031 decision 3,
	// fail-closed).
	if n.peerList.Len() > 0 {
		regs = append(regs, TypeRegistration{Type: peerType(), Provider: peerProvider{n: n}})
	}
	// The live peer state is exposed only when the navi declares a peer
	// TRANSPORT — a roster, relays, or a host. Declaring any of them is
	// opting into a peer network (ADR 0031 decision 3), so the type's presence
	// follows the same opt-in as the roster: a navi with no peer transport
	// gets no peer_state type (fail closed), exactly like the roster.
	if n.peerList.Len() > 0 || len(n.peerRelays) > 0 || strings.TrimSpace(n.peerHostAddr) != "" {
		regs = append(regs, TypeRegistration{Type: peerStateType(), Provider: peerStateProvider{n: n}})
	}
	// The served service declaration is exposed only when the navi SERVES a
	// service (WithService): a navi that serves none has no declaration to
	// show, and an always-empty type would put a service on its surface (the
	// peer/peer_state opt-in precedent, fail closed). The option is applied in
	// New BEFORE builtinTypes runs, so serviceName is the declaration fact —
	// deliberately NOT the running door, which is the lifecycle.
	if strings.TrimSpace(n.serviceName) != "" {
		regs = append(regs, TypeRegistration{Type: serviceDeclarationType(), Provider: serviceDeclarationProvider{n: n}})
		regs = append(regs, TypeRegistration{Type: serviceOperationType(), Provider: serviceOperationProvider{}})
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
			// Derived (NAVI-414, ADR 0076 D4): a pending thought whose
			// DeferUntil is before the clock floor is past-due but the queue's
			// now is behind it, so it cannot be claimed — surfaced so an
			// operator sees a deferred thought that "should have run" rather
			// than one that silently is not claimable.
			{Name: "defer_overdue", Label: "Defer overdue", Kind: object.KindBool,
				Section: "schedule", ReadOnly: true},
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

// deferOverdue reports a pending thought whose deferral is past due by the
// clock floor but which the queue's own now cannot claim: the clock is
// implausible backwards (ADR 0076 D1) and DeferUntil is before the floor's
// timestamp. It is a derived diagnostic (D4), never a lifecycle status.
func (n *Navi) deferOverdue(t *thought.Thought) bool {
	if !n.clockCheckResult.implausible() || t.Status != thought.ThoughtPending {
		return false
	}
	return !t.DeferUntil.IsZero() && t.DeferUntil.Before(n.clockCheckResult.floor)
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
			"defer_overdue": n.deferOverdue(t),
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
				Enum: []string{"user", "assistant", "thinking", "tool", "system"}},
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

// ── webhook_event ──────────────────────────────────────────────────────

// webhookEventType is the webhook events log as a read-only type (NAVI-433,
// ADR 0029 decision 3): one inbound webhook delivery per record. It mirrors
// the trust ledger's shape (ADR 0027) — bounded, append-only from the router's
// side, read-only, never writable by a connector. Reading it is a capability
// (`read:webhook_event`), so who may audit inbound webhook events is a policy
// decision.
//
// It carries metadata and outcome, NEVER the secret and not the raw body.
func webhookEventType() object.Type {
	return object.Type{
		Name:  TypeWebhookEvent,
		Label: "Webhook event",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "at", Label: "At", Kind: object.KindTime, Section: "delivery", ReadOnly: true},
			{Name: "provider", Label: "Provider", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "route", Label: "Route", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "binding", Label: "Binding", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "source", Label: "Source", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "delivery_id", Label: "Delivery ID", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "event", Label: "Event", Kind: object.KindString, Section: "delivery", ReadOnly: true},
			{Name: "verification", Label: "Verification", Kind: object.KindEnum, Section: "outcome",
				Enum: []string{"verified", "refused"}, ReadOnly: true},
			{Name: "outcome", Label: "Outcome", Kind: object.KindEnum, Section: "outcome",
				Enum: []string{"accepted", "duplicate", "ignored", "refused", "error"}, ReadOnly: true},
			{Name: "detail", Label: "Detail", Kind: object.KindText, Section: "outcome", ReadOnly: true},
			{Name: "thought_id", Label: "Thought", Kind: object.KindString, Section: "outcome", ReadOnly: true},
		},
		Views: []object.View{{Kind: object.ViewList, Name: "webhook-events", Label: "Webhook events",
			Columns: []string{"at", "provider", "outcome", "verification", "delivery_id"}}},
	}
}

// webhookEventProvider serves the webhook events log, newest first. Like the
// trust ledger, an entry has no durable identity (the log is a ring), so Get
// is unsupported and the log is read as a bounded list.
type webhookEventProvider struct{ n *Navi }

func (p webhookEventProvider) List(q object.Query) ([]object.Object, string, error) {
	var events []WebhookEvent
	if p.n != nil {
		events = p.n.WebhookEventLog().Events()
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].At.After(events[j].At) })
	objs := make([]object.Object, 0, len(events))
	for i, ev := range events {
		objs = append(objs, webhookEventObject(ev, i))
	}
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p webhookEventProvider) Get(string) (object.Object, error) {
	return object.Object{}, object.ErrNotFound
}

func (p webhookEventProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// webhookEventObject projects one delivery. index is a display handle within
// the page, not a durable identity: the log is a ring.
func webhookEventObject(ev WebhookEvent, index int) object.Object {
	id := strconv.Itoa(index)
	return object.Object{
		Type: TypeWebhookEvent,
		ID:   id,
		Fields: map[string]any{
			"id": id, "at": ev.At,
			"provider": ev.Provider, "route": ev.Route, "binding": ev.Binding,
			"source": ev.Source, "delivery_id": ev.DeliveryID, "event": ev.Event,
			"verification": ev.Verification, "outcome": ev.Outcome,
			"detail": ev.Detail, "thought_id": ev.ThoughtID,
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

// ── peer_state ──────────────────────────────────────────────────────────

// peerStateType is the LIVE peer transport state as a read-only type
// (NAVI-594). Where `peer` is the declared roster — a build-time fact that
// carries no key and grants nothing (ADR 0042 decisions 2-3) — this type
// projects what the P2P transport has actually learned: the peer's libp2p
// PeerID (the identity binding of ADR 0031 decision 2), its Ed25519 principal
// key when the trust store pins one, its declared tier (decision 5), when it
// was last heard from (decision 9) and when a message last passed in either
// direction (decision 8, the store-and-forward mailbox).
//
// Every field is ReadOnly: presence is something the transport maintains, not
// working state a portal may edit, so the type declares no actions. Showing a
// learned peer grants nothing (ADR 0042 decision 5 — being listed is not
// permission and permission is not reachability); it only makes NAVI-595's
// "no peers reachable" state expressible.
func peerStateType() object.Type {
	return object.Type{
		Name:  TypePeerState,
		Label: "Peer state",
		ID:    "ref",
		Fields: []object.Field{
			{Name: "ref", Label: "Reference", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "name", Label: "Name", Kind: object.KindString, Section: "identity", ReadOnly: true},
			// The PeerID and the principal key are the identity binding of
			// ADR 0031 decision 2: the PeerID derives from the Ed25519 key, so
			// both are facts about the SAME identity, one in derived form.
			{Name: "peer_id", Label: "Peer ID", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "principal", Label: "Principal key", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "tier", Label: "Tier", Kind: object.KindInt, Section: "reachability", ReadOnly: true},
			{Name: "link", Label: "Link", Kind: object.KindEnum, Section: "reachability",
				Enum: []string{peerLinkConnected, peerLinkRelayed, peerLinkOffline}, ReadOnly: true},
			{Name: "addrs", Label: "Addresses", Kind: object.KindList, ItemKind: object.KindString,
				Section: "reachability", ReadOnly: true},
			// A TIME kind, so a portal can tick the age rather than render a
			// frozen string (NAVI-594; ADR 0031 decision 9).
			{Name: "last_seen", Label: "Last seen", Kind: object.KindTime, Section: "presence", ReadOnly: true},
			{Name: "last_message_at", Label: "Last message", Kind: object.KindTime, Section: "mailbox", ReadOnly: true},
		},
		Views: []object.View{
			{Kind: object.ViewList, Name: "peer-state", Label: "Peer state",
				Columns: []string{"name", "link", "tier", "last_seen"}},
			{Kind: object.ViewDetail, Label: "Peer state"},
		},
	}
}

// The declared link states (NAVI-594). They are DERIVED live from the
// transport, never stored: a peer with a known PeerID that the host is
// connected to is "connected", or "relayed" when the connection rides a
// circuit relay; otherwise it is "known-but-offline".
const (
	peerLinkConnected = "connected"
	peerLinkRelayed   = "relayed"
	peerLinkOffline   = "known-but-offline"
)

// peerStateProvider serves the live peer state from the running transport —
// the peer link's learned facts and the host's connection state. RAM is the
// source of truth, so a navi with no datastore still serves it, and a navi
// that is assembled but not served reports every declared peer as
// known-but-offline with zero times (the transport has learned nothing yet).
// It is read-only.
type peerStateProvider struct{ n *Navi }

func (p peerStateProvider) List(q object.Query) ([]object.Object, string, error) {
	objs := p.rows()
	objs = filterObjects(objs, q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p peerStateProvider) Get(id string) (object.Object, error) {
	for _, o := range p.rows() {
		if o.ID == id {
			return o, nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (p peerStateProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// rows projects every peer this navi knows about: the union of the declared
// roster and the peers the transport has learned. A learned-but-undeclared
// peer appears because discovery can teach a pinned navi's facts without a
// declaration — and showing it grants nothing (ADR 0042 decision 5). The rows
// are sorted by reference so the page is deterministic.
func (p peerStateProvider) rows() []object.Object {
	if p.n == nil {
		return nil
	}
	states := map[string]peerState{}
	if l := p.n.runningPeerLink(); l != nil {
		states = l.PeerStates()
	}
	host := p.n.runningPeerHost()

	// The union: declared roster first (it supplies name and tier), then any
	// learned peer the roster does not name.
	refs := make([]string, 0, len(states)+p.n.peerList.Len())
	names := map[string]string{}
	tiers := map[string]int{}
	for _, peer := range p.n.Peers() {
		ref := peer.Ref().String()
		if _, dup := names[ref]; dup {
			continue
		}
		names[ref] = peer.Name()
		tiers[ref] = peer.Tier()
		refs = append(refs, ref)
	}
	for ref := range states {
		if _, known := names[ref]; known {
			continue
		}
		names[ref] = refName(ref)
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	objs := make([]object.Object, 0, len(refs))
	for _, ref := range refs {
		st := states[ref]
		objs = append(objs, p.peerStateObject(ref, names[ref], tiers[ref], st, host))
	}
	return objs
}

// peerStateObject projects one peer row. The link state is derived from the
// running host, and the principal key is read from the trust store (a public
// key, not a secret) — empty when nothing pins the reference.
func (p peerStateProvider) peerStateObject(ref, name string, tier int, st peerState, host *peerHost) object.Object {
	link := peerLinkOffline
	if st.PeerID != "" && host != nil && host.Host() != nil {
		if id, err := peer.Decode(st.PeerID); err == nil {
			if host.Host().Network().Connectedness(id) == network.Connected {
				link = peerLinkConnected
				for _, c := range host.Host().Network().ConnsToPeer(id) {
					if strings.Contains(c.RemoteMultiaddr().String(), "/p2p-circuit") {
						link = peerLinkRelayed
						break
					}
				}
			}
		}
	}
	principalKey := ""
	if p.n.trust != nil {
		if r, err := principal.Parse(ref); err == nil {
			if pr, err := p.n.trust.Resolve(r); err == nil {
				if key := keyOf(pr); key != nil {
					principalKey = hex.EncodeToString(key)
				}
			}
		}
	}
	return object.Object{
		Type: TypePeerState,
		ID:   ref,
		Fields: map[string]any{
			"ref":             ref,
			"name":            name,
			"peer_id":         st.PeerID,
			"principal":       principalKey,
			"tier":            tier,
			"link":            link,
			"addrs":           st.Addrs,
			"last_seen":       st.Seen,
			"last_message_at": st.LastMsg,
		},
	}
}

// refName is a reference's name part (`navi:bastilli` -> `bastilli`), for a
// learned peer the roster does not declare.
func refName(ref string) string {
	if r, err := principal.Parse(ref); err == nil {
		return r.Name()
	}
	return ref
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

// ── service_declaration ─────────────────────────────────────────────────

// serviceDeclarationType is the service THIS navi serves, as a read-only
// object (NAVI-947, settling ADR 0064 open question 3; ADR 0069). It projects
// the composed `service.Declaration` — the service name, its version, and its
// operations — through the ordinary object surface (ADR 0017 decisions 2-3),
// so a portal renders "what this navi exposes" with the generic toolkit and
// **no bespoke screen** (ADR 0038 decision 2): the presentation is the
// descriptor's, not a portal's, and the portal lane touches no provider.
//
// Every field is ReadOnly and the type declares no actions: the declaration is
// a fact the navi composed at assembly, not a control surface, and reading it
// creates no capability — the existing `read:<type>` object gate already
// authorizes it (ADR 0006/0013, ADR 0021). The operations are a DECLARED detail
// collection rather than a JSON blob, so the toolkit renders them as rows with
// zero screen code, and each row carries the `call:<service>.<op>` capability
// the operation is authorized as (ADR 0064 decision 3).
//
// The type exists only when the navi serves a service (builtinTypes), so a navi
// that serves none has no declaration to show — fail closed, the peer/peer_state
// precedent.
func serviceDeclarationType() object.Type {
	return object.Type{
		Name:  TypeServiceDeclaration,
		Label: "Service declaration",
		ID:    "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "name", Label: "Service", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "version", Label: "Version", Kind: object.KindString, Section: "identity", ReadOnly: true},
			// The registration declaration (ADR 0067, WithServiceRegistration):
			// whether this navi PUBLISHES a rendezvous record for its service,
			// and the relays it publishes to. Both are facts of the declaration,
			// never of the running door.
			{Name: "registration_declared", Label: "Registration declared", Kind: object.KindBool,
				Section: "registration", ReadOnly: true},
			{Name: "relays", Label: "Relays", Kind: object.KindList, ItemKind: object.KindString,
				Section: "registration", ReadOnly: true},
		},
		Details: []object.Detail{
			{Name: DetailOperations, Label: "Operations", Type: TypeServiceOperation, Key: "name"},
		},
		Views: []object.View{
			// A list hint, so the singleton is reachable on its own (the type
			// switcher offers only a type with a list view and columns).
			{Kind: object.ViewList, Name: "service-declaration", Label: "Service declaration",
				Columns: []string{"name", "version", "registration_declared"}},
			{Kind: object.ViewDetail, Label: "Service declaration"},
		},
	}
}

// serviceOperationType is one operation of the served declaration, reached
// through the service_declaration type's `operations` detail collection
// (NAVI-947). It carries the operation's name, its DECLARED kind (`response` or
// `stream`, ADR 0063 decision 1 — the shape is declared, never guessed), and
// the `call:<service>.<op>` capability it is authorized as (ADR 0064 decision
// 3). Read-only, no actions: it is a projection of the declaration, not a
// callable surface.
func serviceOperationType() object.Type {
	return object.Type{
		Name:  TypeServiceOperation,
		Label: "Service operation",
		ID:    "name",
		Fields: []object.Field{
			{Name: "name", Label: "Operation", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "kind", Label: "Kind", Kind: object.KindEnum, Section: "shape",
				Enum: []string{string(service.OpKindResponse), string(service.OpKindStream)}, ReadOnly: true},
			{Name: "capability", Label: "Capability", Kind: object.KindString, Section: "authorization", ReadOnly: true},
		},
		Views: []object.View{
			{Kind: object.ViewList, Name: "service-operation", Label: "Operations",
				Columns: []string{"name", "kind", "capability"}},
			{Kind: object.ViewDetail, Label: "Service operation"},
		},
	}
}

// serviceDeclarationProvider serves the navi's served service declaration as a
// singleton (id "declaration"), plus its `operations` detail collection. It
// reads the declaration LAZILY at request time through the navi's own accessor
// rather than capturing it at registration: builtinTypes runs inside New, while
// the declaration is composed later, at validate/compilePolicy. RAM is the
// source of truth, so a navi with no datastore still serves it.
// serviceOperationProvider exists only so the service_operation descriptor is
// registered; operations are reached through the declaration's `operations`
// detail, never listed on their own (the entryProvider precedent).
type serviceOperationProvider struct{}

func (serviceOperationProvider) List(object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnsupported
}

func (serviceOperationProvider) Get(string) (object.Object, error) {
	return object.Object{}, object.ErrUnsupported
}

func (serviceOperationProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnsupported
}

type serviceDeclarationProvider struct{ n *Navi }

func (p serviceDeclarationProvider) List(q object.Query) ([]object.Object, string, error) {
	objs := filterObjects(p.rows(), q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p serviceDeclarationProvider) Get(id string) (object.Object, error) {
	for _, o := range p.rows() {
		if o.ID == id {
			return o, nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (p serviceDeclarationProvider) Detail(id, detail string, q object.Query) ([]object.Object, string, error) {
	if detail != DetailOperations {
		return nil, "", object.ErrUnknownDetail
	}
	decl := p.declaration()
	if decl == nil || id != "declaration" {
		return []object.Object{}, "", nil
	}
	objs := make([]object.Object, 0, len(decl.Operations))
	for _, op := range decl.Operations {
		objs = append(objs, serviceOperationObject(decl, op))
	}
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

// declaration reads the composed declaration off the navi, or nil when it serves
// nothing. It is the LAZY read that keeps the provider correct across assembly
// order, and it deliberately uses ServiceDeclaration (the declaration fact)
// rather than reaching into the running provider (the lifecycle).
func (p serviceDeclarationProvider) declaration() *service.Declaration {
	if p.n == nil {
		return nil
	}
	return p.n.ServiceDeclaration()
}

// rows projects the singleton declaration row. A navi that serves nothing has
// no row: the type is not even registered (builtinTypes), so this is only a
// belt-and-braces guard for a navi that is torn down.
func (p serviceDeclarationProvider) rows() []object.Object {
	decl := p.declaration()
	if decl == nil {
		return nil
	}
	relays := []string{}
	declared := false
	if p.n != nil {
		declared = p.n.serviceRegistrationOn
		relays = append(relays, p.n.serviceRegistrationRelays...)
	}
	return []object.Object{{
		Type: TypeServiceDeclaration,
		ID:   "declaration",
		Fields: map[string]any{
			"id":                    "declaration",
			"name":                  decl.Name,
			"version":               decl.Version,
			"registration_declared": declared,
			"relays":                relays,
		},
	}}
}

// serviceOperationObject projects one declared operation: its name, its
// DECLARED kind (empty is request/response, per service.OpKind), and the
// `call:<service>.<op>` capability it is authorized as (ADR 0064 decision 3).
func serviceOperationObject(decl *service.Declaration, op service.Operation) object.Object {
	kind := string(op.Kind)
	if kind == "" {
		kind = string(service.OpKindResponse)
	}
	return object.Object{
		Type: TypeServiceOperation,
		ID:   op.Name,
		Fields: map[string]any{
			"name":       op.Name,
			"kind":       kind,
			"capability": CallOp(decl.ServiceName(), op.Name).String(),
		},
	}
}
