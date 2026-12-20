package memory

import (
	"errors"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/principal"
)

var (
	aliceRef = principal.MustParse("user:alice")
	bobRef   = principal.MustParse("user:bob")
	carolRef = principal.MustParse("user:carol")
)

// TestServicePartitionsBySubject is ADR 0053 decisions 1 and 3: a write lands
// in the acting subject's own partition, a thought reads only its own plus the
// navi-wide bucket, and another principal's partition is neither readable,
// removable, nor overwritable.
func TestServicePartitionsBySubject(t *testing.T) {
	svc, backend := newService(t)

	aliceRec, err := svc.Write(aliceRef, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "alice secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Write(bobRef, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "bob secret"}); err != nil {
		t.Fatal(err)
	}

	if block := svc.Inject(aliceRef); !strings.Contains(block, "alice secret") || strings.Contains(block, "bob secret") {
		t.Fatalf("alice injection = %q, want only her note", block)
	}
	if block := svc.Inject(bobRef); !strings.Contains(block, "bob secret") || strings.Contains(block, "alice secret") {
		t.Fatalf("bob injection = %q, want only his note", block)
	}
	if block := svc.Inject(carolRef); block != "" {
		t.Fatalf("a principal with no partition must load nothing of her own, got %q", block)
	}

	persisted, err := backend.Memory().Recall(datastore.RecallQuery{Subject: aliceRef})
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 1 || persisted[0].Content != "alice secret" {
		t.Fatalf("alice partition = %+v, want one note", persisted)
	}

	// Foreign id: not found, not refused.
	if err := svc.Remove(bobRef, aliceRec.ID); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob Remove(alice id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := svc.Write(bobRef, datastore.MemoryRecord{ID: aliceRec.ID, Scope: datastore.ScopeSession, Content: "hijack"}); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("bob replace(alice id) = %v, want ErrMemoryNotFound", err)
	}
	if block := svc.Inject(aliceRef); !strings.Contains(block, "alice secret") || strings.Contains(block, "hijack") {
		t.Fatalf("alice's note was disturbed by a foreign write: %q", block)
	}
}

// TestServiceFailsClosedWithoutASubject is ADR 0053 decision 3 (ADR 0022
// decision 9): no resolved subject means refusal, never a default partition.
func TestServiceFailsClosedWithoutASubject(t *testing.T) {
	svc, _ := newService(t)
	if _, err := svc.Write(principal.Ref{}, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "x"}); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Write with zero subject = %v, want ErrNoSubject", err)
	}
	if err := svc.Remove(principal.Ref{}, "id"); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Remove with zero subject = %v, want ErrNoSubject", err)
	}
	if block := svc.Inject(principal.Ref{}); block != "" {
		t.Fatalf("Inject with zero subject = %q, want empty (fail closed)", block)
	}
}

// TestServiceCommonBucketIsReadOpenWriteNaviOnly is ADR 0053 decision 3: the
// navi-wide partition is injected for every thought, but only a navi write
// lands in it — a non-navi principal cannot add to, replace, or remove from
// the common bucket.
func TestServiceCommonBucketIsReadOpenWriteNaviOnly(t *testing.T) {
	svc, _ := newService(t)
	common, err := svc.Write(naviSubject, datastore.MemoryRecord{Scope: datastore.ScopeUser, Content: "navi common note"})
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range []principal.Ref{aliceRef, carolRef, naviSubject} {
		if block := svc.Inject(subject); !strings.Contains(block, "navi common note") {
			t.Fatalf("injection for %s missing the common bucket: %q", subject, block)
		}
	}

	// A non-navi write lands in its own partition, never the common bucket.
	if _, err := svc.Write(aliceRef, datastore.MemoryRecord{Scope: datastore.ScopeUser, Content: "alice only"}); err != nil {
		t.Fatal(err)
	}
	if block := svc.Inject(bobRef); strings.Contains(block, "alice only") {
		t.Fatalf("alice's note leaked into bob's common-only block: %q", block)
	}
	if block := svc.Inject(naviSubject); strings.Contains(block, "alice only") {
		t.Fatalf("alice's note leaked into the navi's own block: %q", block)
	}

	// A non-navi principal cannot remove or replace a navi-wide note.
	if err := svc.Remove(aliceRef, common.ID); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice Remove(navi id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := svc.Write(aliceRef, datastore.MemoryRecord{ID: common.ID, Scope: datastore.ScopeUser, Content: "replaced"}); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice replace(navi id) = %v, want ErrMemoryNotFound", err)
	}
	if block := svc.Inject(bobRef); !strings.Contains(block, "navi common note") || strings.Contains(block, "replaced") {
		t.Fatalf("the common bucket was disturbed: %q", block)
	}
}

// TestServiceBudgetIsPerPartitionAndTunable is ADR 0053 decision 4: the gate
// measures (scope, subject), so one principal's notes do not consume another's
// room, and the over-budget hook names the partition.
func TestServiceBudgetIsPerPartitionAndTunable(t *testing.T) {
	var got []Partition
	backend := inmem.New()
	svc, err := New(Config{
		Memory:       backend.Memory(),
		Submit:       func(w datastore.Write) { _ = w.Apply(backend) },
		Subject:      naviSubject,
		Budgets:      map[datastore.Scope]int{datastore.ScopeSession: 3},
		Counter:      wordCounter{},
		OnOverBudget: func(p Partition) { got = append(got, p) },
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, subject := range []principal.Ref{aliceRef, bobRef, naviSubject} {
		if _, err := svc.Write(subject, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "one two three"}); err != nil {
			t.Fatalf("%s must have its own 3-token room: %v", subject, err)
		}
	}
	_, err = svc.Write(aliceRef, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "four"})
	if !errors.Is(err, ErrOverBudget) {
		t.Fatalf("alice's fourth word = %v, want ErrOverBudget", err)
	}
	var obe *OverBudgetError
	if !errors.As(err, &obe) || obe.Subject != aliceRef || obe.Scope != datastore.ScopeSession {
		t.Fatalf("over-budget error = %+v, want the alice session partition", obe)
	}
	if len(got) != 1 || got[0] != (Partition{Scope: datastore.ScopeSession, Subject: aliceRef}) {
		t.Fatalf("over-budget hook = %v, want the alice session partition", got)
	}
	if used, budget := svc.Usage(datastore.ScopeSession, bobRef); used != 3 || budget != 3 {
		t.Fatalf("bob usage = (%d, %d), want (3, 3)", used, budget)
	}
	// A larger declared budget is the tunable knob: the same write fits.
	svc2, _ := newBudgetedService(t, map[datastore.Scope]int{datastore.ScopeSession: 10})
	if _, err := svc2.Write(aliceRef, datastore.MemoryRecord{Scope: datastore.ScopeSession, Content: "one two three four five"}); err != nil {
		t.Fatalf("a larger declared budget must admit the write: %v", err)
	}
}

// TestLongTermReadSpansTwoPartitionsWritesOne is ADR 0053 decision 3: reads
// cover the acting subject's archive plus the navi-wide common bucket; writes,
// removes and prunes are confined to the acting subject's own partition.
func TestLongTermReadSpansTwoPartitionsWritesOne(t *testing.T) {
	backend := inmem.New()
	naviRef := principal.MustParse("navi:test")
	lt, err := NewLongTerm(backend.Memory(), naviRef, LongTermConfig{})
	if err != nil {
		t.Fatal(err)
	}

	naviRec, err := lt.Write(naviRef, datastore.MemoryRecord{Scope: datastore.ScopeMemories, Content: "navi archive"})
	if err != nil {
		t.Fatal(err)
	}
	aliceRec, err := lt.Write(aliceRef, datastore.MemoryRecord{Scope: datastore.ScopeMemories, Content: "alice archive"})
	if err != nil {
		t.Fatal(err)
	}
	bobRec, err := lt.Write(bobRef, datastore.MemoryRecord{Scope: datastore.ScopeMemories, Content: "bob archive"})
	if err != nil {
		t.Fatal(err)
	}

	// Readable set: own + navi-wide, never another principal's.
	got, err := lt.Search(aliceRef, SearchQuery{Query: "archive"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("alice search = %v, want her archive plus the navi-wide bucket", contents(got))
	}
	for _, r := range got {
		if r.Subject == bobRef {
			t.Fatalf("alice search leaked bob's partition: %v", contents(got))
		}
	}
	// A principal with no partition falls back to the common bucket alone.
	got, err = lt.Search(carolRef, SearchQuery{Query: "archive"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != naviRec.ID {
		t.Fatalf("carol search = %v, want only the navi-wide bucket", contents(got))
	}

	// Read covers both reachable partitions; a foreign id is not found.
	if _, err := lt.Read(aliceRef, naviRec.ID); err != nil {
		t.Fatalf("alice Read(navi id): %v", err)
	}
	if _, err := lt.Read(aliceRef, aliceRec.ID); err != nil {
		t.Fatalf("alice Read(own id): %v", err)
	}
	if _, err := lt.Read(aliceRef, bobRec.ID); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice Read(bob id) = %v, want ErrMemoryNotFound", err)
	}

	// Mutations are confined to the acting subject's own partition.
	if err := lt.Remove(aliceRef, naviRec.ID); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice Remove(navi id) = %v, want ErrMemoryNotFound", err)
	}
	if err := lt.Remove(aliceRef, bobRec.ID); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice Remove(bob id) = %v, want ErrMemoryNotFound", err)
	}
	if _, err := lt.Write(aliceRef, datastore.MemoryRecord{ID: naviRec.ID, Scope: datastore.ScopeMemories, Content: "overwrite"}); !errors.Is(err, datastore.ErrMemoryNotFound) {
		t.Fatalf("alice replace(navi id) = %v, want ErrMemoryNotFound", err)
	}
	if r, err := lt.Read(naviRef, naviRec.ID); err != nil || r.Content != "navi archive" {
		t.Fatalf("the navi-wide archive was disturbed: %+v / %v", r, err)
	}

	// Prune is confined too: a navi-wide id is skipped, and a query removes
	// only the acting subject's matches.
	removed, err := lt.Prune(aliceRef, PruneFilter{IDs: []string{naviRec.ID, bobRec.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("alice pruned foreign rows: %v", contents(removed))
	}
	removed, err = lt.Prune(aliceRef, PruneFilter{Query: "archive"})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].Subject != aliceRef {
		t.Fatalf("alice prune = %v, want only her own row", removed)
	}
	if _, err := lt.Read(naviRef, naviRec.ID); err != nil {
		t.Fatalf("prune removed a navi-wide row: %v", err)
	}

	// Fail closed with no subject.
	if _, err := lt.Write(principal.Ref{}, datastore.MemoryRecord{Scope: datastore.ScopeMemories, Content: "x"}); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Write with zero subject = %v, want ErrNoSubject", err)
	}
	if _, err := lt.Search(principal.Ref{}, SearchQuery{}); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Search with zero subject = %v, want ErrNoSubject", err)
	}
	if _, err := lt.Read(principal.Ref{}, naviRec.ID); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Read with zero subject = %v, want ErrNoSubject", err)
	}
	if _, err := lt.Prune(principal.Ref{}, PruneFilter{Query: "x"}); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Prune with zero subject = %v, want ErrNoSubject", err)
	}
}

// TestLongTermWriteIgnoresCallerSubject: a record's Subject may not be set by
// its author (ADR 0053 decision 1) — the acting subject keys the partition.
func TestLongTermWriteIgnoresCallerSubject(t *testing.T) {
	backend := inmem.New()
	lt, err := NewLongTerm(backend.Memory(), principal.MustParse("navi:mine"), LongTermConfig{})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := lt.Write(aliceRef, datastore.MemoryRecord{
		Scope:   datastore.ScopeMemories,
		Subject: bobRef,
		Content: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Subject != aliceRef {
		t.Fatalf("subject = %s, want the acting subject %s", stored.Subject, aliceRef)
	}
}

// TestBackfillIsConfinedToTheActingSubjectsPartition is ADR 0053 decision 3:
// backfill is a mutation, so a non-navi principal embeds only its own archive
// and cannot touch the common bucket.
func TestBackfillIsConfinedToTheActingSubjectsPartition(t *testing.T) {
	backend := inmem.New()
	naviRef := principal.MustParse("navi:test")
	if _, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeMemories, Subject: naviRef, Content: "navi old note",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Memory().Remember(datastore.MemoryRecord{
		Scope: datastore.ScopeMemories, Subject: aliceRef, Content: "alice old note",
	}); err != nil {
		t.Fatal(err)
	}
	vs := &memVectors{}
	lt, err := NewLongTerm(backend.Memory(), naviRef, LongTermConfig{
		Embedder: &countingEmbedder{dims: 3},
		Vectors:  vs,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := lt.Backfill(aliceRef, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Embedded) != 1 || res.Embedded[0].Subject != aliceRef {
		t.Fatalf("alice backfill = %+v, want only her own entry", res.Embedded)
	}
	// The navi-wide entry is still unembedded until the navi backfills it.
	res, err = lt.Backfill(naviRef, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Embedded) != 1 || res.Embedded[0].Subject != naviRef {
		t.Fatalf("navi backfill = %+v, want the common bucket entry", res.Embedded)
	}
	if _, err := lt.Backfill(principal.Ref{}, 10); !errors.Is(err, ErrNoSubject) {
		t.Fatalf("Backfill with zero subject = %v, want ErrNoSubject", err)
	}
}
