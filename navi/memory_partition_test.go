package navi

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// partitionNavi builds an assembled navi with both memory tiers over backend,
// ready for tool dispatch and object-surface reads (ADR 0053).
func partitionNavi(t *testing.T, backend datastore.Backend, opts ...Option) *Navi {
	t.Helper()
	base := []Option{
		WithProvider(llm.NewMockProvider()),
		WithWorkers(1),
		WithShortTermMemory(),
		WithPlanCloseCheck(false),
	}
	base = append(base, opts...)
	n := New("partition-navi", base...)
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}
	if err := n.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	return n
}

// dispatchAs dispatches a tool as the thought's resolved subject — the
// per-thought BaseCtx the bridge hands to reg.Dispatch (ADR 0053 decision 2).
func dispatchAs(t *testing.T, n *Navi, th *thought.Thought, name, args string) (string, error) {
	t.Helper()
	opts, err := n.bindOptions(th)
	if err != nil {
		t.Fatalf("bindOptions: %v", err)
	}
	return n.registry.Dispatch(opts.BaseCtx, name, json.RawMessage(args))
}

type searchEnvelope struct {
	Total   int `json:"total"`
	Entries []struct {
		ID      string `json:"id"`
		Excerpt string `json:"excerpt"`
	} `json:"entries"`
}

func decodeSearch(t *testing.T, out string) searchEnvelope {
	t.Helper()
	var env searchEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode search %q: %v", out, err)
	}
	return env
}

// TestMemoryToolDispatchIsPartitionedByThoughtOrigin is NAVI-683's core gate:
// a thought acting for principal A reads and writes A's partition, not B's,
// through the memory tool path.
func TestMemoryToolDispatchIsPartitionedByThoughtOrigin(t *testing.T) {
	backend := inmem.New()
	n := partitionNavi(t, backend)

	alice := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: principal.MustParse("user:alice")}
	bob := &thought.Thought{ID: "t-bob", Prompt: "p", Origin: principal.MustParse("user:bob")}

	if _, err := dispatchAs(t, n, alice, "stm_write", `{"content":"alice stm","scope":"session"}`); err != nil {
		t.Fatalf("alice stm_write: %v", err)
	}
	if _, err := dispatchAs(t, n, alice, "ltm_write", `{"content":"alice archive","scope":"memories"}`); err != nil {
		t.Fatalf("alice ltm_write: %v", err)
	}
	if _, err := dispatchAs(t, n, bob, "stm_write", `{"content":"bob stm","scope":"session"}`); err != nil {
		t.Fatalf("bob stm_write: %v", err)
	}
	flushTranscripts(t, n)

	// Every record landed in its acting principal's partition, not the navi's.
	recs, err := backend.Memory().Recall(datastore.RecallQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Subject != principal.MustParse("user:alice") && r.Subject != principal.MustParse("user:bob") {
			t.Fatalf("record %q landed in %s, want the acting principal's partition", r.Content, r.Subject)
		}
	}

	// Alice's search sees her own archive; Bob's sees nothing of hers.
	out, err := dispatchAs(t, n, alice, "ltm_search", `{"query":"alice archive"}`)
	if err != nil {
		t.Fatalf("alice ltm_search: %v", err)
	}
	if env := decodeSearch(t, out); env.Total != 1 {
		t.Fatalf("alice search total = %d, want 1 (%s)", env.Total, out)
	}
	out, err = dispatchAs(t, n, bob, "ltm_search", `{"query":"alice archive"}`)
	if err != nil {
		t.Fatalf("bob ltm_search: %v", err)
	}
	if env := decodeSearch(t, out); env.Total != 0 || strings.Contains(out, "alice archive") {
		t.Fatalf("bob reached alice's partition: %s", out)
	}
}

// TestMemoryToolsCannotReachAnotherPrincipalsPartition pins the gate on the
// foreign-id paths: read, remove, replace, and prune answer not found (ADR 0053
// decision 3), and the query tools simply match nothing.
func TestMemoryToolsCannotReachAnotherPrincipalsPartition(t *testing.T) {
	backend := inmem.New()
	n := partitionNavi(t, backend)
	alice := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: principal.MustParse("user:alice")}
	bob := &thought.Thought{ID: "t-bob", Prompt: "p", Origin: principal.MustParse("user:bob")}

	if _, err := dispatchAs(t, n, alice, "stm_write", `{"content":"alice stm","scope":"session"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchAs(t, n, alice, "ltm_write", `{"content":"alice archive","scope":"memories"}`); err != nil {
		t.Fatal(err)
	}
	flushTranscripts(t, n)
	recs, err := backend.Memory().Recall(datastore.RecallQuery{Subject: principal.MustParse("user:alice")})
	if err != nil {
		t.Fatal(err)
	}
	var stmID, ltmID string
	for _, r := range recs {
		switch r.Scope {
		case datastore.ScopeSession:
			stmID = r.ID
		case datastore.ScopeMemories:
			ltmID = r.ID
		}
	}
	if stmID == "" || ltmID == "" {
		t.Fatalf("expected alice STM and LTM records, got %+v", recs)
	}

	// Foreign LTM read: not found.
	if _, err := dispatchAs(t, n, bob, "ltm_read", fmt.Sprintf(`{"id":%q}`, ltmID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob ltm_read(alice id) = %v, want ErrMemoryNotFound", err)
	}
	// Foreign STM remove and replace: not found.
	if _, err := dispatchAs(t, n, bob, "stm_write", fmt.Sprintf(`{"id":%q,"remove":true}`, stmID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob stm_write remove(alice id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := dispatchAs(t, n, bob, "stm_write", fmt.Sprintf(`{"id":%q,"content":"hijack","scope":"session"}`, stmID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob stm_write replace(alice id) = %v, want ErrMemoryNotFound", err)
	}
	// Foreign LTM remove and prune: not found / removed 0.
	if _, err := dispatchAs(t, n, bob, "ltm_write", fmt.Sprintf(`{"id":%q,"remove":true}`, ltmID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob ltm_write remove(alice id) = %v, want ErrMemoryNotFound", err)
	}
	out, err := dispatchAs(t, n, bob, "ltm_prune", fmt.Sprintf(`{"ids":[%q]}`, ltmID))
	if err != nil {
		t.Fatalf("bob ltm_prune: %v", err)
	}
	var pruneRes struct {
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal([]byte(out), &pruneRes); err != nil {
		t.Fatal(err)
	}
	if pruneRes.Removed != 0 {
		t.Fatalf("bob pruned %d of alice's rows, want 0", pruneRes.Removed)
	}
	// And alice's notes are untouched.
	recs, err = backend.Memory().Recall(datastore.RecallQuery{Subject: principal.MustParse("user:alice")})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("alice's partition = %+v, want both notes intact", recs)
	}
	for _, r := range recs {
		if r.Content == "hijack" {
			t.Fatal("bob overwrote alice's note")
		}
	}
}

// TestNaviWideBucketIsCommonAndFallback is ADR 0053 decision 3: the navi-wide
// partition is readable by every thought (its fallback when a principal has no
// partition of its own) and writable only by navi-originated thoughts.
func TestNaviWideBucketIsCommonAndFallback(t *testing.T) {
	backend := inmem.New()
	naviRef := principal.MustParse("navi:partition-navi")
	aliceRef := principal.MustParse("user:alice")
	naviCommon, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeUser, Subject: naviRef, Content: "common note",
	})
	if err != nil {
		t.Fatal(err)
	}
	naviArchive, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeMemories, Subject: naviRef, Content: "common archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeSession, Subject: aliceRef, Content: "alice note",
	}); err != nil {
		t.Fatal(err)
	}
	aliceArchive, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeMemories, Subject: aliceRef, Content: "alice archive",
	})
	if err != nil {
		t.Fatal(err)
	}

	n := partitionNavi(t, backend)

	// A principal with a partition loads the common bucket AND its own STM.
	aliceTh := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: aliceRef}
	if err := n.Thoughts.Enqueue(aliceTh); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(aliceTh.Assembled, "common note") || !strings.Contains(aliceTh.Assembled, "alice note") {
		t.Fatalf("alice's assembled context must carry both blocks: %q", aliceTh.Assembled)
	}
	// She can reach both archives.
	out, err := dispatchAs(t, n, aliceTh, "ltm_search", `{"query":"archive"}`)
	if err != nil {
		t.Fatal(err)
	}
	if env := decodeSearch(t, out); env.Total != 2 {
		t.Fatalf("alice search total = %d, want her archive and the common one (%s)", env.Total, out)
	}

	// A principal with no partition falls back to the common bucket alone.
	carol := &thought.Thought{ID: "t-carol", Prompt: "p", Origin: principal.MustParse("user:carol")}
	if err := n.Thoughts.Enqueue(carol); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(carol.Assembled, "common note") {
		t.Fatalf("carol's fallback is missing the common bucket: %q", carol.Assembled)
	}
	if strings.Contains(carol.Assembled, "alice note") {
		t.Fatalf("carol was injected with alice's partition: %q", carol.Assembled)
	}
	out, err = dispatchAs(t, n, carol, "ltm_search", `{"query":"archive"}`)
	if err != nil {
		t.Fatal(err)
	}
	if env := decodeSearch(t, out); env.Total != 1 {
		t.Fatalf("carol search total = %d, want only the common archive (%s)", env.Total, out)
	}

	// System work (no recorded origin) acts as the navi: it reads and writes
	// the navi-wide bucket.
	system := &thought.Thought{ID: "t-system", Prompt: "p"}
	if _, err := dispatchAs(t, n, system, "stm_write", `{"content":"written by the navi","scope":"user"}`); err != nil {
		t.Fatalf("system stm_write: %v", err)
	}
	flushTranscripts(t, n)
	systemRecs, err := backend.Memory().Recall(datastore.RecallQuery{Subject: naviRef})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range systemRecs {
		if r.Content == "written by the navi" {
			found = true
		}
	}
	if !found {
		t.Fatalf("a system thought's write did not land in the navi-wide bucket: %+v", systemRecs)
	}

	// A non-navi thought cannot write into the navi-wide bucket: its writes
	// land in its own partition, and the common bucket's ids are not found.
	if _, err := dispatchAs(t, n, aliceTh, "stm_write", `{"content":"alice private","scope":"user"}`); err != nil {
		t.Fatalf("alice stm_write: %v", err)
	}
	if _, err := dispatchAs(t, n, aliceTh, "ltm_write", `{"content":"alice private archive","scope":"memories"}`); err != nil {
		t.Fatalf("alice ltm_write: %v", err)
	}
	flushTranscripts(t, n)
	aliceRecs, err := backend.Memory().Recall(datastore.RecallQuery{Subject: aliceRef})
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceRecs) != 4 {
		t.Fatalf("alice's writes = %+v, want four records all in her own partition", aliceRecs)
	}
	if _, err := dispatchAs(t, n, aliceTh, "stm_write", fmt.Sprintf(`{"id":%q,"content":"replaced common","scope":"user"}`, naviCommon.ID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice replace(navi common id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := dispatchAs(t, n, aliceTh, "stm_write", fmt.Sprintf(`{"id":%q,"remove":true}`, naviCommon.ID)); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice remove(navi common id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := dispatchAs(t, n, aliceTh, "ltm_prune", fmt.Sprintf(`{"ids":[%q]}`, naviArchive.ID)); err != nil {
		t.Fatalf("alice ltm_prune: %v", err)
	}
	after, err := backend.Memory().Recall(datastore.RecallQuery{Subject: naviRef})
	if err != nil {
		t.Fatal(err)
	}
	foundArchive, foundCommon := false, false
	for _, r := range after {
		if r.ID == naviArchive.ID && r.Content == "common archive" {
			foundArchive = true
		}
		if r.ID == naviCommon.ID && r.Content == "common note" {
			foundCommon = true
		}
	}
	if !foundArchive || !foundCommon {
		t.Fatalf("the navi-wide bucket was mutated by a non-navi thought: %+v", after)
	}
	// sanity: alice's archive still exists too.
	if _, err := backend.Memory().Recall(datastore.RecallQuery{ID: aliceArchive.ID}); err != nil {
		t.Fatal(err)
	}
}

// TestAssemblyInjectionIsPerSubject is ADR 0053 decision 2's second consumer:
// the always-loaded block is the navi-wide STM plus the acting principal's, and
// never another principal's; unset origin (system work) gets the navi's own.
func TestAssemblyInjectionIsPerSubject(t *testing.T) {
	backend := inmem.New()
	naviRef := principal.MustParse("navi:partition-navi")
	for _, rec := range []struct {
		subject principal.Ref
		content string
	}{
		{naviRef, "navi common note"},
		{principal.MustParse("user:alice"), "alice private note"},
		{principal.MustParse("user:bob"), "bob private note"},
	} {
		if _, err := backend.Memory().Remember(datastore.MemoryRecord{
			Scope: datastore.ScopeUser, Subject: rec.subject, Content: rec.content,
		}); err != nil {
			t.Fatal(err)
		}
	}
	n := partitionNavi(t, backend)

	alice := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: principal.MustParse("user:alice")}
	if err := n.Thoughts.Enqueue(alice); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(alice.Assembled, "navi common note") || !strings.Contains(alice.Assembled, "alice private note") {
		t.Fatalf("alice's block must include the common bucket and her own notes: %q", alice.Assembled)
	}
	if strings.Contains(alice.Assembled, "bob private note") {
		t.Fatalf("alice's block leaked bob's notes: %q", alice.Assembled)
	}

	bob := &thought.Thought{ID: "t-bob", Prompt: "p", Origin: principal.MustParse("user:bob")}
	if err := n.Thoughts.Enqueue(bob); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bob.Assembled, "bob private note") || strings.Contains(bob.Assembled, "alice private note") {
		t.Fatalf("bob's block = %q, want his note and not alice's", bob.Assembled)
	}

	system := &thought.Thought{ID: "t-system", Prompt: "p"}
	if err := n.Thoughts.Enqueue(system); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(system.Assembled, "navi common note") {
		t.Fatalf("system work must get the navi's own block: %q", system.Assembled)
	}
	if strings.Contains(system.Assembled, "alice private note") || strings.Contains(system.Assembled, "bob private note") {
		t.Fatalf("system work was injected with a principal's partition: %q", system.Assembled)
	}
}

// TestShortTermBudgetIsPerPartitionAndTunable is ADR 0053 decision 4: the
// budget gate measures (scope, subject), one principal's notes do not consume
// another's room, and the compile-time SDK knob (`WithShortTermMemoryBudget`)
// sizes it.
func TestShortTermBudgetIsPerPartitionAndTunable(t *testing.T) {
	backend := inmem.New()
	n := partitionNavi(t, backend,
		WithTokenizer(wordCounter{}),
		WithShortTermMemoryBudget(datastore.ScopeSession, 3),
	)
	alice := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: principal.MustParse("user:alice")}
	bob := &thought.Thought{ID: "t-bob", Prompt: "p", Origin: principal.MustParse("user:bob")}

	if _, err := dispatchAs(t, n, alice, "stm_write", `{"content":"one two three","scope":"session"}`); err != nil {
		t.Fatalf("alice's 3-token note must fit her 3-token partition: %v", err)
	}
	// Alice's partition is full, but Bob's is untouched and still writable.
	if _, err := dispatchAs(t, n, bob, "stm_write", `{"content":"one two three","scope":"session"}`); err != nil {
		t.Fatalf("bob must have his own 3-token room: %v", err)
	}
	if _, err := dispatchAs(t, n, alice, "stm_write", `{"content":"four","scope":"session"}`); err == nil {
		t.Fatal("alice's session partition must remain full")
	}

	// The tunable knob: a larger declared budget admits the same write.
	backend2 := inmem.New()
	n2 := partitionNavi(t, backend2,
		WithTokenizer(wordCounter{}),
		WithShortTermMemoryBudget(datastore.ScopeSession, 10),
	)
	alice2 := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: principal.MustParse("user:alice")}
	if _, err := dispatchAs(t, n2, alice2, "stm_write", `{"content":"one two three four five","scope":"session"}`); err != nil {
		t.Fatalf("a larger declared budget must admit the write: %v", err)
	}
}

// TestObjectSurfaceMemoryScopeMatchesToolReach is ADR 0053 decision 5: the
// object surface applies the same ownership rule as the tool path — own
// partition plus the navi-wide common bucket, and no other principal's.
func TestObjectSurfaceMemoryScopeMatchesToolReach(t *testing.T) {
	backend := inmem.New()
	naviRef := principal.MustParse("navi:partition-navi")
	aliceRef := principal.MustParse("user:alice")
	bobRef := principal.MustParse("user:bob")
	ids := map[string]string{}
	for _, rec := range []struct {
		key     string
		subject principal.Ref
		content string
	}{
		{"navi", naviRef, "common archive"},
		{"alice", aliceRef, "alice archive"},
		{"bob", bobRef, "bob archive"},
	} {
		stored, err := backend.Memory().Remember(datastore.MemoryRecord{
			Scope: datastore.ScopeMemories, Subject: rec.subject, Content: rec.content,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[rec.key] = stored.ID
	}

	n := partitionNavi(t, backend,
		WithObjectAuthorizer(portal.AllowAll(), aliceRef),
	)

	// Acting as alice: List sees alice + navi-wide, never bob.
	objs, _, err := n.objects.List(TypeMemory, object.Query{})
	if err != nil {
		t.Fatalf("alice List(memory): %v", err)
	}
	seen := map[string]bool{}
	for _, o := range objs {
		seen[o.ID] = true
	}
	if !seen[ids["alice"]] || !seen[ids["navi"]] {
		t.Fatalf("alice List = %v, want her row and the common bucket", seen)
	}
	if seen[ids["bob"]] {
		t.Fatalf("alice List leaked bob's partition: %v", seen)
	}
	// Get of a foreign row is ABSENT, not refused (ADR 0028 decision 5).
	if _, err := n.objects.Get(TypeMemory, ids["bob"]); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("alice Get(bob row) = %v, want ErrNotFound", err)
	}
	if _, err := n.objects.Get(TypeMemory, ids["alice"]); err != nil {
		t.Fatalf("alice Get(own row): %v", err)
	}
	if _, err := n.objects.Get(TypeMemory, ids["navi"]); err != nil {
		t.Fatalf("alice Get(common row): %v", err)
	}

	// Acting as bob: symmetric.
	bobObjs, _, err := n.objects.Scope(consoleActor(bobRef)).List(TypeMemory, object.Query{})
	if err != nil {
		t.Fatalf("bob List(memory): %v", err)
	}
	bobSeen := map[string]bool{}
	for _, o := range bobObjs {
		bobSeen[o.ID] = true
	}
	if !bobSeen[ids["bob"]] || !bobSeen[ids["navi"]] || bobSeen[ids["alice"]] {
		t.Fatalf("bob List = %v, want bob + navi, not alice", bobSeen)
	}

	// Acting as the navi itself: its own common bucket only.
	naviObjs, _, err := n.objects.Scope(consoleActor(naviRef)).List(TypeMemory, object.Query{})
	if err != nil {
		t.Fatalf("navi List(memory): %v", err)
	}
	if len(naviObjs) != 1 || naviObjs[0].ID != ids["navi"] {
		t.Fatalf("navi List = %v, want only the navi-wide bucket", naviObjs)
	}

	// The tool path and the object path agree for the same principal.
	alice := &thought.Thought{ID: "t-alice", Prompt: "p", Origin: aliceRef}
	out, err := dispatchAs(t, n, alice, "ltm_search", `{"query":"archive"}`)
	if err != nil {
		t.Fatal(err)
	}
	if env := decodeSearch(t, out); env.Total != len(objs) {
		t.Fatalf("tool path sees %d rows, object path sees %d", env.Total, len(objs))
	}
}

// TestConnectorResolvedThoughtPartitionsToTheResolvedHuman is NAVI-942's
// memory half, and it is the point of the whole identity-linking slice stated
// as a memory fact: a thought a connector attributed to a RESOLVED human acts
// as that human for principal-scoped memory (ADR 0053 decision 2 — "a thought's
// acting subject is t.Origin when non-zero"; ADR 0068 decision 5 — the resolved
// principal rides Origin). The connector principal that carried the event is
// NOT the partition: a resolved person's notes are the person's, not
// connector:discord's, and a second connector-resolved thought for a DIFFERENT
// person does not see them.
func TestConnectorResolvedThoughtPartitionsToTheResolvedHuman(t *testing.T) {
	backend := inmem.New()
	n := partitionNavi(t, backend)

	alice := principal.MustParse("user:alice@example.com")
	bob := principal.MustParse("user:bob@example.com")
	// The shape connector.AttributeAuthor produces on a link hit: Origin is the
	// resolved human, OriginInfo carries the binding facts.
	aliceTh := &thought.Thought{
		ID: "t-discord-alice", Prompt: "p", Origin: alice,
		OriginInfo: thought.OriginInfo{Transport: "discord", Channel: "connector"},
		Metadata:   map[string]string{"connector": "discord", "author_principal": alice.String()},
	}
	bobTh := &thought.Thought{
		ID: "t-discord-bob", Prompt: "p", Origin: bob,
		OriginInfo: thought.OriginInfo{Transport: "discord", Channel: "connector"},
		Metadata:   map[string]string{"connector": "discord", "author_principal": bob.String()},
	}

	if _, err := dispatchAs(t, n, aliceTh, "stm_write", `{"content":"alice private","scope":"session"}`); err != nil {
		t.Fatalf("alice stm_write: %v", err)
	}
	if _, err := dispatchAs(t, n, aliceTh, "ltm_write", `{"content":"alice archive","scope":"memories"}`); err != nil {
		t.Fatalf("alice ltm_write: %v", err)
	}
	flushTranscripts(t, n)

	// Alice's records land in her partition, never in connector:discord's.
	recs, err := backend.Memory().Recall(datastore.RecallQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Subject != alice {
			t.Fatalf("record %q landed in %s, want the resolved human %s", r.Content, r.Subject, alice)
		}
	}

	// Bob, resolved through the SAME connector, reaches none of Alice's notes.
	out, err := dispatchAs(t, n, bobTh, "ltm_search", `{"query":"alice archive"}`)
	if err != nil {
		t.Fatalf("bob ltm_search: %v", err)
	}
	if env := decodeSearch(t, out); env.Total != 0 || strings.Contains(out, "alice archive") {
		t.Fatalf("bob reached alice's partition: %s", out)
	}
	// Alice still reaches her own.
	out, err = dispatchAs(t, n, aliceTh, "ltm_search", `{"query":"alice archive"}`)
	if err != nil {
		t.Fatalf("alice ltm_search: %v", err)
	}
	if env := decodeSearch(t, out); env.Total != 1 {
		t.Fatalf("alice search total = %d, want 1 (%s)", env.Total, out)
	}
}
