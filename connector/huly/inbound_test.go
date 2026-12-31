package huly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the repo's pure-Go SQLite driver, for the persisted seen-set test

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// fakeTS is a full thought.ThoughtSystem that records what is enqueued. It is
// mutex-guarded so a test can drive the poll loop directly or in a goroutine.
type fakeTS struct {
	mu     sync.Mutex
	queued []*thought.Thought
}

func (f *fakeTS) Enqueue(t *thought.Thought) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, t)
	return nil
}
func (f *fakeTS) RouteMessage(id, text string) error     { return nil }
func (f *fakeTS) Pause(id string) error                  { return nil }
func (f *fakeTS) Resume(id string) error                 { return nil }
func (f *fakeTS) Cancel(id string) error                 { return nil }
func (f *fakeTS) BumpPriority(id string, prio int) error { return nil }
func (f *fakeTS) Retry(id string) error                  { return nil }
func (f *fakeTS) Complete(id, result string) error       { return nil }
func (f *fakeTS) Fail(id, detail string) error           { return nil }
func (f *fakeTS) GetThought(id string) (*thought.Thought, error) {
	return nil, thought.ErrThoughtNotFound
}
func (f *fakeTS) GetThoughts() []*thought.Thought {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*thought.Thought(nil), f.queued...)
}
func (f *fakeTS) OnEvent(fn func(thought.Event)) {}

func (f *fakeTS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queued)
}

// inboundClient connects a connector to the fake without launching the poll
// loop, so a test can drive pollOnce synchronously and deterministically.
func inboundClient(t *testing.T, f *fakeHuly, cfg Config) *Connector {
	t.Helper()
	cfg.URL = f.srv.URL
	cfg.Workspace = "flintwillowsoftware"
	if cfg.Credential == "" {
		cfg.Credential = "HULY_TOKEN"
	}
	if cfg.Env == nil {
		cfg.Env = func(string) string { return "account-token" }
	}
	c := New(cfg)
	// A fixed clock keeps the comment window deterministic: the first poll looks
	// back one interval from it, so a test's comment timestamps are in or out of
	// the window by construction rather than by wall clock.
	c.now = func() time.Time { return time.UnixMilli(10_000) }
	client := newClient(c.cfg)
	if err := client.connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	c.live.Set(client)
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

func pollOnceNow(t *testing.T, c *Connector, ts *fakeTS, seen *seenStore, interval time.Duration) {
	t.Helper()
	c.pollOnce(context.Background(), connector.Deps{ThoughtSystem: ts}, seen, interval)
}

// pollOnceNowLog drives one poll with a captured logger, so a test can assert
// what the connector logged as well as what it enqueued.
func pollOnceNowLog(t *testing.T, c *Connector, ts *fakeTS, seen *seenStore, interval time.Duration, logged *strings.Builder) {
	t.Helper()
	c.pollOnce(context.Background(), connector.Deps{
		ThoughtSystem: ts,
		Log:           slog.New(slog.NewTextHandler(logged, nil)),
	}, seen, interval)
}

// TestInboundAssignedIssueEnqueuesThought is NAVI-561's critical path: a human
// assigns an issue to this navi's Huly user and the navi picks it up.
func TestInboundAssignedIssueEnqueuesThought(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if want := "huly-assigned-issue_assigned-6acd168268c57585aac3fa3f"; got.ID != want {
		t.Errorf("thought id = %q, want %q", got.ID, want)
	}
	if !strings.Contains(got.Prompt, "assigned to you") || !strings.Contains(got.Prompt, "NAVI-408") {
		t.Errorf("prompt = %q, want the assignment and identifier", got.Prompt)
	}
	if got.Metadata["event"] != string(EventIssueAssigned) {
		t.Errorf("event = %q, want issue_assigned", got.Metadata["event"])
	}
	if got.Metadata["identifier"] != "NAVI-408" {
		t.Errorf("identifier = %q, want NAVI-408", got.Metadata["identifier"])
	}
	if got.Metadata["principal"] != "connector:huly" {
		t.Errorf("principal = %q, want the connector's own", got.Metadata["principal"])
	}
}

// TestInboundAssignedIssueContextCarriesTheDescription is NAVI-691: the
// description is fetched when the event is built, so an assigned issue's
// thought context carries it. A description is not text on the issue document —
// it is a reference to a collaborator document — so the projection alone could
// never have carried it.
func TestInboundAssignedIssueContextCarriesTheDescription(t *testing.T) {
	f := newFakeHuly(t)
	withDescription(f, "ref-1", markupParagraphs("What it asks for.\n\nAnd how to tell it is done."))
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	for _, want := range []string{"What it asks for.", "And how to tell it is done."} {
		if !strings.Contains(got.Context, want) {
			t.Errorf("context = %q, want it to carry %q", got.Context, want)
		}
	}
}

// TestInboundStatusChangeContextCarriesTheDescription is the same for the
// status-change kind, which builds its event on a later poll.
func TestInboundStatusChangeContextCarriesTheDescription(t *testing.T) {
	f := newFakeHuly(t)
	withDescription(f, "ref-1", markupParagraphs("What it asks for."))
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	pollOnceNow(t, c, ts, seen, time.Hour) // cold-start seed: records the baseline, emits nothing
	f.mu.Lock()
	f.issues[0]["status"] = "In Progress"
	f.mu.Unlock()
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 2", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventIssueStatusChanged) {
		t.Fatalf("event = %q, want a status change", got.Metadata["event"])
	}
	if !strings.Contains(got.Context, "What it asks for.") {
		t.Errorf("context = %q, want it to carry the description", got.Context)
	}
}

// TestInboundIssueWithNoDescriptionStillEmits pins the degradation: a
// description that cannot be produced never drops the notification.
func TestInboundIssueWithNoDescriptionStillEmits(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	if got := ts.GetThoughts()[0]; !strings.Contains(got.Context, "NAVI-408") {
		t.Errorf("context = %q, want the issue lines", got.Context)
	}
	if calls := collabCalls(f); len(calls) != 0 {
		t.Errorf("collaborator calls = %v, want none for an issue with no description", calls)
	}
}

// TestInboundDedupesAcrossPolls pins ADR 0023 decision 5: the same assigned
// issue is not a second thought on the next poll.
func TestInboundDedupesAcrossPolls(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, _ := newSeenStore(nil)
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)
	pollOnceNow(t, c, ts, seen, time.Hour)
	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts across two polls, want 1", ts.count())
	}
}

// TestInboundStatusChangeEnqueuesThought pins the status-change kind: the first
// sighting is an assignment, a later move is a status change.
func TestInboundStatusChangeEnqueuesThought(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour) // cold-start seed: records the baseline, emits nothing

	f.mu.Lock()
	f.issues[0]["status"] = "tracker:status:Backlog"
	f.mu.Unlock()
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 2 (assigned + status change)", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventIssueStatusChanged) {
		t.Errorf("event = %q, want issue_status_changed", got.Metadata["event"])
	}
	if !strings.Contains(got.Prompt, "tracker:status:Backlog") {
		t.Errorf("prompt = %q, want the new status", got.Prompt)
	}
}

// TestInboundMentionEnqueuesThought pins the mention kind: a comment whose
// markup names the navi's person id is a mention.
func TestInboundMentionEnqueuesThought(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{{
		"_id": "cm-1", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": int64(5000),
		"message": `{"type":"doc","content":[{"type":"paragraph","content":[` +
			`{"type":"text","text":"hey "},` +
			`{"type":"mention","attrs":{"id":"6aa2a3038376b1c099c0403d"}}]}]}`,
	}}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventIssueMentioned) {
		t.Errorf("event = %q, want issue_mentioned", got.Metadata["event"])
	}
	if !strings.Contains(got.Context, "hey") {
		t.Errorf("context = %q, want the comment text", got.Context)
	}
}

// TestInboundCommentOnMyIssueEnqueuesThought pins the comment kind: a comment
// on an issue assigned to the navi is work, even without a mention.
func TestInboundCommentOnMyIssueEnqueuesThought(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{{
		"_id": "cm-2", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": int64(6000),
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"any update?"}]}]}`,
	}}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "c", Project: "NAVI", Events: []EventKind{EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	if got := ts.GetThoughts()[0]; got.Metadata["event"] != string(EventCommentOnMyIssue) {
		t.Errorf("event = %q, want comment_on_my_issue", got.Metadata["event"])
	}
}

// TestInboundCommentOnDoneIssueIsSuppressed pins NAVI-732: a comment on an
// issue that is already Done/Canceled is the echo of the work closing — the
// operator's "merged → PR #N" report is the everyday case — so it must not
// cost a triage thought that can only conclude "nothing to do". The
// assignment and status-change paths already drop terminal statuses via
// noOpStatus; the comment path must too.
func TestInboundCommentOnDoneIssueIsSuppressed(t *testing.T) {
	f := newFakeHuly(t)
	f.issues[0]["status"] = "tracker:status:Done"
	f.comments = []map[string]any{{
		"_id": "cm-2", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": int64(6000),
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"merged — PR #625, all checks green"}]}]}`,
	}}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "c", Project: "NAVI", Events: []EventKind{EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	// Cold-start seed, then the comment lands on the Done issue.
	pollOnceNow(t, c, ts, seen, time.Hour)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 0 {
		t.Fatalf("enqueued %d thoughts for a comment on a Done issue, want 0", ts.count())
	}
}

// TestInboundCommentOnOpenIssueStillEmits is the control for the Done-issue
// suppression: a comment on an open issue is still work.
func TestInboundCommentOnOpenIssueStillEmits(t *testing.T) {
	f := newFakeHuly(t)
	// The fake's default issue is In Progress — not terminal.
	f.comments = []map[string]any{{
		"_id": "cm-2", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": int64(6000),
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"any update?"}]}]}`,
	}}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "c", Project: "NAVI", Events: []EventKind{EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts for a comment on an open issue, want 1", ts.count())
	}
}

// TestInboundSeenSetPersistsAcrossRestart pins the persisted half of ADR 0023
// decision 5: a new seen-store over the same database suppresses the event.
func TestInboundSeenSetPersistsAcrossRestart(t *testing.T) {
	f := newFakeHuly(t)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen1, _ := newSeenStore(db)
	warmBaseline(seen1, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen1, time.Hour)
	if ts.count() != 1 {
		t.Fatalf("first poll enqueued %d, want 1", ts.count())
	}

	// A fresh store over the same database stands in for a restart.
	seen2, _ := newSeenStore(db)
	pollOnceNow(t, c, ts, seen2, time.Hour)
	if ts.count() != 1 {
		t.Fatalf("after a restart the same event enqueued a second thought (%d total)", ts.count())
	}
}

// TestInboundRejectsUnservedSubscriptions pins composition-time validation: a
// declaration the binding cannot serve fails Start rather than dropping events
// silently.
func TestInboundRejectsUnservedSubscriptions(t *testing.T) {
	f := newFakeHuly(t)
	base := func() Config {
		return Config{
			URL: f.srv.URL, Workspace: "flintwillowsoftware", Credential: "HULY_TOKEN",
			Env: func(string) string { return "account-token" },
		}
	}
	cases := []struct {
		name string
		subs []Subscription
		want string
	}{
		{"unknown event", []Subscription{{Name: "x", Events: []EventKind{"nope"}}}, "unknown event kind"},
		{"unserved intent", []Subscription{{Name: "x", Events: []EventKind{EventIssueAssigned}, Intent: IntentAttach}}, "not served"},
		{"no name", []Subscription{{Events: []EventKind{EventIssueAssigned}}}, "requires a name"},
		{"duplicate", []Subscription{{Name: "x", Events: []EventKind{EventIssueAssigned}}, {Name: "x", Events: []EventKind{EventIssueAssigned}}}, "duplicate subscription"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			cfg.Subscriptions = tc.subs
			c := New(cfg)
			err := c.Start(context.Background(), connector.Deps{ThoughtSystem: &fakeTS{}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Start = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}

	// Inbound with no thought system is refused: there is nowhere to put work.
	cfg := base()
	cfg.Subscriptions = []Subscription{{Name: "x", Events: []EventKind{EventIssueAssigned}}}
	if err := New(cfg).Start(context.Background(), connector.Deps{}); err == nil {
		t.Fatal("inbound without a thought system must fail")
	}
}

// ── NAVI-564: inbound durability and correctness ────────────────────────

// failTS refuses every enqueue with an ordinary error.
type failTS struct{ fakeTS }

func (f *failTS) Enqueue(*thought.Thought) error { return errors.New("enqueue unavailable") }

// dupTS reports every enqueue as a duplicate, as the queue does when the
// deterministic thought id already exists.
type dupTS struct {
	fakeTS
	calls int
}

func (d *dupTS) Enqueue(t *thought.Thought) error {
	d.calls++
	return fmt.Errorf("huly: %w %s", thought.ErrDuplicateID, t.ID)
}

// countRequests counts recorded find-all requests with the given prefix.
func (f *fakeHuly) countRequests(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// mentionMarkup is a one-paragraph ProseMirror message whose only content is a
// mention node carrying personID.
func mentionMarkup(personID string) string {
	return fmt.Sprintf(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"mention","attrs":{"id":%q}}]}]}`, personID)
}

// mentionComment is a comment document the poll can react to.
func mentionComment(id, author string, createdOn int64, personID string) map[string]any {
	return map[string]any{
		"_id": id, "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": author,
		"createdOn": createdOn, "message": mentionMarkup(personID),
	}
}

// TestInboundCommentsFollowKeysetPaging proves the comment window is read whole.
// Huly's find-all has no offset, so a burst larger than one page must be walked
// by the sort key rather than truncated.
func TestInboundCommentsFollowKeysetPaging(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	const total = 250
	f.comments = make([]map[string]any, 0, total)
	for i := 0; i < total; i++ {
		f.comments = append(f.comments, mentionComment(fmt.Sprintf("cm-%03d", i), "social-9", int64(1000+i), personID))
	}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != total {
		t.Fatalf("enqueued %d thoughts, want %d (a burst larger than one page must not truncate)", got, total)
	}
	if got := f.countRequests("find-all:" + classChatMessage); got < 2 {
		t.Fatalf("the comment window took %d find-all requests, want more than one page", got)
	}
}

// TestInboundAssignedIssuesFollowKeysetPaging proves the pick-up set is read
// whole too: a navi with more assigned issues than one page still sees them all.
func TestInboundAssignedIssuesFollowKeysetPaging(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	const total = 250
	f.issues = make([]map[string]any, 0, total)
	for i := 0; i < total; i++ {
		f.issues = append(f.issues, map[string]any{
			"_id": fmt.Sprintf("issue-%03d", i), "identifier": fmt.Sprintf("NAVI-%d", i),
			"title": "assigned work", "status": "tracker:status:InProgress", "assignee": personID,
			"modifiedOn": int64(1000 + i), "space": "space-1",
		})
	}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, _ := newSeenStore(nil)
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != total {
		t.Fatalf("enqueued %d thoughts, want %d (the assigned set must not truncate)", got, total)
	}
	if got := f.countRequests("find-all:" + classIssue); got < 2 {
		t.Fatalf("the assigned set took %d find-all requests, want more than one page", got)
	}
}

// TestListCommentsSinceFailsLoudlyWhenAPageCannotAdvance proves a window that
// cannot be paged is an error, not a silent truncation: when more comments share
// one createdOn than a page holds, find-all has no offset to reach the rest.
func TestListCommentsSinceFailsLoudlyWhenAPageCannotAdvance(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = make([]map[string]any, 0, commentPageSize+50)
	for i := 0; i < commentPageSize+50; i++ {
		f.comments = append(f.comments, mentionComment(fmt.Sprintf("cm-%03d", i), "social-9", 5000, personID))
	}
	c := inboundClient(t, f, Config{})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	if _, err := cl.listCommentsSince(context.Background(), time.UnixMilli(0)); err == nil {
		t.Fatal("a page that cannot advance the keyset must be an error, not a silent truncation")
	}
}

// TestSeenStoreWatermarkPersists proves the watermark survives a restart: a
// second store over the same DB resumes from it instead of a lookback window.
func TestSeenStoreWatermarkPersists(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	first, err := newSeenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(1_700_000_000_000).UTC()
	first.setWatermark("m", at)
	fallback := at.Add(-time.Hour)
	if got := first.watermark("m", fallback); !got.Equal(at) {
		t.Fatalf("watermark = %v, want %v", got, at)
	}

	second, err := newSeenStore(db) // simulates a restart over the same DB
	if err != nil {
		t.Fatal(err)
	}
	if got := second.watermark("m", fallback); !got.Equal(at) {
		t.Fatalf("watermark did not survive the restart: %v, want %v", got, at)
	}
	if got := second.watermark("other", fallback); !got.Equal(fallback) {
		t.Fatalf("unknown subscription watermark = %v, want the fallback %v", got, fallback)
	}
}

// TestInboundWatermarkAdvancesOnSuccessOnly proves a transient poll failure does
// not move the watermark, so the failed window is re-read rather than dropped.
func TestInboundWatermarkAdvancesOnSuccessOnly(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-1", "social-9", 5000, "6aa2a3038376b1c099c0403d")}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Events: []EventKind{EventIssueMentioned},
	}}})
	clock := time.UnixMilli(10_000)
	c.now = func() time.Time { return clock }
	seen, _ := newSeenStore(nil)
	fallback := clock.Add(-time.Minute)

	f.mu.Lock()
	f.failChatMessages = true
	f.mu.Unlock()
	c.pollOnce(context.Background(), connector.Deps{ThoughtSystem: ts}, seen, time.Minute)
	if got := seen.watermark("m", fallback); !got.Equal(fallback) {
		t.Fatalf("watermark after a failed poll = %v, want %v", got, fallback)
	}

	f.mu.Lock()
	f.failChatMessages = false
	f.mu.Unlock()
	clock = clock.Add(time.Minute)
	c.pollOnce(context.Background(), connector.Deps{ThoughtSystem: ts}, seen, time.Minute)
	if got := seen.watermark("m", fallback); !got.Equal(clock) {
		t.Fatalf("watermark after a successful poll = %v, want %v", got, clock)
	}
}

// TestInboundEnqueueFailureHoldsWatermark proves a failed enqueue is retried
// rather than dropped: the event is not marked seen and the watermark does not
// advance past it.
func TestInboundEnqueueFailureHoldsWatermark(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-1", "social-9", 5000, "6aa2a3038376b1c099c0403d")}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Events: []EventKind{EventIssueMentioned},
	}}})
	clock := time.UnixMilli(10_000)
	c.now = func() time.Time { return clock }
	seen, _ := newSeenStore(nil)
	fallback := clock.Add(-time.Minute)

	c.pollOnce(context.Background(), connector.Deps{ThoughtSystem: &failTS{}}, seen, time.Minute)
	if seen.has("m", "mention:cm-1") {
		t.Fatal("a failed enqueue must not be marked seen")
	}
	if got := seen.watermark("m", fallback); !got.Equal(fallback) {
		t.Fatalf("watermark after a failed enqueue = %v, want %v", got, fallback)
	}

	ts := &fakeTS{}
	c.pollOnce(context.Background(), connector.Deps{ThoughtSystem: ts}, seen, time.Minute)
	if ts.count() != 1 {
		t.Fatalf("retry enqueued %d thoughts, want 1", ts.count())
	}
	if got := seen.watermark("m", fallback); !got.Equal(clock) {
		t.Fatalf("watermark after a successful retry = %v, want %v", got, clock)
	}
}

// TestInboundDuplicateIDIsMarkedSeen is the duplicate-enqueue fix: the queue
// already holds the deterministic thought, so the event is treated as handled
// (marked seen, watermark advanced) instead of retried every poll.
func TestInboundDuplicateIDIsMarkedSeen(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-1", "social-9", 5000, "6aa2a3038376b1c099c0403d")}
	q := &dupTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Events: []EventKind{EventIssueMentioned},
	}}})
	clock := time.UnixMilli(10_000)
	c.now = func() time.Time { return clock }
	seen, _ := newSeenStore(nil)
	fallback := clock.Add(-time.Minute)
	deps := connector.Deps{ThoughtSystem: q}

	c.pollOnce(context.Background(), deps, seen, time.Minute)
	if !seen.has("m", "mention:cm-1") {
		t.Fatal("a duplicate-id enqueue must be treated as already-seen")
	}
	if got := seen.watermark("m", fallback); !got.Equal(clock) {
		t.Fatalf("watermark = %v, want %v (a duplicate must not hold it back)", got, clock)
	}

	c.pollOnce(context.Background(), deps, seen, time.Minute)
	if q.calls != 1 {
		t.Fatalf("Enqueue called %d times, want 1 (the duplicate is not retried)", q.calls)
	}
}

// TestInboundSelfCommentsAreIgnored is the self-filter: a comment the connector's
// own account authored is the navi's egress, not a new stimulus, so it cannot
// loop back — for a mention or as a comment on the navi's own issue.
func TestInboundSelfCommentsAreIgnored(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{
		mentionComment("self", "social-1", 5000, personID),
		mentionComment("other", "social-9", 6000, personID),
	}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	// TWO comments were posted, one authored by the navi itself. Exactly one
	// thought is correct: the self-authored comment is filtered, and the
	// other comment is ONE event (NAVI-585 — it matched both declared kinds,
	// and one stimulus must not spawn two thoughts).
	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (the self comment filtered, the other comment counted once)", got)
	}
	for _, th := range ts.GetThoughts() {
		if strings.Contains(th.ID, "self") {
			t.Errorf("a self-authored comment re-entered as %s", th.ID)
		}
		if th.ID != "huly-m-comment-other" {
			t.Errorf("unexpected thought %s", th.ID)
		}
	}
}

// TestMentionsPersonIgnoresCodeAndQuotes pins the noise half of the mention
// matcher: the person id is a mention only outside code blocks, block quotes,
// and inline code, since Huly resolves a mention from the node carrying the id
// and quoted or code text carries it without being a request.
func TestMentionsPersonIgnoresCodeAndQuotes(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	cases := map[string]struct {
		markup string
		want   bool
	}{
		"plain mention": {mentionMarkup(personID), true},
		"mention in a code block": {fmt.Sprintf(
			`{"type":"doc","content":[{"type":"codeBlock","content":[{"type":"text","text":%q}]}]}`, personID), false},
		"mention in a block quote": {fmt.Sprintf(
			`{"type":"doc","content":[{"type":"blockquote","content":[{"type":"paragraph","content":[{"type":"mention","attrs":{"id":%q}}]}]}]}`, personID), false},
		"id as inline code": {fmt.Sprintf(
			`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":%q,"marks":[{"type":"code"}]}]}]}`, personID), false},
		"mention after a quote": {fmt.Sprintf(
			`{"type":"doc","content":[{"type":"blockquote","content":[{"type":"paragraph","content":[{"type":"text","text":"old"}]}]},{"type":"paragraph","content":[{"type":"mention","attrs":{"id":%q}}]}]}`, personID), true},
		"not JSON falls back": {"hey @navi " + personID, true},
		"another person":      {mentionMarkup("000000000000000000000000"), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := mentionsPerson(tc.markup, personID); got != tc.want {
				t.Errorf("mentionsPerson(%s) = %v, want %v", tc.markup, got, tc.want)
			}
		})
	}
	if mentionsPerson("anything", "") {
		t.Error("an empty person id must not match")
	}
}

// ── priority hints (NAVI-579, ADR 0035 decision 5) ──────────────────────

// TestInboundUnsetHintLandsAtTheDefault is the regression that motivated the
// pointer hint: the subscription declares no priority, and the thought must
// land at the planned-work default — NOT the urgent band, which would cancel
// whatever is running.
func TestInboundUnsetHintLandsAtTheDefault(t *testing.T) {
	f := newFakeHuly(t)
	// The fixture issue carries priority 2 ("high"); strip it so this test
	// exercises the no-signal-at-all path.
	for _, is := range f.issues {
		delete(is, "priority")
	}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
		// Priority deliberately unset.
	}}})
	seen, _ := newSeenStore(nil)
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Priority != connector.DefaultPriority {
		t.Fatalf("unset hint landed at priority %d (effective %d), want the default %d — "+
			"0 would be the urgent band and would cancel running work",
			got.Priority, got.EffectivePriority(), connector.DefaultPriority)
	}
}

// TestInboundIssuePriorityDrivesTheHint: an issue's own priority wins over the
// subscription's hint, so an urgent issue interrupts and an unprioritised event
// falls back (ADR 0035 decision 5).
func TestInboundIssuePriorityDrivesTheHint(t *testing.T) {
	cases := []struct {
		name      string
		issuePrio any // Huly's numeric scale, or nil for absent
		subHint   connector.PriorityHint
		want      int
	}{
		{name: "urgent issue interrupts", issuePrio: 1, want: 0},
		{name: "high issue", issuePrio: 2, want: 1},
		{name: "medium issue", issuePrio: 3, want: 2},
		{name: "low issue", issuePrio: 4, want: 3},
		{name: "no-priority falls back to the sub hint", issuePrio: 0, subHint: connector.PriorityValue(2), want: 2},
		{name: "absent priority falls back to the sub hint", issuePrio: nil, subHint: connector.PriorityValue(1), want: 1},
		{name: "no priority and no hint is the default", issuePrio: 0, want: connector.DefaultPriority},
		{name: "the issue wins over the sub hint", issuePrio: 1, subHint: connector.PriorityValue(3), want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHuly(t)
			for _, is := range f.issues {
				delete(is, "priority")
				if tc.issuePrio != nil {
					is["priority"] = tc.issuePrio
				}
			}
			ts := &fakeTS{}
			c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
				Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
				Priority: tc.subHint,
			}}})
			seen, _ := newSeenStore(nil)
			warmBaseline(seen, "assigned", c.clock())
			pollOnceNow(t, c, ts, seen, time.Hour)

			if ts.count() != 1 {
				t.Fatalf("enqueued %d thoughts, want 1", ts.count())
			}
			got := ts.GetThoughts()[0]
			if got.Priority != tc.want {
				t.Fatalf("priority = %d (effective %d), want %d", got.Priority, got.EffectivePriority(), tc.want)
			}
		})
	}
}

// TestInboundUrgentIssueActuallyPreempts is the end-to-end statement of why the
// hint exists: an urgent issue's thought carries a priority that preempts a
// running lower-priority thought, while an unprioritised one does not.
func TestInboundUrgentIssueActuallyPreempts(t *testing.T) {
	enqueue := func(t *testing.T, issuePrio any, subHint connector.PriorityHint) *thought.Thought {
		t.Helper()
		f := newFakeHuly(t)
		for _, is := range f.issues {
			delete(is, "priority")
			if issuePrio != nil {
				is["priority"] = issuePrio
			}
		}
		ts := &fakeTS{}
		c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
			Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
			Priority: subHint,
		}}})
		seen, _ := newSeenStore(nil)
		warmBaseline(seen, "assigned", c.clock())
		pollOnceNow(t, c, ts, seen, time.Hour)
		if ts.count() != 1 {
			t.Fatalf("enqueued %d thoughts, want 1", ts.count())
		}
		return ts.GetThoughts()[0]
	}

	// A real queue: does the spawned thought preempt a running p1? The victim
	// is p1 rather than something lower so the test is DISCRIMINATING: under
	// strictly-higher-wins (ADR 0035 decision 2) a p3 would legitimately
	// preempt a p5, so a p5 victim could not tell "the default preempts" from
	// "urgent preempts". Only p0 outranks a running p1.
	preempts := func(t *testing.T, spawned *thought.Thought) bool {
		t.Helper()
		q, err := thought.NewQueue(thought.Config{MaxConcurrent: 1, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		running := &thought.Thought{ID: "running", Prompt: "long", Priority: 1, Status: thought.ThoughtPending}
		if err := q.Enqueue(running); err != nil {
			t.Fatal(err)
		}
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("running thought not claimable")
		}
		spawned.Status = thought.ThoughtPending
		if err := q.Enqueue(spawned); err != nil {
			t.Fatal(err)
		}
		victim, err := q.GetThought("running")
		if err != nil {
			t.Fatal(err)
		}
		return victim.PreemptedBy == spawned.ID
	}

	if !preempts(t, enqueue(t, 1, nil)) {
		t.Fatal("an urgent Huly issue must preempt a running lower-priority thought")
	}
	if preempts(t, enqueue(t, 0, nil)) {
		t.Fatal("an unprioritised Huly issue must NOT preempt a running p1 — it is planned work")
	}
	if preempts(t, enqueue(t, nil, nil)) {
		t.Fatal("an unset hint must NOT preempt a running p1 — the default is not the urgent band")
	}
}

// TestSubscriptionPriorityOutOfRangeIsRejected: a declared hint outside the
// queue's scale is a composition error, not a value silently clamped at the
// door.
func TestSubscriptionPriorityOutOfRangeIsRejected(t *testing.T) {
	for _, p := range []int{-1, 11} {
		err := validateSubscription(Subscription{
			Name: "x", Events: []EventKind{EventIssueAssigned},
			Priority: connector.PriorityValue(p),
		}, true)
		if err == nil || !strings.Contains(err.Error(), "0..10") {
			t.Errorf("priority %d: error = %v, want an out-of-range rejection", p, err)
		}
	}
	// A deliberate urgent hint is in range and accepted.
	if err := validateSubscription(Subscription{
		Name: "x", Events: []EventKind{EventIssueAssigned},
		Priority: connector.PriorityValue(0),
	}, true); err != nil {
		t.Fatalf("a deliberate urgent hint must validate: %v", err)
	}
}

// ── NAVI-585: one comment is one event ──────────────────────────────────

// TestInboundOneCommentMatchingTwoKindsSpawnsOneThought is the regression: a
// comment that both mentions the navi AND sits on an issue assigned to it
// matched two declared kinds, and each kind spawned a thought. Both idempotency
// layers are per-kind (dedupe key and deterministic thought id), so neither
// could collapse them.
func TestInboundOneCommentMatchingTwoKindsSpawnsOneThought(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	// The fixture issue IS assigned to the navi, so `mine[issueID]` is true,
	// and the comment mentions the navi — both kinds match.
	f.comments = []map[string]any{mentionComment("both", "social-9", 6000, personID)}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != 1 {
		var ids []string
		for _, th := range ts.GetThoughts() {
			ids = append(ids, th.ID)
		}
		t.Fatalf("enqueued %d thoughts for one comment, want 1: %v", got, ids)
	}
	// The more specific kind survives: a mention is the sharper signal.
	th := ts.GetThoughts()[0]
	if th.Metadata["event"] != string(EventIssueMentioned) {
		t.Fatalf("event = %q, want the more specific %q", th.Metadata["event"], EventIssueMentioned)
	}
}

// TestInboundCommentKindStillFiresAlone: precedence must not suppress a kind
// that is the ONLY match.
func TestInboundCommentKindStillFiresAlone(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	// A comment on the navi's issue that does NOT mention it.
	f.comments = []map[string]any{{
		"_id": "plain", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": 6000, "message": "no mention here, just a comment",
	}}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (a non-mention comment on my issue)", got)
	}
	if th := ts.GetThoughts()[0]; th.Metadata["event"] != string(EventCommentOnMyIssue) {
		t.Fatalf("event = %q, want %q", th.Metadata["event"], EventCommentOnMyIssue)
	}
}

// TestInboundMentionKindStillFiresAlone: a mention on an issue that is NOT the
// navi's still fires the mention kind.
func TestInboundMentionKindStillFiresAlone(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	cm := mentionComment("elsewhere", "social-9", 6000, personID)
	cm["attachedTo"] = "some-other-issue" // not the navi's
	f.comments = []map[string]any{cm}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (a mention elsewhere)", got)
	}
	if th := ts.GetThoughts()[0]; th.Metadata["event"] != string(EventIssueMentioned) {
		t.Fatalf("event = %q, want %q", th.Metadata["event"], EventIssueMentioned)
	}
}

// TestInboundTwoCommentsStillSpawnTwoThoughts: the fix must not over-collapse.
// Two DIFFERENT comments are two stimuli.
func TestInboundTwoCommentsStillSpawnTwoThoughts(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{
		mentionComment("first", "social-9", 6000, personID),
		mentionComment("second", "social-9", 7000, personID),
	}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != 2 {
		var ids []string
		for _, th := range ts.GetThoughts() {
			ids = append(ids, th.ID)
		}
		t.Fatalf("enqueued %d thoughts for two comments, want 2: %v", got, ids)
	}
}

// TestInboundCommentThoughtIDIsKindIndependent pins the second backstop: a
// comment-derived thought is keyed on the COMMENT, so even if two events for
// one comment ever reached the enqueue path the second would collide on the
// queue rather than spawning a thought.
func TestInboundCommentThoughtIDIsKindIndependent(t *testing.T) {
	cm := map[string]any{"_id": "abc", "attachedTo": "issue-1", "createdBy": "x", "message": "m"}
	mention := commentEvent(EventIssueMentioned, cm, "m", "x", "", commentIssueRef{})
	comment := commentEvent(EventCommentOnMyIssue, cm, "m", "x", "", commentIssueRef{})

	if thoughtID("s", mention) != thoughtID("s", comment) {
		t.Fatalf("the two comment kinds produce different thought ids (%q vs %q), so the id backstop cannot collapse them",
			thoughtID("s", mention), thoughtID("s", comment))
	}
	if got := thoughtID("s", mention); got != "huly-s-comment-abc" {
		t.Fatalf("comment thought id = %q, want huly-s-comment-abc", got)
	}
	// Issue-derived kinds KEEP the kind, because one issue legitimately
	// produces several distinct events (assigned, then a status change).
	assigned := inboundEvent{Kind: EventIssueAssigned, ID: "i1", IssueID: "i1"}
	status := inboundEvent{Kind: EventIssueStatusChanged, ID: "i1:done", IssueID: "i1"}
	if thoughtID("s", assigned) == thoughtID("s", status) {
		t.Fatal("issue-derived kinds must keep distinct thought ids")
	}
}

// TestInboundDuplicateCommentIDIsCollapsedByTheQueueBackstop: the id backstop
// is independent of the precedence rule. If two comment-derived events for one
// comment ever reach the enqueue path, the second collides on the queue (the
// deterministic id is the same) and is reported as a duplicate rather than
// spawning a second thought — the belt to precedence's braces.
//
// It drives a REAL queue, because the guarantee is the queue's duplicate-id
// path: the fake thought system the other tests use appends blindly and could
// not exercise it.
func TestInboundDuplicateCommentIDIsCollapsedByTheQueueBackstop(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("dup", "social-9", 6000, personID)}

	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 2, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned, EventCommentOnMyIssue},
	}}})

	cm := f.comments[0]
	mention := commentEvent(EventIssueMentioned, cm, "m", "social-9", "", commentIssueRef{})
	comment := commentEvent(EventCommentOnMyIssue, cm, "m", "social-9", "", commentIssueRef{})
	deps := connector.Deps{ThoughtSystem: q}

	if err := c.enqueueEvent(context.Background(), deps, c.cfg.Subscriptions[0], mention, c.clock()); err != nil {
		t.Fatal(err)
	}
	// The same comment described by the other kind: the id must collide.
	err = c.enqueueEvent(context.Background(), deps, c.cfg.Subscriptions[0], comment, c.clock())
	if !errors.Is(err, thought.ErrDuplicateID) {
		t.Fatalf("second event for the same comment returned %v, want ErrDuplicateID", err)
	}
	if got := len(q.GetThoughts()); got != 1 {
		t.Fatalf("queued %d thoughts, want 1 (the id backstop collapsed them)", got)
	}
}

// ── NAVI-717: a comment-derived event names the issue it sits on ────────

// TestInboundCommentEventCarriesTheIssueIdentifier is NAVI-717's acceptance
// case for a mention: a comment whose markup names the navi AND sits on an issue
// the poll holds is emitted with the issue's identifier, title, and status —
// reachable both from the thought's metadata and from its default prompt, so a
// reader never has to be told the raw issue document id.
func TestInboundCommentEventCarriesTheIssueIdentifier(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-id", "social-9", 6000, personID)}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI", Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["identifier"] != "NAVI-408" {
		t.Errorf("metadata identifier = %q, want NAVI-408", got.Metadata["identifier"])
	}
	for _, want := range []string{"issue: NAVI-408", "title: Huly connector", "status: tracker:status:InProgress"} {
		if !strings.Contains(got.Context, want) {
			t.Errorf("context = %q, want it to carry %q", got.Context, want)
		}
	}
	if !strings.Contains(got.Prompt, "NAVI-408") {
		t.Errorf("prompt = %q, want the issue identifier", got.Prompt)
	}
	if strings.Contains(got.Prompt, "6acd168268c57585aac3fa3f") {
		t.Errorf("prompt = %q, want the identifier rather than the raw issue document id", got.Prompt)
	}
}

// TestInboundCommentOnMyIssueEventCarriesTheIssueIdentifier is the same for the
// weaker comment-on-my-issue kind: it too names the issue it sits on.
func TestInboundCommentOnMyIssueEventCarriesTheIssueIdentifier(t *testing.T) {
	f := newFakeHuly(t)
	f.comments = []map[string]any{{
		"_id": "cm-plain", "attachedTo": "6acd168268c57585aac3fa3f", "createdBy": "social-9",
		"createdOn": int64(6000), "message": "no mention here, just a comment",
	}}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "c", Project: "NAVI", Events: []EventKind{EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["identifier"] != "NAVI-408" {
		t.Errorf("metadata identifier = %q, want NAVI-408", got.Metadata["identifier"])
	}
	if !strings.Contains(got.Prompt, "NAVI-408") {
		t.Errorf("prompt = %q, want the issue identifier", got.Prompt)
	}
}

// TestInboundCommentEventOnAnUnknownIssueDegrades pins the required degradation
// (NAVI-717): a comment that sits on an issue the poll did NOT hold — a mention
// on someone else's issue — is still emitted, WITHOUT the issue identity, and
// the poll still succeeds. It must not pay a per-comment lookup to resolve it:
// the poll's issue reads stay the single listAssignedIssues call.
func TestInboundCommentEventOnAnUnknownIssueDegrades(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	cm := mentionComment("elsewhere", "social-9", 6000, personID)
	cm["attachedTo"] = "some-other-issue" // not in the poll's assigned set
	f.comments = []map[string]any{cm}

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI", Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (a mention elsewhere is never dropped)", ts.count())
	}
	got := ts.GetThoughts()[0]
	if id, ok := got.Metadata["identifier"]; ok {
		t.Errorf("metadata identifier = %q, want it absent when the issue cannot be resolved", id)
	}
	if !strings.Contains(got.Prompt, "some-other-issue") {
		t.Errorf("prompt = %q, want the raw issue id as the fallback name", got.Prompt)
	}
	if n := f.countRequests("find-all:" + classIssue); n != 1 {
		t.Errorf("issue find-all requests = %d, want exactly 1 (the assigned-set read; no per-comment lookup)", n)
	}
}

// TestCommentEventIssueRef pins the projection unit: a resolved ref fills the
// issue identity, and the ZERO ref leaves it empty while the event stays keyed
// on the COMMENT's own id (NAVI-585).
func TestCommentEventIssueRef(t *testing.T) {
	cm := map[string]any{"_id": "abc", "attachedTo": "issue-1", "createdBy": "x", "message": "m"}

	withRef := commentEvent(EventIssueMentioned, cm, "m", "x", "", commentIssueRef{
		Identifier: "NAVI-1", Title: "A title", Status: "tracker:status:InProgress",
	})
	if withRef.Identifier != "NAVI-1" || withRef.Title != "A title" || withRef.Status != "tracker:status:InProgress" {
		t.Errorf("resolved ref = {%q %q %q}, want the three fields set",
			withRef.Identifier, withRef.Title, withRef.Status)
	}
	if withRef.ID != "abc" {
		t.Errorf("event id = %q, want the comment's own id", withRef.ID)
	}

	zero := commentEvent(EventIssueMentioned, cm, "m", "x", "", commentIssueRef{})
	if zero.Identifier != "" || zero.Title != "" || zero.Status != "" {
		t.Errorf("zero ref = {%q %q %q}, want the issue identity empty", zero.Identifier, zero.Title, zero.Status)
	}
	if zero.ID != "abc" || zero.IssueID != "issue-1" {
		t.Errorf("zero ref event = {%q %q}, want the comment id and the raw attachedTo kept", zero.ID, zero.IssueID)
	}
}

// TestInboundDescriptionReadFailureStillEmitsTheEvent pins the degradation the
// review asked for: when the collaborator refuses to serve an issue's
// description, the assignment is still one thought — a notification is never
// lost for a missing description — its context carries no description text, and
// the failure is logged rather than swallowed. The loss would otherwise be
// permanent and silent: Body is baked in at enqueue time and the event is
// marked seen.
func TestInboundDescriptionReadFailureStillEmitsTheEvent(t *testing.T) {
	f := newFakeHuly(t)
	withDescription(f, "ref-1", markupParagraphs("A description that cannot be read."))
	f.failCollaborator = true
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	var logged strings.Builder
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNowLog(t, c, ts, seen, time.Hour, &logged)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1: a failed description read must not drop the event", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventIssueAssigned) {
		t.Errorf("event = %q, want issue_assigned", got.Metadata["event"])
	}
	if !strings.Contains(got.Context, "NAVI-408") {
		t.Errorf("context = %q, want the issue lines even without a description", got.Context)
	}
	if strings.Contains(got.Context, "A description that cannot be read.") {
		t.Errorf("context = %q, want no description text when the read failed", got.Context)
	}
	if !strings.Contains(logged.String(), "issue description unavailable") {
		t.Errorf("log = %q, want a line about the unavailable description", logged.String())
	}
}

// TestInboundCommentOnlySubscriptionFetchesNoDescription pins the gating: a
// subscription that declares only the comment kind never pays a collaborator
// RPC for a first-sighting issue, because pollOnce's kind filter would drop that
// event anyway. The description is seeded, so an ungated fetch would show up.
func TestInboundCommentOnlySubscriptionFetchesNoDescription(t *testing.T) {
	f := newFakeHuly(t)
	withDescription(f, "ref-1", markupParagraphs("A description nobody asked for."))
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "c", Project: "NAVI", Events: []EventKind{EventCommentOnMyIssue},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	// A baseline, so this poll takes the FIRST-SIGHTING path and actually
	// reaches the description fetch: on a cold start the seed branch returns
	// before readIssueDescription, and collabCalls == 0 would hold even with
	// the declares gate removed (the test would be vacuous).
	warmBaseline(seen, "c", time.Now().UTC())
	pollOnceNow(t, c, ts, seen, time.Hour)

	if calls := collabCalls(f); len(calls) != 0 {
		t.Errorf("collaborator calls = %v, want none for a comment-only subscription", calls)
	}
}

// addDoneStatus gives the fake the status a test is about to write: the fake's
// project has only Backlog and In Progress, and issueUpdate resolves a status
// name against that list.
func addDoneStatus(f *fakeHuly) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, map[string]any{
		"_id": "tracker:status:Done", "name": "Done", "category": "task:statusCategory:Completed",
	})
}

// addFakeStatus gives the fake a status a test is about to write by name: the
// fake's project ships only Backlog and In Progress, and issueUpdate resolves a
// status name against that list, so any other status must be added first.
func addFakeStatus(f *fakeHuly, id, name, category string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, map[string]any{
		"_id": id, "name": name, "category": category,
	})
	// The status is added to the workspace AND to the Issue task type, which is
	// the type the fake's issue has: statusRefFor scopes a name to the target
	// issue's own task type (NAVI-628), so a status a test writes by name must
	// be one the Issue type declares or the write is refused.
	for _, tt := range f.taskTypes {
		if stringField(tt, "_id") == taskTypeIssueID {
			list, _ := tt["statuses"].([]any)
			tt["statuses"] = append(list, id)
		}
	}
}

// setFakeIssueStatus moves the fake's issue to a status the way the server would
// apply a transaction. serveTx only records transactions, it does not apply
// them, so a test that follows an egress write must mutate the document itself.
func setFakeIssueStatus(f *fakeHuly, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[0]["status"] = status
}

// warmBaseline warms BOTH halves of the warm path for a test whose poll must
// see a subscription that is already seeded: it records the baseline STATUS row
// (so a later change reads as a transition) and it records the EXPLICIT
// per-subscription marker (so pollSubscription does not treat the store as a
// cold start and seed silently). The two cold-start tests deliberately do NOT
// use it: they need the marker absent.
func warmBaseline(seen *seenStore, sub string, at time.Time) {
	seen.setStatus("NAVI-000-baseline", "tracker:status:Backlog", at)
	if err := seen.recordBaselineSeeded(sub, at); err != nil {
		panic(err)
	}
}

// statusChangeThoughts counts the queued thoughts that were a status change.
func statusChangeThoughts(ts *fakeTS) int {
	n := 0
	for _, got := range ts.GetThoughts() {
		if got.Metadata["event"] == string(EventIssueStatusChanged) {
			n++
		}
	}
	return n
}

// TestInboundSuppressesOwnStatusWriteEcho is NAVI-692's acceptance case: a
// status the navi wrote through its own egress tool must not come back as a
// thought. The write is recorded, the next poll reports exactly that status, and
// no status-change thought is enqueued for it.
func TestInboundSuppressesOwnStatusWriteEcho(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	// Re-run Start's wiring path on the client `inboundClient` already published,
	// fetched above with c.live.Get(): startWired builds the store over that
	// client and installs the fixed clock and the self-write wiring.
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Backlog",
	}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)

	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts, want 1: the navi's own status write came back as a thought", got)
	}
	if got := statusChangeThoughts(ts); got != 0 {
		t.Fatalf("enqueued %d status-change thoughts, want 0", got)
	}
}

// TestInboundSuppressesChainedSelfWriteEcho is NAVI-692's blocker-1 regression:
// TWO self-writes inside ONE poll interval must not come back as a thought. The
// poll compares (last baseline, status now), so the record has to carry the
// BASELINE as its `from` endpoint, not the fresh read the second write sees. A
// record taken from the fresh read keeps only the last pair (InProgress, Done)
// and the poll's (Backlog, Done) comparison misses, emitting the navi's own echo.
func TestInboundSuppressesChainedSelfWriteEcho(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// The fake ships the issue at In Progress; start it at Backlog so the chain
	// below has a distinct baseline to record.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	// addFakeStatus gives the fake an In Review status to resolve. serveTx only records
	// transactions, so each write is mirrored into the document the way the
	// server would apply it -- otherwise the second write's fresh read would read
	// the same status as the first and the test would pin nothing.
	addFakeStatus(f, "tracker:status:InReview", "In Review", "task:statusCategory:Active")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "In Progress",
	}); err != nil {
		t.Fatalf("first issueUpdate: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:InProgress")
	// NO poll between the two writes: the whole point is that both land inside one
	// interval. The second write's transition is recorded against the baseline,
	// not against the In Progress status the fresh read reports.
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "In Review",
	}); err != nil {
		t.Fatalf("second issueUpdate: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:InReview")

	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts, want 1: a chained self-write came back as a thought", got)
	}
	if got := statusChangeThoughts(ts); got != 0 {
		t.Fatalf("enqueued %d status-change thoughts, want 0 for the navi's own chained writes", got)
	}
}

// TestInboundSuppressesOwnEchoOnlyOnce is NAVI-692's consume-once regression: the
// record explains one poll. A later real change to the same issue, even one that
// returns to the status the navi wrote, still enqueues its thought.
func TestInboundSuppressesOwnEchoOnlyOnce(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline

	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Backlog",
	}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval) // the echo: suppressed
	if got := ts.count(); got != 1 {
		t.Fatalf("the own-write poll enqueued %d thoughts, want 1", got)
	}

	// A real change on the same issue afterwards is someone else's and must emit.
	setFakeIssueStatus(f, "tracker:status:InProgress")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2: a real change after a suppressed echo was dropped", got)
	}

	// And back to the status the navi wrote: the record was consumed, so this is
	// a new change, not a second echo.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 3 {
		t.Fatalf("enqueued %d thoughts, want 3: the consumed self-write suppressed a later real change", got)
	}
	if got := statusChangeThoughts(ts); got != 2 {
		t.Fatalf("enqueued %d status-change thoughts, want 2", got)
	}
}

// TestInboundSelfStatusPersistsAcrossRestart pins the persisted half of the
// suppression: the record lives in the seen store's database, so a poll running
// under a fresh store still recognizes the write as the navi's own.
func TestInboundSelfStatusPersistsAcrossRestart(t *testing.T) {
	f := newFakeHuly(t)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	// Point the connector at the database before wiring: startWired reads
	// c.stateDB, so this is the store the test's polls will share.
	c.stateDB = db
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen1, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}
	// A warm baseline: this poll must take the ordinary status-change path
	// (consumeSelfTransition -> suppress the echo), not the cold-start seed
	// branch and not the terminal-status no-op branch — either of those would
	// leave the test passing even with self-write suppression disabled.
	warmBaseline(seen1, "s", time.Now().UTC())
	pollOnceNow(t, c, ts, seen1, interval) // assignment baseline

	addFakeStatus(f, "tracker:status:InReview", "In Review", "task:statusCategory:Active")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "In Review",
	}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}

	// A fresh store over the same database stands in for a restart, and the new
	// client's suppression reads the record the old one wrote.
	cl2 := newClient(c.cfg)
	// The second store stands in for a restart; the poll goroutine is
	// deliberately not launched, as above.
	seen2, interval2, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl2)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:InReview")
	pollOnceNow(t, c, ts, seen2, interval2)

	if got := statusChangeThoughts(ts); got != 0 {
		t.Fatalf("after a restart the recorded write came back as %d thoughts, want 0", got)
	}
}

// TestInboundEmitsReturnToAStatusAfterAStaleSelfWriteRecordWasInvalidated is
// NAVI-692's stale-record regression: a record for the navi's own A->B write
// must not outlive an observation that the issue actually moved elsewhere
// first. The navi writes A->B; before that echo is polled the issue is seen at
// a third status C, so the (A,B) record explains nothing and must be
// invalidated; the issue then returns to B inside the window, and THAT change
// is someone else's and must be enqueued. Under the pre-rework code the stale
// record matched on status alone, so the last poll was suppressed.
func TestInboundEmitsReturnToAStatusAfterAStaleSelfWriteRecordWasInvalidated(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	// startWired gives the client the connector's clock (client.now = c.clock),
	// so this test's 1970 poll clock also stamps the self-write record; a
	// wall-clock stamp would make the record's age negative against the poll
	// clock and fail the assertion below for the wrong reason.
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // baseline: In Progress
	if got := ts.count(); got != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", got)
	}

	addFakeStatus(f, "tracker:status:InReview", "In Review", "task:statusCategory:Active")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "In Review",
	}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}

	// The human moves the issue somewhere else entirely before the navi's echo
	// is ever polled. That observation invalidates the (In Progress->Done)
	// record: whatever it explained, it was not this change.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 2 {
		t.Fatalf("the human change left %d thoughts in total, want 2", got)
	}

	// Back to the status the navi had written, inside the window. The record is
	// gone, so this is a real change and must be enqueued.
	setFakeIssueStatus(f, "tracker:status:InReview")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 3 {
		t.Fatalf("enqueued %d thoughts, want 3: a stale self-write record suppressed a later real change", got)
	}
	if got := statusChangeThoughts(ts); got != 2 {
		t.Fatalf("enqueued %d status-change thoughts, want 2", got)
	}
}

// TestSelfWriteFreshBoundsTheWindow pins the freshness rule a self-write record
// is trusted under: 0 <= age < window. A negative age means the two clocks
// disagree (a record stamped ahead of the connector clock is a mis-wired clock,
// never a match), and a record at or past the window must not suppress a change
// it cannot explain (NAVI-692).
func TestSelfWriteFreshBoundsTheWindow(t *testing.T) {
	now := time.UnixMilli(10_000)
	window := time.Hour
	cases := []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"written ahead of the clock is never fresh", -time.Second, false},
		{"written at the same instant", 0, true},
		{"just inside the window", window - time.Second, true},
		{"exactly at the window", window, false},
		{"past the window", window + time.Second, false},
	}
	for _, tc := range cases {
		at := now.Add(-tc.age)
		if got := selfWriteFresh(at, now, window); got != tc.want {
			t.Errorf("%s (age %v): selfWriteFresh = %v, want %v", tc.name, tc.age, got, tc.want)
		}
	}
}

// TestInboundExpiredSelfWriteRecordDoesNotSuppress is the store-level half of
// the freshness rule: a record whose `at` is already outside the window cannot
// explain a polled change, so the change IS enqueued rather than swallowed. It
// relies on the in-memory branch of consumeSelfTransition, which DELETES the
// entry before it tests freshness — so the record is gone even when it is not
// fresh, and the fail direction is toward EMITTING (a duplicate thought, never
// a lost event) (NAVI-692).
func TestInboundExpiredSelfWriteRecordDoesNotSuppress(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce, and pollLoop
	// polls immediately, so a launched goroutine would race these polls.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	// A record left behind by a write the poll never saw, already outside the
	// window. It cannot explain the change below, so it must not suppress it.
	// It is keyed by the Huly _id, not by the display identifier: the poll looks the
	// record up by _id, so a record keyed "NAVI-408" would never be consulted and
	// the test would pass vacuously.
	// The MEM branch of consumeSelfTransition deletes the entry BEFORE it tests
	// freshness, so the stale record is gone whether or not it looked fresh.
	at := c.clock().Add(-3 * time.Hour)
	if err := seen.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:InProgress", "tracker:status:Backlog", at); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)

	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2: an expired self-write record suppressed a change it could not explain", got)
	}
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1", got)
	}
}

// TestInboundInvalidatesStaleSelfWriteRecordInDBStore pins the DELETE the
// database branch of the self-write suppression must run: a record that cannot
// explain the polled change is invalidated, not left behind to suppress a later
// one (NAVI-692). It is the DB-store twin of
// TestInboundEmitsReturnToAStatusAfterAStaleSelfWriteRecordWasInvalidated, and
// the test that fails if the scoped DELETE (selfWriteDeleteScoped) is
// dropped.
func TestInboundInvalidatesStaleSelfWriteRecordInDBStore(t *testing.T) {
	f := newFakeHuly(t)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	// Point the connector at the database before wiring: startWired reads
	// c.stateDB, so this is the store the poll below will use.
	c.stateDB = db
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// A record for a write that does not explain the change the poll will see:
	// recorded In Progress->In Review, while the poll sees In Progress->Backlog.
	// Keyed by the Huly _id, not the display identifier: the egress path records the self-write by _id and the poll consumes it by _id, so the record is only addressable under that key.
	if err := cl.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:InProgress", "tracker:status:InReview"); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline: In Progress
	if got := ts.count(); got != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", got)
	}

	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)

	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2: a stale record suppressed a real change", got)
	}
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1", got)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 0)
}

// TestInboundInvalidatesSelfWriteRecordOnUnchangedPoll is NAVI-692's
// option-(a) regression: a self-write record must not be trusted on age alone.
// The navi records an In Progress->Done write, but the next poll sees the issue
// still at In Progress, so the record explains nothing and the poll's else
// branch must invalidate it; the poll itself emits nothing, because nothing
// changed. A human then moves the issue In Progress->Done inside the same
// window, and THAT change must be enqueued: a record whose echo never arrived
// must not survive to suppress a later real change to the same status.
func TestInboundInvalidatesSelfWriteRecordOnUnchangedPoll(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	// startWired gives the client the connector's clock (client.now = c.clock),
	// so this test's fixed poll clock also stamps the self-write record and the
	// record is fresh by construction rather than by wall clock.
	c.cfg.PollInterval = time.Hour
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// Keyed by the Huly _id, not the display identifier: the egress path records
	// the self-write by _id and the poll consumes it by _id.
	if err := cl.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:InProgress", "tracker:status:Backlog"); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // baseline: In Progress
	if got := ts.count(); got != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", got)
	}

	// The issue did not move, so the recorded write's echo never arrived. The
	// poll must take the unchanged-status branch and drop the record there.
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 1 {
		t.Fatalf("the unchanged poll left %d thoughts in total, want 1", got)
	}
	if got := statusChangeThoughts(ts); got != 0 {
		t.Fatalf("the unchanged poll enqueued %d status-change thoughts, want 0", got)
	}
	seen.mu.Lock()
	_, stillRecorded := seen.selfWrites["6acd168268c57585aac3fa3f"]
	seen.mu.Unlock()
	if stillRecorded {
		t.Fatal("the self-write record survived a poll that saw no change, want it invalidated")
	}

	// A real change to the same status, inside the window: with the record gone
	// this is nobody's echo and must be enqueued.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2: a stale self-write record suppressed a later real change", got)
	}
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1", got)
	}
}

// TestInboundInvalidatesSelfWriteRecordOnUnchangedPollInDBStore is the
// database-store twin of the test above: the same unchanged poll must DELETE
// the row (invalidateSelfStatus' scoped DELETE), so that the human change that
// follows is emitted rather than suppressed. It is the test that fails if the
// else branch's invalidation is dropped.
func TestInboundInvalidatesSelfWriteRecordOnUnchangedPollInDBStore(t *testing.T) {
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	// Point the connector at the database before wiring: startWired reads
	// c.stateDB, so this is the store the poll below will use.
	c.stateDB = db
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	if err := cl.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:InProgress", "tracker:status:Backlog"); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 1)

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // baseline: In Progress
	if got := ts.count(); got != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", got)
	}

	pollOnceNow(t, c, ts, seen, interval) // unchanged: the record cannot explain it
	if got := ts.count(); got != 1 {
		t.Fatalf("the unchanged poll left %d thoughts in total, want 1", got)
	}
	if got := statusChangeThoughts(ts); got != 0 {
		t.Fatalf("the unchanged poll enqueued %d status-change thoughts, want 0", got)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 0)

	setFakeIssueStatus(f, "tracker:status:Backlog")
	pollOnceNow(t, c, ts, seen, interval)
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2: a stale self-write record suppressed a later real change", got)
	}
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1", got)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 0)
}

// TestInboundInvalidatesSelfWriteRecordOnFromEndpointMismatch pins the same
// DELETE for the other half of the match: the record's `to` endpoint is right
// but its `from` endpoint is not, so it cannot explain the polled change and
// must not survive (NAVI-692).
func TestInboundInvalidatesSelfWriteRecordOnFromEndpointMismatch(t *testing.T) {
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	c.stateDB = db
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// Keyed by the Huly _id for the same reason as above: the poll addresses the record by _id, so a record written under the identifier would never match.
	if err := cl.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:Backlog", "tracker:status:InReview"); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // baseline: In Progress
	setFakeIssueStatus(f, "tracker:status:InReview")
	pollOnceNow(t, c, ts, seen, interval) // polled change: In Progress->Done

	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1", got)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 0)
}

// TestInboundExpiredSelfWriteRecordInDBStoreDoesNotSuppress pins the freshness
// half in the database branch: a record whose endpoints MATCH the polled change
// but whose age is past the window cannot explain it, so it is invalidated and
// the change is enqueued (NAVI-692).
func TestInboundExpiredSelfWriteRecordInDBStoreDoesNotSuppress(t *testing.T) {
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	c.stateDB = db
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour // window = max(2*1h, 5m) = 2h
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// Stamped three hours before the poll's fixed clock: past the two-hour
	// window, so not fresh.
	// Keyed by the Huly _id for the same reason as above: the poll addresses the record by _id, so a record written under the identifier would never match.
	if err := seen.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:InProgress", "tracker:status:InReview",
		c.clock().Add(-3*time.Hour)); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // baseline: In Progress
	setFakeIssueStatus(f, "tracker:status:InReview")
	pollOnceNow(t, c, ts, seen, interval) // polled change: In Progress->Done

	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1: an expired record suppressed a real change", got)
	}
	assertSelfWriteRows(t, db, "6acd168268c57585aac3fa3f", 0)
}

// TestSelfWriteDeleteIsColumnScoped pins the SHAPE of the invalidating DELETE
// directly. There is no hook for the true read-then-delete interleave inside one
// consumeSelfTransition call, so this test pins what CAN be pinned: the DELETE
// addresses the row by all four columns it read, so a row rewritten between the
// read and the delete (recordSelfStatus upserts ON CONFLICT(issue_id)) carries
// different values and is left alone. A delete by issue_id alone would take it.
// Both scoped-DELETE sites run selfWriteDeleteScoped (the mismatch/stale site
// and the match site); this pins the statement they share.
func TestSelfWriteDeleteIsColumnScoped(t *testing.T) {
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)

	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	c.stateDB = db
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour
	_, _, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}
	if err := cl.recordSelfStatus("NAVI-408", "tracker:status:InProgress", "tracker:status:Done"); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}

	// Wrong values: a row rewritten by a later self-write would carry these, and
	// the delete must not take the row we did not read.
	if _, err := db.Exec(selfWriteDeleteScoped, "NAVI-408", "tracker:status:Backlog", "tracker:status:Backlog", "1970-01-01T00:00:11Z"); err != nil {
		t.Fatalf("exec scoped delete: %v", err)
	}
	assertSelfWriteRows(t, db, "NAVI-408", 1)

	// The exact values recordSelfStatus stored: the fixed clock is
	// time.UnixMilli(10_000), stored as UTC RFC3339Nano.
	if _, err := db.Exec(selfWriteDeleteScoped, "NAVI-408", "tracker:status:InProgress", "tracker:status:Done", "1970-01-01T00:00:10Z"); err != nil {
		t.Fatalf("exec scoped delete: %v", err)
	}
	assertSelfWriteRows(t, db, "NAVI-408", 0)
}

// TestStartEgressOnlyCreatesNoInboundState pins the ADR 0023 gate: a connector
// with no subscriptions wires NO inbound half, so Start creates no state tables,
// logs no in-memory warning, and leaves the client's self-write hooks as the
// documented no-ops (NAVI-692).
func TestStartEgressOnlyCreatesNoInboundState(t *testing.T) {
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)

	var logged strings.Builder
	c := inboundClient(t, f, Config{}) // no subscriptions: egress only
	c.stateDB = db
	if err := c.Start(context.Background(), connector.Deps{
		ThoughtSystem: &fakeTS{},
		Log:           slog.New(slog.NewTextHandler(&logged, nil)),
	}); err != nil {
		t.Fatalf("Start on an egress-only connector: %v", err)
	}
	defer c.Stop()

	for _, table := range []string{"huly_self_status_written", "huly_seen_events", "huly_issue_status", "huly_poll_watermark"} {
		if tableExists(t, db, table) {
			t.Errorf("table %q exists after an egress-only Start, want none: wireInbound must not run", table)
		}
	}
	if strings.Contains(logged.String(), "in-memory only") {
		t.Errorf("egress-only Start logged the inbound in-memory warning: %s", logged.String())
	}

	// An egress write after Start records nothing: client.selfStatus is nil, so
	// recordSelfStatus is the documented no-op (client.go:109-113).
	cl, _ := c.live.Get()
	if _, err := cl.issueUpdate(context.Background(), map[string]any{"issue": "NAVI-408", "status": "Backlog"}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}
	if tableExists(t, db, "huly_self_status_written") {
		t.Error("an egress write created huly_self_status_written, want no table")
	}
}

// newMemoryStateDB opens the repo's pure-Go SQLite driver as an in-memory state
// store, single-connection so every poll in a test sees the same database.
func newMemoryStateDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// assertSelfWriteRows fails the test unless the self-write table holds exactly
// want rows for issueID.
func assertSelfWriteRows(t *testing.T, db *sql.DB, issueID string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(`SELECT COUNT(*) FROM huly_self_status_written WHERE issue_id = ?`, issueID).Scan(&got); err != nil {
		t.Fatalf("count self-write rows: %v", err)
	}
	if got != want {
		t.Fatalf("self-write rows for %s = %d, want %d", issueID, got, want)
	}
}

// tableExists reports whether the database has a table of that name.
func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	return n > 0
}

// TestInboundEmitsHumanChangeBeforeOwnWrite is NAVI-692 review-round-4 blocker 2:
// a HUMAN status move that the poll has not yet observed must not be swallowed
// by the navi's own later write. The navi writes In Progress -> Done without a
// poll in between, so the poll's baseline is still Backlog while the fresh read
// (and the transition actually written) is In Progress -> Done. Recording the
// write against the stale baseline (Backlog -> Done) makes the poll's
// (Backlog, Done) comparison match and drop the human's move; the record must
// instead carry the fresh read, so the poll emits the human change.
func TestInboundEmitsHumanChangeBeforeOwnWrite(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT launched:
	// this test needs the fixed clock and a synchronous pollOnce.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// The fake ships the issue at In Progress; start it at Backlog so the poll's
	// baseline is a distinct status from the one the navi is about to write.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	// A HUMAN moves the issue Backlog -> In Progress, and NO poll observes it
	// before the navi's own write.
	setFakeIssueStatus(f, "tracker:status:InProgress")
	addFakeStatus(f, "tracker:status:InReview", "In Review", "task:statusCategory:Active")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "In Review",
	}); err != nil {
		t.Fatalf("issueUpdate: %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:InReview")

	pollOnceNow(t, c, ts, seen, interval)
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1: the human's move was swallowed by a stale self-write baseline", got)
	}
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2 (assignment baseline + the human change)", got)
	}
}

// TestInboundEmitsHumanChangeBeforeChainedSelfWrite is NAVI-692 review-round-5:
// the same suppression must not survive a CHAINED second self-write. A human
// moves Backlog -> In Progress and no poll observes it; the navi then writes
// In Progress -> Done and, before any poll, Done -> Cancelled. The second write
// sees a pending record (In Progress, Done) whose `to` already equals the fresh
// read, so a destination-only check re-adopts the stale Backlog baseline and
// records (Backlog, Cancelled) -- which the next poll matches and drops. The
// record must instead carry the fresh read, so the poll emits the human's move
// and the chain does not match.
func TestInboundEmitsHumanChangeBeforeChainedSelfWrite(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	// Start's own wiring path, with the poll goroutine deliberately NOT
	// launched: this test needs the fixed clock and a synchronous pollOnce.
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	// The fake ships the issue at In Progress; start it at Backlog so the poll's
	// baseline is distinct from every status the navi is about to write.
	setFakeIssueStatus(f, "tracker:status:Backlog")
	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	addFakeStatus(f, "tracker:status:Done", "Done", "task:statusCategory:Completed")
	addFakeStatus(f, "tracker:status:Cancelled", "Cancelled", "task:statusCategory:Canceled")

	// A HUMAN moves the issue Backlog -> In Progress, and NO poll observes it
	// before the navi's own writes.
	setFakeIssueStatus(f, "tracker:status:InProgress")

	// First self-write, In Progress -> Done: no pending record yet, so it
	// records against the fresh read.
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Done",
	}); err != nil {
		t.Fatalf("issueUpdate (first): %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Done")

	// Second self-write, still with no poll in between: Done -> Cancelled. The
	// pending record's `to` now equals the fresh read, but its `from` is the
	// human's In Progress rather than the poll's Backlog baseline, so it cannot
	// explain this step.
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Cancelled",
	}); err != nil {
		t.Fatalf("issueUpdate (second): %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Cancelled")

	pollOnceNow(t, c, ts, seen, interval)
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1: the human's move was swallowed by a re-adopted stale baseline", got)
	}
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2 (assignment baseline + the human change)", got)
	}
}

// TestInboundEmitsHumanChangeBeforeChainedSelfWriteInDBStore is the
// database-store twin of the test above: the persisted self-write row must
// carry the fresh read too, so the chained second write cannot overwrite it
// with a stale baseline. It is also the DB-store twin the reviewer's registry
// nit asked for: the human-move case must be proven against the persisted
// store, not only the in-memory map.
func TestInboundEmitsHumanChangeBeforeChainedSelfWriteInDBStore(t *testing.T) {
	const issueID = "6acd168268c57585aac3fa3f"
	f := newFakeHuly(t)
	db := newMemoryStateDB(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	// Point the connector at the database before wiring: startWired reads
	// c.stateDB, so this is the store the writes and polls below will use.
	c.stateDB = db
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	setFakeIssueStatus(f, "tracker:status:Backlog")
	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if got := ts.count(); got != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", got)
	}

	addFakeStatus(f, "tracker:status:Done", "Done", "task:statusCategory:Completed")
	addFakeStatus(f, "tracker:status:Cancelled", "Cancelled", "task:statusCategory:Canceled")

	setFakeIssueStatus(f, "tracker:status:InProgress")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Done",
	}); err != nil {
		t.Fatalf("issueUpdate (first): %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Done")
	if _, err := cl.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Cancelled",
	}); err != nil {
		t.Fatalf("issueUpdate (second): %v", err)
	}
	setFakeIssueStatus(f, "tracker:status:Cancelled")
	// The chained write upserts the single row for this issue.
	assertSelfWriteRows(t, db, issueID, 1)

	pollOnceNow(t, c, ts, seen, interval)
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1: the human's move was swallowed by a stale self-write row", got)
	}
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2 (assignment baseline + the human change)", got)
	}
	// The polled (Backlog, Cancelled) neither matches the row's endpoints nor
	// the chain, so the row cannot explain it and is invalidated.
	assertSelfWriteRows(t, db, issueID, 0)
}

// TestSeenStoreSelfWriteMemRace is NAVI-692 review-round-4 blocker 1: the
// in-memory self-write map is written under s.mu by recordSelfStatus and
// consumeSelfTransition, but invalidateSelfStatus's mem branch reads and deletes
// it with no lock. In the default no-state-store mode the poll goroutine
// (invalidate on an unchanged-status poll) races the egress goroutine (record on
// a write), so run the two paths concurrently and let -race catch it.
func TestSeenStoreSelfWriteMemRace(t *testing.T) {
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	const id = "NAVI-408"
	now := time.UnixMilli(10_000)
	window := time.Hour

	var wg sync.WaitGroup
	wg.Add(2)
	// The egress goroutine: record a self-write and consume its echo.
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			if err := seen.recordSelfStatus(id, "tracker:status:Backlog", "tracker:status:InProgress", now); err != nil {
				t.Errorf("recordSelfStatus: %v", err)
				return
			}
			if _, err := seen.consumeSelfTransition(id, "tracker:status:Backlog", "tracker:status:InProgress", now, window); err != nil {
				t.Errorf("consumeSelfTransition: %v", err)
				return
			}
		}
	}()
	// The poll goroutine: invalidate a surviving record on an unchanged poll and
	// read the baseline.
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			if err := seen.invalidateSelfStatus(id, "tracker:status:Done"); err != nil {
				t.Errorf("invalidateSelfStatus: %v", err)
				return
			}
			seen.statusOf(id)
		}
	}()
	wg.Wait()
}

// TestInboundColdStartSeedsTheBaselineInsteadOfReplayingIt pins NAVI-711's
// cold-start rule: a seen-set with no status baseline yet SEEDS the baseline
// from what is already assigned rather than replaying every assigned issue as a
// fresh assignment. The second poll proves the seed stuck; the fourth issue
// proves a genuinely new issue still emits, so the emptiness check must be
// taken ONCE before the loop rather than per issue.
func TestInboundColdStartSeedsTheBaselineInsteadOfReplayingIt(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	issue := func(i int, status string) map[string]any {
		return map[string]any{
			"_id": fmt.Sprintf("issue-%03d", i), "identifier": fmt.Sprintf("NAVI-%d", i),
			"title": "already assigned", "status": status, "assignee": personID,
			"modifiedOn": int64(1000 + i), "space": "space-1",
		}
	}
	f := newFakeHuly(t)
	f.issues = []map[string]any{issue(0, "tracker:status:InProgress"), issue(1, "tracker:status:InProgress"), issue(2, "tracker:status:InProgress")}
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}

	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 0 {
		t.Fatalf("the cold-start poll enqueued %d thoughts, want 0 (3 issues seeded, not replayed)", got)
	}
	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 0 {
		t.Fatalf("the second poll enqueued %d thoughts, want 0", got)
	}

	// A fourth issue, not in the seeded baseline, is a real assignment.
	f.mu.Lock()
	f.issues = append(f.issues, issue(3, "tracker:status:InProgress"))
	f.mu.Unlock()
	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 1 {
		t.Fatalf("enqueued %d thoughts after one new issue, want exactly 1", got)
	}
}

// TestInboundDoneOrCanceledWorkIsNeverEnqueued pins the no-op rule: work that
// is already Done or Canceled is not a notification. It holds on a warm store
// (the statuses are already known, so the pre-filter is the only guard) and on
// a cold store (the seed records them silently).
func TestInboundDoneOrCanceledWorkIsNeverEnqueued(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	finished := func() []map[string]any {
		out := make([]map[string]any, 0, 3)
		for i, st := range []string{"tracker:status:Done", "tracker:status:Done", "tracker:status:Canceled"} {
			out = append(out, map[string]any{
				"_id": fmt.Sprintf("issue-%03d", i), "identifier": fmt.Sprintf("NAVI-%d", i),
				"title": "finished work", "status": st, "assignee": personID,
				"modifiedOn": int64(1000 + i), "space": "space-1",
			})
		}
		return out
	}
	sub := []Subscription{{Name: "assigned", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged}}}

	// Warm store: a baseline exists, so the issues are known and their status
	// is still Done/Canceled — nothing may be enqueued.
	f := newFakeHuly(t)
	f.issues = finished()
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: sub})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	warmBaseline(seen, "assigned", c.clock())
	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 0 {
		t.Fatalf("a warm store enqueued %d thoughts for Done/Canceled work, want 0", got)
	}

	// Cold store over the same three issues: the seed records them silently.
	f2 := newFakeHuly(t)
	f2.issues = finished()
	ts2 := &fakeTS{}
	c2 := inboundClient(t, f2, Config{Subscriptions: sub})
	seen2, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	pollOnceNow(t, c2, ts2, seen2, time.Hour)
	if got := ts2.count(); got != 0 {
		t.Fatalf("a cold store enqueued %d thoughts for Done/Canceled work, want 0", got)
	}
}

// TestInboundATransitionIntoDoneIsSuppressedButStillRecorded pins the other
// half of the no-op rule: a KNOWN issue moving into Done enqueues nothing, but
// the status is still recorded — that recording is what makes a later reopen
// read as a transition rather than a first sighting.
func TestInboundATransitionIntoDoneIsSuppressedButStillRecorded(t *testing.T) {
	const issueID = "6acd168268c57585aac3fa3f"
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}
	warmBaseline(seen, "s", c.clock())
	seen.setStatus(issueID, "tracker:status:InProgress", c.clock())
	setFakeIssueStatus(f, "tracker:status:Done")
	pollOnceNow(t, c, ts, seen, time.Hour)

	if got := ts.count(); got != 0 {
		t.Fatalf("enqueued %d thoughts for a transition into Done, want 0", got)
	}
	if got, ok := seen.statusOf(issueID); !ok || got != "tracker:status:Done" {
		t.Fatalf("statusOf = %q (known %v), want %q: the no-op status must still be recorded so a reopen is a transition", got, ok, "tracker:status:Done")
	}
}

// TestInboundEmitsHumanMoveIntoTerminalWithDifferentDestination pins blocker 1
// of the NAVI-711 review: a pending self-write whose DESTINATION differs from
// the status the poll observed cannot explain the poll either. The pending
// record (Backlog, Done) says the navi wrote Backlog -> Done, but the poll
// observes Backlog -> Cancelled — someone else moved the issue. The transition
// must be emitted, not swallowed, even though the observed status is a
// terminal no-op and the pending record's `from` matches the baseline.
func TestInboundEmitsHumanMoveIntoTerminalWithDifferentDestination(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "s", Project: "NAVI",
		Events: []EventKind{EventIssueAssigned, EventIssueStatusChanged},
	}}})
	cl, err := c.live.Get()
	if err != nil {
		t.Fatalf("live client: %v", err)
	}
	c.cfg.PollInterval = time.Hour
	seen, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}

	setFakeIssueStatus(f, "tracker:status:Backlog")
	warmBaseline(seen, "s", c.clock())
	pollOnceNow(t, c, ts, seen, interval) // assignment baseline
	if ts.count() != 1 {
		t.Fatalf("baseline enqueued %d thoughts, want 1", ts.count())
	}

	// The navi records a self-write Backlog -> Done (a verdict it intended to
	// post) but the issue is observed at Cancelled: the destination differs.
	if err := seen.recordSelfStatus("6acd168268c57585aac3fa3f", "tracker:status:Backlog", "tracker:status:Done", c.clock()); err != nil {
		t.Fatalf("recordSelfStatus: %v", err)
	}
	addFakeStatus(f, "tracker:status:Cancelled", "Cancelled", "task:statusCategory:Canceled")
	setFakeIssueStatus(f, "tracker:status:Cancelled")

	pollOnceNow(t, c, ts, seen, interval)
	if got := statusChangeThoughts(ts); got != 1 {
		t.Fatalf("enqueued %d status-change thoughts, want 1: a pending self-write with a different destination swallowed someone else's move", got)
	}
	if got := ts.count(); got != 2 {
		t.Fatalf("enqueued %d thoughts, want 2 (assignment baseline + the human change)", got)
	}
}

// TestInboundColdStartIsPerSubscription pins the second half of the cold-start
// design: the seeded marker is per subscription, so one cold subscription
// seeding its project does not make a second subscription look warm.
func TestInboundColdStartIsPerSubscription(t *testing.T) {
	f := newFakeHuly(t)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{
		{Name: "a", Project: "NAVI", Events: []EventKind{EventIssueAssigned}},
		{Name: "b", Project: "NAVI", Events: []EventKind{EventIssueAssigned}},
	}})
	seen, err := newSeenStore(nil)
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}

	// Cold start: both subscriptions seed and emit nothing.
	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 0 {
		t.Fatalf("cold start enqueued %d thoughts, want 0 (both subscriptions seed)", got)
	}
	if seeded, err := seen.baselineSeeded("a"); err != nil || !seeded {
		t.Fatalf("subscription a not marked seeded: %v %v", seeded, err)
	}
	if seeded, err := seen.baselineSeeded("b"); err != nil || !seeded {
		t.Fatalf("subscription b not marked seeded: %v %v", seeded, err)
	}

	// A warm poll after the seed still sees no change (no replay).
	pollOnceNow(t, c, ts, seen, time.Hour)
	if got := ts.count(); got != 0 {
		t.Fatalf("warm poll replayed %d thoughts, want 0", got)
	}
}

// TestHulyEnqueueSetsOriginFromTheSubscriptionPrincipal is the NAVI-939 Origin
// fix for the Huly connector (ADR 0068 decisions 5 and 10): an inbound thought
// records the verified principal that caused it, and the binding facts ride
// OriginInfo.
func TestHulyEnqueueSetsOriginFromTheSubscriptionPrincipal(t *testing.T) {
	c := New(Config{Subscriptions: []Subscription{{
		Name: "assigned", Project: "NAVI", Events: []EventKind{EventIssueAssigned},
		Principal: principal.MustParse("connector:huly"),
	}}})
	ts := &fakeTS{}
	deps := connector.Deps{ThoughtSystem: ts}
	ev := inboundEvent{
		Kind: EventIssueAssigned, ID: "issue-1", IssueID: "issue-1",
		Identifier: "NAVI-408", Title: "Huly connector",
	}
	if err := c.enqueueEvent(context.Background(), deps, c.cfg.Subscriptions[0], ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.GetThoughts()[0]
	if got.Origin.String() != "connector:huly" {
		t.Errorf("origin = %q, want the declared service principal", got.Origin)
	}
	if got.OriginInfo.Transport != "huly" || got.OriginInfo.Channel != connector.ChannelConnector {
		t.Errorf("origin info = %+v, want transport huly and channel connector", got.OriginInfo)
	}
}

// TestHulyEnqueueResolvesALinkedCommentAuthor pins ADR 0068 decision 5 for the
// Huly connector: a linked comment author makes the thought act as the human.
// It also pins the deliberate limit — an ISSUE-derived event carries no author,
// so it resolves to nothing and keeps the service principal.
func TestHulyEnqueueResolvesALinkedCommentAuthor(t *testing.T) {
	human := principal.MustParse("user:alice@example.com")
	var asked []connector.ExternalIdentity
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(_ context.Context, id connector.ExternalIdentity) (principal.Ref, bool, error) {
			asked = append(asked, id)
			return human, true, nil
		}),
	}
	sub := Subscription{
		Name: "mentions", Events: []EventKind{EventIssueMentioned},
		Principal: principal.MustParse("connector:huly"), ResolveAuthor: true,
	}
	c := New(Config{Subscriptions: []Subscription{sub}})
	ts := deps.ThoughtSystem.(*fakeTS)

	comment := inboundEvent{
		Kind: EventIssueMentioned, ID: "cm-1", IssueID: "issue-1",
		Identifier: "NAVI-408", Author: "social-9", AuthorID: "6aa2a3038376b1c099c0403d", Body: "hey",
	}
	if err := c.enqueueEvent(context.Background(), deps, sub, comment, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.GetThoughts()[0]
	if got.Origin != human {
		t.Errorf("comment origin = %q, want the resolved human", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != human.String() {
		t.Errorf("author_principal = %q, want %q", got.Metadata[connector.MetadataAuthorPrincipal], human)
	}
	if len(asked) != 1 || asked[0].Provider != "huly" || asked[0].Subject != "6aa2a3038376b1c099c0403d" {
		t.Fatalf("resolver evidence = %+v, want one huly question keyed on the comment author's PERSON id, not the social id", asked)
	}
	if asked[0].Display != "social-9" {
		t.Errorf("resolver display = %q, want the observed social id (display is never the link key)", asked[0].Display)
	}

	// An issue-derived event carries no author: the resolver must not be asked
	// about a zero identity, and the thought keeps the service principal.
	issue := inboundEvent{Kind: EventIssueAssigned, ID: "issue-1", IssueID: "issue-1", Identifier: "NAVI-408"}
	if err := c.enqueueEvent(context.Background(), deps, sub, issue, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	if len(asked) != 1 {
		t.Errorf("resolver was asked %d times, want 1 (an issue event has no author)", len(asked))
	}
	got = ts.GetThoughts()[1]
	if got.Origin.String() != "connector:huly" {
		t.Errorf("issue origin = %q, want the declared service principal", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("issue author_principal = %q, want absent", got.Metadata[connector.MetadataAuthorPrincipal])
	}
}

// TestHulyRequireKnownAuthorNeedsAResolver pins the composition-time refusal
// (ADR 0068 decisions 4 and 6): a subscription that requires a known author but
// is composed without an identity resolver would drop every event, so Start
// refuses it rather than serving a silently-empty inbound path.
func TestHulyRequireKnownAuthorNeedsAResolver(t *testing.T) {
	f := newFakeHuly(t)
	base := func() Config {
		return Config{
			URL: f.srv.URL, Workspace: "flintwillowsoftware", Credential: "HULY_TOKEN",
			Env: func(string) string { return "account-token" },
		}
	}
	sub := Subscription{
		Name: "mentions", Events: []EventKind{EventIssueMentioned},
		ResolveAuthor: true, RequireKnownAuthor: true,
	}
	cfg := base()
	cfg.Subscriptions = []Subscription{sub}
	err := New(cfg).Start(context.Background(), connector.Deps{ThoughtSystem: &fakeTS{}})
	if err == nil {
		t.Fatal("Start accepted RequireKnownAuthor with no resolver composed")
	}
	if !strings.Contains(err.Error(), "RequireKnownAuthor") {
		t.Fatalf("Start error = %v, want the RequireKnownAuthor refusal", err)
	}

	// With a resolver composed the same declaration is served.
	cfg2 := base()
	cfg2.Subscriptions = []Subscription{sub}
	c2 := New(cfg2)
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil
		}),
	}
	if err := c2.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start with a resolver composed: %v", err)
	}
	defer func() { _ = c2.Stop() }()
}

// TestHulyCommentAuthorResolvesThroughTheStablePersonID is NAVI-943's core
// case, driven through a REAL poll rather than the enqueue path: a comment's
// `createdBy` is a SOCIAL id, and the subject the connector hands the seam must
// be the STABLE Person document `_id` the social id is attached to — the id ADR
// 0068 decision 1 spells a Huly link with (`huly:<Person id>`) — never the
// social id and never a display name. Both comment-derived kinds are covered.
func TestHulyCommentAuthorResolvesThroughTheStablePersonID(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{
		mentionComment("cm-mention", "social-9", 6000, personID),
	}
	human := principal.MustParse("user:alice@example.com")
	var asked []connector.ExternalIdentity
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(_ context.Context, id connector.ExternalIdentity) (principal.Ref, bool, error) {
			asked = append(asked, id)
			return human, true, nil
		}),
	}
	ts := deps.ThoughtSystem.(*fakeTS)
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI", ResolveAuthor: true,
		Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	c.pollOnce(context.Background(), deps, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	if len(asked) != 1 {
		t.Fatalf("resolver asked %d times, want 1", len(asked))
	}
	if asked[0].Provider != "huly" || asked[0].Subject != personID {
		t.Fatalf("subject = %q/%q, want huly/%q (the stable Person id, not the social id)", asked[0].Provider, asked[0].Subject, personID)
	}
	if asked[0].Subject == "social-9" {
		t.Fatal("the connector handed up the raw social id; the link is spelled with the Person id (ADR 0068 decision 1)")
	}
	if asked[0].Display != "social-9" {
		t.Errorf("display = %q, want the observed social id (display is never the link key)", asked[0].Display)
	}
	got := ts.GetThoughts()[0]
	if got.Origin != human {
		t.Errorf("origin = %q, want the resolved human", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != human.String() {
		t.Errorf("author_principal = %q, want %q", got.Metadata[connector.MetadataAuthorPrincipal], human)
	}
}

// TestHulyCommentAuthorWithNoPersonIsNotGuessed: an author whose social id is
// attached to no Person is a MISS, not an invented account. The stable id is
// empty, so the seam is handed no subject at all (ExternalIdentity.IsZero) and
// the thought falls back to the declared service principal with no
// author_principal recorded.
func TestHulyCommentAuthorWithNoPersonIsNotGuessed(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	// An author whose social id is NOT in the fake's SocialIdentity set.
	f.comments = []map[string]any{mentionComment("cm-orphan", "social-orphan", 6000, personID)}

	var asked []connector.ExternalIdentity
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(_ context.Context, id connector.ExternalIdentity) (principal.Ref, bool, error) {
			asked = append(asked, id)
			return principal.MustParse("user:alice@example.com"), true, nil
		}),
	}
	ts := deps.ThoughtSystem.(*fakeTS)
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI", ResolveAuthor: true,
		Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	c.pollOnce(context.Background(), deps, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (a missing Person is a miss, not a drop, without RequireKnownAuthor)", ts.count())
	}
	if len(asked) != 0 {
		t.Fatalf("resolver asked %d times about %+v, want 0 (no Person means no subject to ask about)", len(asked), asked)
	}
	got := ts.GetThoughts()[0]
	if got.Origin.String() != "connector:huly" {
		t.Errorf("origin = %q, want the declared service principal", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("author_principal = %q, want absent on a miss", got.Metadata[connector.MetadataAuthorPrincipal])
	}
}

// TestHulyResolveAuthorOffNeverConsultsTheResolver: ResolveAuthor is off by
// default, and with it off the composed resolver is never consulted — the
// thought behaves exactly as it did before the seam existed (ADR 0068 decision
// 4).
func TestHulyResolveAuthorOffNeverConsultsTheResolver(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-1", "social-9", 6000, personID)}

	called := 0
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			called++
			return principal.MustParse("user:alice@example.com"), true, nil
		}),
	}
	ts := deps.ThoughtSystem.(*fakeTS)
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI",
		Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	c.pollOnce(context.Background(), deps, seen, time.Hour)

	if called != 0 {
		t.Fatalf("resolver consulted %d times with ResolveAuthor off, want 0", called)
	}
	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Origin.String() != "connector:huly" {
		t.Errorf("origin = %q, want the declared service principal", got.Origin)
	}
}

// TestHulyRequireKnownAuthorDropsAnAuthorWithNoPerson: with RequireKnownAuthor
// set, a comment author the workspace attaches to no Person is DROPPED rather
// than attributed to the connector (ADR 0068 decision 6).
func TestHulyRequireKnownAuthorDropsAnAuthorWithNoPerson(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{mentionComment("cm-orphan", "social-orphan", 6000, personID)}

	sub := Subscription{
		Name: "m", Project: "NAVI", ResolveAuthor: true, RequireKnownAuthor: true,
		Events: []EventKind{EventIssueMentioned},
	}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{sub}})
	seen, _ := newSeenStore(nil)
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil // never linked
		}),
	}
	ts := deps.ThoughtSystem.(*fakeTS)
	c.pollOnce(context.Background(), deps, seen, time.Hour)

	if ts.count() != 0 {
		t.Fatalf("enqueued %d thoughts, want 0 (RequireKnownAuthor drops an unlinked author)", ts.count())
	}
}

// TestHulyCommentAuthorIsCachedAcrossPolls: the social-id → Person read runs
// once per author, not once per comment per poll. A second comment by the same
// author must not re-ask the workspace.
func TestHulyCommentAuthorIsCachedAcrossPolls(t *testing.T) {
	const personID = "6aa2a3038376b1c099c0403d"
	f := newFakeHuly(t)
	f.comments = []map[string]any{
		mentionComment("cm-1", "social-9", 6000, personID),
		mentionComment("cm-2", "social-9", 7000, personID),
	}
	deps := connector.Deps{
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.MustParse("user:alice@example.com"), true, nil
		}),
	}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "m", Project: "NAVI", ResolveAuthor: true,
		Events: []EventKind{EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	c.pollOnce(context.Background(), deps, seen, time.Hour)

	if got := f.countRequests("find-all:" + classSocialIdentity); got != 1 {
		t.Fatalf("social-identity reads = %d, want 1 (the same author is cached across comments)", got)
	}
}

// TestPersonIDForSocialResolvesAndCaches pins the resolution primitive on its
// own: a known social id yields its attached Person, an unknown one yields ""
// (no Person, not an error), and the answer is cached including the empty one.
func TestPersonIDForSocialResolvesAndCaches(t *testing.T) {
	f := newFakeHuly(t)
	_, live := connectFake(t, f, map[string]string{"HULY_TOKEN": "t"})
	client, _ := live.Get()

	got, err := client.personIDForSocial(context.Background(), "social-9")
	if err != nil {
		t.Fatalf("personIDForSocial: %v", err)
	}
	if got != "6aa2a3038376b1c099c0403d" {
		t.Errorf("person id = %q, want the attached Person", got)
	}

	missing, err := client.personIDForSocial(context.Background(), "social-unknown")
	if err != nil {
		t.Fatalf("personIDForSocial(unknown): %v", err)
	}
	if missing != "" {
		t.Errorf("unknown social id = %q, want empty (no Person, not an error)", missing)
	}

	before := f.countRequests("find-all:" + classSocialIdentity)
	if _, err := client.personIDForSocial(context.Background(), "social-9"); err != nil {
		t.Fatalf("personIDForSocial (cached): %v", err)
	}
	if _, err := client.personIDForSocial(context.Background(), "social-unknown"); err != nil {
		t.Fatalf("personIDForSocial (cached miss): %v", err)
	}
	if after := f.countRequests("find-all:" + classSocialIdentity); after != before {
		t.Errorf("social-identity reads went %d → %d; both the hit and the miss must be cached", before, after)
	}

	// An empty social id is not an account and must not be read for.
	if id, err := client.personIDForSocial(context.Background(), "  "); err != nil || id != "" {
		t.Errorf("empty social id = (%q, %v), want (\"\", nil)", id, err)
	}
}
