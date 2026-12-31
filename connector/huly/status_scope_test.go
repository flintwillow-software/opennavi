package huly

import (
	"context"
	"strings"
	"testing"
)

// TestIssueUpdateRefusesStatusOfAnotherTaskType is the acceptance criterion for
// NAVI-628: a status that belongs to a DIFFERENT task type than the target
// issue's must be refused, and the error must name the statuses valid for the
// issue's own type.
//
// In the NAVI project an Issue is `tracker:class:Issue` and a Pull request is
// `github:class:GithubPullRequest`, and they share the status class
// `tracker:class:IssueStatus`. "Merged" is defined by the Pull-request type
// only, so writing it onto an Issue-type issue puts the issue in a state its
// task type does not define — the board drift of NAVI-627. statusRef today
// resolves by display name across every status in the workspace and writes it
// anyway, so this test fails against the unfixed code.
func TestIssueUpdateRefusesStatusOfAnotherTaskType(t *testing.T) {
	f := newFakeHuly(t)
	_, live := connectFake(t, f, map[string]string{"HULY_TOKEN": "t"})
	client, _ := live.Get()

	_, err := client.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Merged",
	})
	if err == nil {
		t.Fatal("writing the Pull-request status \"Merged\" onto an Issue-type issue succeeded, want a refusal")
	}
	// The error must name the statuses valid for the ISSUE type — the six the
	// task type declares — and must NOT offer the Pull-request-only ones. The
	// valid set is the tail after the "valid statuses:" sentinel, so the
	// refused name echoed earlier in the message does not confuse the check.
	msg := err.Error()
	for _, want := range []string{"Backlog", "To Do", "In Progress", "Ready for Review", "Done", "Canceled"} {
		if !strings.Contains(msg, want) {
			t.Errorf("err = %q, want it to name the valid Issue status %q", err, want)
		}
	}
	parts := strings.SplitN(msg, "valid statuses:", 2)
	if len(parts) != 2 {
		t.Fatalf("err = %q, want it to name the valid statuses for the issue's type", err)
	}
	for _, wrong := range []string{"Merged", "Review in progress"} {
		if strings.Contains(parts[1], wrong) {
			t.Errorf("err = %q, offers %q, a status the Issue type does not define", err, wrong)
		}
	}
	// A refused status must not be written: no transaction at all.
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.txs) != 0 {
		t.Errorf("posted %d transactions for a refused status, want 0", len(f.txs))
	}
}

// TestIssueUpdateAcceptsStatusSharedByBothTaskTypes pins the boundary the
// scoping must NOT get wrong: "Canceled" is defined by BOTH the Issue and the
// Pull-request task types, so it must still resolve for an Issue-type issue
// (NAVI-628). A naive "the status belongs to exactly one type" rule would
// wrongly refuse it.
func TestIssueUpdateAcceptsStatusSharedByBothTaskTypes(t *testing.T) {
	f := newFakeHuly(t)
	_, live := connectFake(t, f, map[string]string{"HULY_TOKEN": "t"})
	client, _ := live.Get()

	if _, err := client.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "Canceled",
	}); err != nil {
		t.Fatalf("issueUpdate to the shared status \"Canceled\": %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.txs) != 1 {
		t.Fatalf("posted %d transactions, want 1", len(f.txs))
	}
	set, _ := f.txs[0]["operations"].(map[string]any)
	if set["status"] != "tracker:status:Canceled" {
		t.Errorf("status = %v, want the resolved Canceled reference", set["status"])
	}
}

// TestIssueUpdateRefusesUnknownStatusName pins the other boundary: an unknown
// display name must still error, not resolve to some other type's status
// (NAVI-628).
func TestIssueUpdateRefusesUnknownStatusName(t *testing.T) {
	f := newFakeHuly(t)
	_, live := connectFake(t, f, map[string]string{"HULY_TOKEN": "t"})
	client, _ := live.Get()

	_, err := client.issueUpdate(context.Background(), map[string]any{
		"issue": "NAVI-408", "status": "No Such Status",
	})
	if err == nil {
		t.Fatal("an unknown status name succeeded, want a refusal")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.txs) != 0 {
		t.Errorf("posted %d transactions for an unknown status, want 0", len(f.txs))
	}
}
