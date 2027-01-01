package huly

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/tool"
)

// milestoneTool returns the named tool from the connector's SendTools set.
func milestoneTool(t *testing.T, c *Connector, name string) tool.Tool {
	t.Helper()
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	for _, tl := range tools {
		if tl.Def.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not in SendTools", name)
	return tool.Tool{}
}

// callMilestone invokes a milestone tool and unmarshals its JSON result.
func callMilestone(t *testing.T, c *Connector, name string, args map[string]any) (map[string]any, error) {
	t.Helper()
	out, err := milestoneTool(t, c, name).Handler(context.Background(), args)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("%s returned non-JSON %q: %v", name, out, err)
	}
	return m, nil
}

// TestMilestoneList pins the read: a project's milestones with label, status
// name, and target date.
func TestMilestoneList(t *testing.T) {
	f := newFakeHuly(t)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callMilestone(t, c, ToolMilestoneList, map[string]any{"project": "NAVI"})
	if err != nil {
		t.Fatalf("milestone_list: %v", err)
	}
	ms, _ := out["milestones"].([]any)
	if len(ms) != 2 {
		t.Fatalf("milestones = %v, want 2", out["milestones"])
	}
	first := ms[0].(map[string]any)
	if first["label"] != "Worker Loop" || first["status"] != "in-progress" {
		t.Errorf("milestone[0] = %v, want Worker Loop / in-progress", first)
	}
	second := ms[1].(map[string]any)
	if second["status"] != "planned" {
		t.Errorf("milestone[1] status = %v, want planned", second["status"])
	}
}

// TestMilestoneGetByIDAndLabel pins the read by id and by label.
func TestMilestoneGetByIDAndLabel(t *testing.T) {
	f := newFakeHuly(t)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	byID, err := callMilestone(t, c, ToolMilestoneGet, map[string]any{"milestone": "ms-loop"})
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if byID["label"] != "Worker Loop" {
		t.Errorf("by-id label = %v, want Worker Loop", byID["label"])
	}
	byLabel, err := callMilestone(t, c, ToolMilestoneGet, map[string]any{"milestone": "SDK Core", "project": "NAVI"})
	if err != nil {
		t.Fatalf("get by label: %v", err)
	}
	if byLabel["id"] != "ms-core" {
		t.Errorf("by-label id = %v, want ms-core", byLabel["id"])
	}
	if _, err := callMilestone(t, c, ToolMilestoneGet, map[string]any{"milestone": "nope"}); err == nil {
		t.Fatal("an unknown milestone must be an error")
	}
}

// TestIssueMilestoneReadsTheIssuesMilestone pins reading the milestone an
// issue is in (and null when it has none).
func TestIssueMilestoneReadsTheIssuesMilestone(t *testing.T) {
	f := newFakeHuly(t)
	withIssues(f, map[string]any{
		"_id": "issue-ms", "identifier": "NAVI-2000", "title": "has a milestone",
		"space": "space-1", "status": "tracker:status:Backlog", "milestone": "ms-loop",
	})
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callMilestone(t, c, ToolIssueMilestone, map[string]any{"issue": "NAVI-2000"})
	if err != nil {
		t.Fatalf("issue_milestone: %v", err)
	}
	m, ok := out["milestone"].(map[string]any)
	if !ok || m["label"] != "Worker Loop" {
		t.Fatalf("milestone = %v, want Worker Loop", out["milestone"])
	}
	if m["status"] != "in-progress" {
		t.Errorf("status = %v, want in-progress", m["status"])
	}

	// The default fake issue has no milestone.
	none, err := callMilestone(t, c, ToolIssueMilestone, map[string]any{"issue": "NAVI-408"})
	if err != nil {
		t.Fatalf("issue_milestone (none): %v", err)
	}
	if none["milestone"] != nil {
		t.Errorf("milestone = %v, want null for an issue with none", none["milestone"])
	}
}

// TestIssueMilestoneSetAndClear pins the write: a TxUpdateDoc of the issue's
// `milestone` field, and clearing it with an empty milestone.
func TestIssueMilestoneSetAndClear(t *testing.T) {
	f := newFakeHuly(t)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callMilestone(t, c, ToolIssueMilestoneSet, map[string]any{"issue": "NAVI-408", "milestone": "Worker Loop"})
	if err != nil {
		t.Fatalf("issue_milestone_set: %v", err)
	}
	if out["milestone"] != "ms-loop" || out["cleared"] != false {
		t.Errorf("set result = %v, want milestone ms-loop, cleared false", out)
	}
	txs := txsOf(f)
	var found map[string]any
	for i := len(txs) - 1; i >= 0; i-- {
		if txs[i]["_class"] == classTxUpdateDoc && txs[i]["objectId"] == testIssueID {
			found = txs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no TxUpdateDoc for the issue was posted")
	}
	ops, _ := found["operations"].(map[string]any)
	if ops["milestone"] != "ms-loop" {
		t.Errorf("operations = %v, want milestone=ms-loop", found["operations"])
	}

	// Clear it: an empty milestone writes null — and the tx must carry it
	// (a handler that returned cleared:true without posting a tx would pass a
	// result-only assertion).
	txsBefore := len(txsOf(f))
	out, err = callMilestone(t, c, ToolIssueMilestoneSet, map[string]any{"issue": "NAVI-408", "milestone": ""})
	if err != nil {
		t.Fatalf("issue_milestone_set (clear): %v", err)
	}
	if out["cleared"] != true || out["milestone"] != nil {
		t.Errorf("clear result = %v, want cleared true, milestone nil", out)
	}
	txsAfter := txsOf(f)
	if len(txsAfter) <= txsBefore {
		t.Fatal("clear posted no TxUpdateDoc")
	}
	clearTx := txsAfter[len(txsAfter)-1]
	ops, _ = clearTx["operations"].(map[string]any)
	val, present := ops["milestone"]
	if !present || val != nil {
		t.Errorf("clear operations = %v, want milestone present and nil", clearTx["operations"])
	}

	// An unknown milestone is refused before any tx.
	_, err = callMilestone(t, c, ToolIssueMilestoneSet, map[string]any{"issue": "NAVI-408", "milestone": "does-not-exist"})
	if err == nil || !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("unknown milestone error = %v, want it named", err)
	}
}

// TestMilestoneLabelIsScopedToTheIssuesProject pins the NAVI-1030 review
// finding: a milestone label is not unique across projects, and a set on an
// issue in one project must resolve that project's milestone — never another
// project's same-labelled one.
func TestMilestoneLabelIsScopedToTheIssuesProject(t *testing.T) {
	f := newFakeHuly(t)
	// A second milestone with the SAME label in another project (space-2).
	f.mu.Lock()
	f.milestones = append(f.milestones, map[string]any{
		"_id": "ms-other", "label": "Worker Loop", "status": 0, "space": "space-2", "modifiedOn": int64(3000),
	})
	f.mu.Unlock()
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	// NAVI-408 lives in space-1; the label must resolve space-1's ms-loop.
	out, err := callMilestone(t, c, ToolIssueMilestoneSet, map[string]any{"issue": "NAVI-408", "milestone": "Worker Loop"})
	if err != nil {
		t.Fatalf("issue_milestone_set: %v", err)
	}
	if out["milestone"] != "ms-loop" {
		t.Fatalf("milestone = %v, want ms-loop (the issue's own project), not another project's", out["milestone"])
	}

	// And an id naming another project's milestone is refused.
	if _, err := callMilestone(t, c, ToolIssueMilestoneSet, map[string]any{"issue": "NAVI-408", "milestone": "ms-other"}); err == nil {
		t.Fatal("a milestone from another project must be refused")
	}
}

// TestMilestoneToolsAreRegisteredAndTyped pins each descriptor: the huly
// namespace, the access level (reads read-only, the set execute), and the
// schema (a real parse with the required field present).
func TestMilestoneToolsAreRegisteredAndTyped(t *testing.T) {
	c := New(Config{URL: "http://127.0.0.1:1", Workspace: "w", Credential: "HULY_TOKEN"})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	want := map[string]tool.ToolAccess{
		ToolMilestoneList:     tool.AccessReadOnly,
		ToolMilestoneGet:      tool.AccessReadOnly,
		ToolIssueMilestone:    tool.AccessReadOnly,
		ToolIssueMilestoneSet: tool.AccessExecute,
	}
	seen := 0
	for _, tl := range tools {
		lvl, ok := want[tl.Def.Name]
		if !ok {
			continue
		}
		seen++
		if tl.Def.Namespace() != "huly" {
			t.Errorf("%s namespace = %q, want huly", tl.Def.Name, tl.Def.Namespace())
		}
		if tl.Def.Access != lvl {
			t.Errorf("%s access = %v, want %v", tl.Def.Name, tl.Def.Access, lvl)
		}
		if len(tl.Def.InputSchema.Raw()) == 0 {
			t.Errorf("%s has no input schema", tl.Def.Name)
		}
	}
	// The required field each tool's schema must carry.
	req := map[string]string{
		ToolMilestoneList:     "project",
		ToolMilestoneGet:      "milestone",
		ToolIssueMilestone:    "issue",
		ToolIssueMilestoneSet: "issue",
	}
	for _, tl := range tools {
		want, ok := req[tl.Def.Name]
		if !ok {
			continue
		}
		if !strings.Contains(string(tl.Def.InputSchema.Raw()), `"`+want+`"`) {
			t.Errorf("%s schema does not name %q", tl.Def.Name, want)
		}
	}
	if seen != len(want) {
		t.Fatalf("saw %d milestone tools, want %d", seen, len(want))
	}
}
