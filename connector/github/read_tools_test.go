package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/tool"
)

// readTool returns the named tool from the connector's SendTools set.
func readTool(t *testing.T, c *Connector, name string) tool.Tool {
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

// callRead invokes a read tool with the given args and unmarshals the JSON
// result.
func callRead(t *testing.T, c *Connector, name string, args map[string]any) (map[string]any, error) {
	t.Helper()
	tl := readTool(t, c, name)
	out, err := tl.Handler(context.Background(), args)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("%s returned non-JSON %q: %v", name, out, err)
	}
	return m, nil
}

// readServer builds a connector against an httptest server, started.
func readServer(t *testing.T, fn http.HandlerFunc) *Connector {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	const ref = "GITHUB_TOKEN"
	c := New(Config{
		BaseURL:    srv.URL,
		Credential: ref,
		Repository: "acme/widgets",
		Env:        envWith(ref, testToken(t)),
		HTTPClient: srv.Client(),
	})
	if err := c.Start(context.Background(), connector.Deps{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

// TestPRStateOpenMergedClosedUnmerged pins the read that answers "is my PR
// open, merged, or closed?" — the thing NAVI-959 is about (a closed-unmerged
// PR read state=closed, merged=false).
func TestPRStateOpenMergedClosedUnmerged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantState  string
		wantMerged bool
	}{
		{"open", `{"number":7,"state":"open","merged":false,"mergeable":true,"draft":false,"title":"add","head":{"ref":"feat/x","sha":"abc123"},"base":{"ref":"main"}}`, "open", false},
		{"merged", `{"number":7,"state":"closed","merged":true,"mergeable":null,"title":"add","head":{"sha":"abc123"},"base":{"ref":"main"}}`, "closed", true},
		{"closed-unmerged", `{"number":7,"state":"closed","merged":false,"merged_at":null,"title":"add","head":{"sha":"abc123"},"base":{"ref":"main"}}`, "closed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := readServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/widgets/pulls/7" {
					http.NotFound(w, r)
					return
				}
				if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") {
					t.Errorf("Authorization = %q, want a Bearer token", got)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(tc.body))
			})
			out, err := callRead(t, c, ToolPRGet, map[string]any{"number": float64(7)})
			if err != nil {
				t.Fatalf("pr_get: %v", err)
			}
			if out["state"] != tc.wantState {
				t.Errorf("state = %v, want %v", out["state"], tc.wantState)
			}
			if out["merged"] != tc.wantMerged {
				t.Errorf("merged = %v, want %v", out["merged"], tc.wantMerged)
			}
			if out["head_sha"] != "abc123" {
				t.Errorf("head_sha = %v, want abc123", out["head_sha"])
			}
		})
	}
}

// TestPRChecksConclusions pins the check-runs read: all-success vs one failing.
func TestPRChecksConclusions(t *testing.T) {
	c := readServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/widgets/pulls/7":
			w.Write([]byte(`{"number":7,"state":"open","head":{"sha":"abc123"}}`))
		case "/repos/acme/widgets/commits/abc123/check-runs":
			w.Write([]byte(`{"total_count":2,"check_runs":[{"name":"build","status":"completed","conclusion":"success"},{"name":"test","status":"completed","conclusion":"failure"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	out, err := callRead(t, c, ToolPRChecks, map[string]any{"number": float64(7)})
	if err != nil {
		t.Fatalf("pr_checks: %v", err)
	}
	checks, _ := out["checks"].([]any)
	if len(checks) != 2 {
		t.Fatalf("checks = %v, want 2", out["checks"])
	}
	first := checks[0].(map[string]any)
	second := checks[1].(map[string]any)
	if first["conclusion"] != "success" || second["conclusion"] != "failure" {
		t.Errorf("conclusions = %v, %v; want success, failure", first["conclusion"], second["conclusion"])
	}
}

// TestPRReviewsVerdicts pins the reviews read: APPROVED vs CHANGES_REQUESTED.
func TestPRReviewsVerdicts(t *testing.T) {
	c := readServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widgets/pulls/7/reviews" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`[{"state":"CHANGES_REQUESTED","body":"fix the race","user":{"login":"alice"}},{"state":"APPROVED","body":"lgtm","user":{"login":"bob"}}]`))
	})
	out, err := callRead(t, c, ToolPRReviews, map[string]any{"number": float64(7)})
	if err != nil {
		t.Fatalf("pr_reviews: %v", err)
	}
	revs, _ := out["reviews"].([]any)
	if len(revs) != 2 {
		t.Fatalf("reviews = %v, want 2", out["reviews"])
	}
	first := revs[0].(map[string]any)
	if first["state"] != "CHANGES_REQUESTED" || first["author"] != "alice" {
		t.Errorf("review[0] = %v, want CHANGES_REQUESTED by alice", first)
	}
}

// TestIssueReadAndList pins the issue read and the bounded, filtered list.
func TestIssueReadAndList(t *testing.T) {
	c := readServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/widgets/issues/42":
			w.Write([]byte(`{"number":42,"state":"open","title":"bug","labels":[{"name":"bug"}],"assignees":[{"login":"alice"}],"body":"details"}`))
		case r.URL.Path == "/repos/acme/widgets/issues":
			if got := r.URL.Query().Get("labels"); got != "bug" {
				t.Errorf("labels query = %q, want bug", got)
			}
			w.Write([]byte(`[{"number":42,"state":"open","title":"bug"},{"number":43,"state":"open","title":"pr","pull_request":{}}]`))
		default:
			http.NotFound(w, r)
		}
	})

	is, err := callRead(t, c, ToolIssueGet, map[string]any{"number": float64(42)})
	if err != nil {
		t.Fatalf("issue_get: %v", err)
	}
	if is["title"] != "bug" || is["state"] != "open" {
		t.Errorf("issue = %v", is)
	}
	labels, _ := is["labels"].([]any)
	if len(labels) != 1 || labels[0] != "bug" {
		t.Errorf("labels = %v, want [bug]", is["labels"])
	}

	list, err := callRead(t, c, ToolIssueList, map[string]any{"label": "bug", "state": "open", "limit": float64(1)})
	if err != nil {
		t.Fatalf("issue_list: %v", err)
	}
	issues, _ := list["issues"].([]any)
	if len(issues) != 1 {
		t.Fatalf("issues = %v, want 1 (limit 1)", list["issues"])
	}
	first := issues[0].(map[string]any)
	if first["number"] != float64(42) {
		t.Errorf("issues[0] = %v, want #42", first)
	}
}

// TestReadToolHTTPErrorIsSurfaced pins the fail-closed read: a 404/403 is the
// tool's error (no silent empty result), and the token never appears in it.
func TestReadToolHTTPErrorIsSurfaced(t *testing.T) {
	tok := testToken(t)
	c := readServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	_, err := readTool(t, c, ToolPRGet).Handler(context.Background(), map[string]any{"number": float64(7)})
	if err == nil {
		t.Fatal("a 404 must be an error, not an empty result")
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatalf("the error leaked the token: %v", err)
	}
}

// TestReadToolsAreReadOnlyAndNamespaced pins each read descriptor's shape: the
// github namespace and AccessReadOnly (ADR 0020 decision 5).
func TestReadToolsAreReadOnlyAndNamespaced(t *testing.T) {
	c := New(Config{Credential: "GITHUB_TOKEN", Repository: "acme/widgets"})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	reads := map[string]bool{ToolPRGet: true, ToolPRChecks: true, ToolPRReviews: true, ToolIssueGet: true, ToolIssueList: true}
	seen := 0
	for _, tl := range tools {
		if !reads[tl.Def.Name] {
			continue
		}
		seen++
		if got := tl.Def.Namespace(); got != "github" {
			t.Errorf("%s namespace = %q, want github", tl.Def.Name, got)
		}
		if tl.Def.Access != tool.AccessReadOnly {
			t.Errorf("%s access = %v, want AccessReadOnly", tl.Def.Name, tl.Def.Access)
		}
	}
	if seen != len(reads) {
		t.Fatalf("saw %d read tools, want %d", seen, len(reads))
	}
}
