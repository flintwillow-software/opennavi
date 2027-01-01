package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// Read tools (NAVI-959): the GitHub connector could only POST a comment; it
// could not answer "is my PR open, merged, or closed?" or read its checks.
// Two green PRs (#621, #635) were closed unmerged and the worker never noticed.
//
// These are the READ half of the tool set, built the way connector/huly/
// issue_tools.go is: an ordinary tool.Def, an egress handler over the
// connector's existing client, added explicitly by the author via SendTools.
// They never take a credential argument — the connector resolves the token
// itself.

const (
	// ToolPRGet reads one pull request's state: open/closed, merged,
	// mergeable, base/head, title, draft.
	ToolPRGet = "github_pr_get"
	// ToolPRChecks reads the check runs for a pull request (its head sha).
	ToolPRChecks = "github_pr_checks"
	// ToolPRReviews reads a pull request's reviews (verdict + body).
	ToolPRReviews = "github_pr_reviews"
	// ToolIssueGet reads one issue.
	ToolIssueGet = "github_issue_get"
	// ToolIssueList lists issues/PRs of a repository, filtered.
	ToolIssueList = "github_issue_list"
)

// get issues a GET against the GitHub API with the connector's credential and
// decodes the JSON body into out. The credential is a header, never a URL
// parameter, log line, or error string — the same discipline as comment.
func (c *client) get(ctx context.Context, path string, out any) error {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return err
	}
	url := c.base + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("github: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "opennavi")

	resp, err := c.http.Do(req)
	if err != nil {
		// Deliberately not wrapping the request: a transport error must not be
		// able to echo the Authorization header into the transcript.
		return fmt.Errorf("github: GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("github: GET %s: http %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("github: decode %s: %w", path, err)
		}
	}
	return nil
}

// repoPath returns the /repos/{repo} prefix for the call's repository (the
// argument override, else the configured default).
func (c *client) repoPath(args map[string]any) (string, error) {
	repo, err := c.repositoryFor(args)
	if err != nil {
		return "", err
	}
	return "/repos/" + repo, nil
}

// prGet reads a pull request.
func (c *client) prGet(ctx context.Context, args map[string]any) (string, error) {
	prefix, err := c.repoPath(args)
	if err != nil {
		return "", err
	}
	num, err := intArg(args, "number")
	if err != nil {
		return "", err
	}
	var pr struct {
		Number    int    `json:"number"`
		State     string `json:"state"`
		Merged    bool   `json:"merged"`
		Mergeable *bool  `json:"mergeable"`
		Draft     bool   `json:"draft"`
		Title     string `json:"title"`
		HTMLURL   string `json:"html_url"`
		Base      struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d", prefix, num), &pr); err != nil {
		return "", err
	}
	out := map[string]any{
		"number": pr.Number, "state": pr.State, "merged": pr.Merged,
		"draft": pr.Draft, "title": pr.Title, "url": pr.HTMLURL,
		"base": pr.Base.Ref, "head": pr.Head.Ref, "head_sha": pr.Head.SHA,
	}
	if pr.Mergeable != nil {
		out["mergeable"] = *pr.Mergeable
	}
	blob, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("github: encode result: %w", err)
	}
	return string(blob), nil
}

// prChecks reads the check runs for a pull request's head commit. It reads the
// PR first to get the head sha (a caller may also pass `ref`).
func (c *client) prChecks(ctx context.Context, args map[string]any) (string, error) {
	prefix, err := c.repoPath(args)
	if err != nil {
		return "", err
	}
	ref, _ := args["ref"].(string)
	if strings.TrimSpace(ref) == "" {
		num, err := intArg(args, "number")
		if err != nil {
			return "", err
		}
		var pr struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		}
		if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d", prefix, num), &pr); err != nil {
			return "", err
		}
		ref = pr.Head.SHA
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("github: github_pr_checks needs a PR number or a ref")
	}
	var runs struct {
		TotalCount int `json:"total_count"`
		CheckRuns  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
		} `json:"check_runs"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", prefix, url.PathEscape(ref)), &runs); err != nil {
		return "", err
	}
	checks := make([]map[string]any, 0, len(runs.CheckRuns))
	for _, r := range runs.CheckRuns {
		checks = append(checks, map[string]any{
			"name": r.Name, "status": r.Status, "conclusion": r.Conclusion, "url": r.HTMLURL,
		})
	}
	blob, err := json.Marshal(map[string]any{"ref": ref, "total_count": runs.TotalCount, "checks": checks})
	if err != nil {
		return "", fmt.Errorf("github: encode result: %w", err)
	}
	return string(blob), nil
}

// prReviews reads a pull request's reviews (verdict + body + author).
func (c *client) prReviews(ctx context.Context, args map[string]any) (string, error) {
	prefix, err := c.repoPath(args)
	if err != nil {
		return "", err
	}
	num, err := intArg(args, "number")
	if err != nil {
		return "", err
	}
	var revs []struct {
		State string `json:"state"`
		Body  string `json:"body"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", prefix, num), &revs); err != nil {
		return "", err
	}
	out := make([]map[string]any, 0, len(revs))
	for _, r := range revs {
		out = append(out, map[string]any{"state": r.State, "body": r.Body, "author": r.User.Login})
	}
	blob, err := json.Marshal(map[string]any{"number": num, "reviews": out})
	if err != nil {
		return "", fmt.Errorf("github: encode result: %w", err)
	}
	return string(blob), nil
}

// issueGet reads one issue.
func (c *client) issueGet(ctx context.Context, args map[string]any) (string, error) {
	prefix, err := c.repoPath(args)
	if err != nil {
		return "", err
	}
	num, err := intArg(args, "number")
	if err != nil {
		return "", err
	}
	var is struct {
		Number  int    `json:"number"`
		State   string `json:"state"`
		Title   string `json:"title"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		Body string `json:"body"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/issues/%d", prefix, num), &is); err != nil {
		return "", err
	}
	labels := make([]string, 0, len(is.Labels))
	for _, l := range is.Labels {
		labels = append(labels, l.Name)
	}
	assignees := make([]string, 0, len(is.Assignees))
	for _, a := range is.Assignees {
		assignees = append(assignees, a.Login)
	}
	blob, err := json.Marshal(map[string]any{
		"number": is.Number, "state": is.State, "title": is.Title, "url": is.HTMLURL,
		"labels": labels, "assignees": assignees, "body": is.Body,
	})
	if err != nil {
		return "", fmt.Errorf("github: encode result: %w", err)
	}
	return string(blob), nil
}

// issueList lists a repository's issues/PRs, filtered by state/label and
// bounded by a limit (default 20, max 100).
func (c *client) issueList(ctx context.Context, args map[string]any) (string, error) {
	prefix, err := c.repoPath(args)
	if err != nil {
		return "", err
	}
	state, _ := args["state"].(string)
	if strings.TrimSpace(state) == "" {
		state = "open"
	}
	q := url.Values{}
	q.Set("state", state)
	q.Set("per_page", "100")
	if label, _ := args["label"].(string); strings.TrimSpace(label) != "" {
		q.Set("labels", strings.TrimSpace(label))
	}
	var issues []struct {
		Number      int    `json:"number"`
		State       string `json:"state"`
		Title       string `json:"title"`
		PullRequest *struct {
		} `json:"pull_request"`
	}
	if err := c.get(ctx, prefix+"/issues?"+q.Encode(), &issues); err != nil {
		return "", err
	}
	limit := 20
	if n, err := intArg(args, "limit"); err == nil && n > 0 {
		limit = n
	}
	if limit > 100 {
		limit = 100
	}
	out := make([]map[string]any, 0, len(issues))
	for _, is := range issues {
		if len(out) >= limit {
			break
		}
		out = append(out, map[string]any{
			"number": is.Number, "state": is.State, "title": is.Title,
			"is_pr": is.PullRequest != nil,
		})
	}
	blob, err := json.Marshal(map[string]any{"issues": out, "limit": limit})
	if err != nil {
		return "", fmt.Errorf("github: encode result: %w", err)
	}
	return string(blob), nil
}

// The five read descriptors. Each is an ordinary egress tool: read-only
// Access, a real schema, capture_response recovery (a GET is idempotent, but
// the contract is the response), and the github_ namespace.

func prGetDef() tool.Def {
	return readDef(ToolPRGet,
		"Reads a GitHub pull request's state: open/closed, merged, mergeable, draft, base/head branches, and the head sha. Read-only.",
		`{"type":"object","required":["number"],"properties":{"number":{"type":"integer","minimum":1,"description":"Pull request number."},"repository":{"type":"string","description":"owner/name; defaults to the configured repository."}},"additionalProperties":false}`,
		"github_pr_get: read a pull request's state (open/closed, merged, mergeable)",
		[]string{
			"A closed, unmerged PR reads state=closed and merged=false — check this before reporting a PR ready.",
			"The head_sha is what github_pr_checks reads.",
		})
}

func prChecksDef() tool.Def {
	return readDef(ToolPRChecks,
		"Reads the check runs for a GitHub pull request's head commit (or a given ref): name, status, conclusion. Read-only.",
		`{"type":"object","properties":{"number":{"type":"integer","minimum":1,"description":"Pull request number (its head sha is looked up)."},"ref":{"type":"string","description":"A commit sha/ref to read checks for, instead of a PR number."},"repository":{"type":"string","description":"owner/name; defaults to the configured repository."}},"additionalProperties":false}`,
		"github_pr_checks: read a PR's check runs (conclusions)",
		[]string{
			"Pass a PR number; the tool reads the head sha first. Or pass a ref directly.",
			"conclusion is success, failure, neutral, cancelled, skipped, timed_out, or null while still running.",
		})
}

func prReviewsDef() tool.Def {
	return readDef(ToolPRReviews,
		"Reads a GitHub pull request's reviews: verdict (APPROVED, CHANGES_REQUESTED, ...), body, and author. Read-only.",
		`{"type":"object","required":["number"],"properties":{"number":{"type":"integer","minimum":1,"description":"Pull request number."},"repository":{"type":"string","description":"owner/name; defaults to the configured repository."}},"additionalProperties":false}`,
		"github_pr_reviews: read a PR's review verdicts",
		[]string{
			"A CHANGES_REQUESTED review means the PR has not been revised — address it before reporting ready.",
		})
}

func issueGetDef() tool.Def {
	return readDef(ToolIssueGet,
		"Reads a GitHub issue: state, title, labels, assignees, and body. Read-only.",
		`{"type":"object","required":["number"],"properties":{"number":{"type":"integer","minimum":1,"description":"Issue number."},"repository":{"type":"string","description":"owner/name; defaults to the configured repository."}},"additionalProperties":false}`,
		"github_issue_get: read a GitHub issue",
		[]string{"The body is truncated by GitHub at its own limits; use the URL to read more."})
}

func issueListDef() tool.Def {
	return readDef(ToolIssueList,
		"Lists a GitHub repository's issues (and pull requests) filtered by state and label, bounded. Read-only.",
		`{"type":"object","properties":{"state":{"type":"string","enum":["open","closed","all"],"description":"Issue state (default open)."},"label":{"type":"string","description":"Comma-separated label filter."},"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Max results (default 20)."},"repository":{"type":"string","description":"owner/name; defaults to the configured repository."}},"additionalProperties":false}`,
		"github_issue_list: list a repository's issues (filtered)",
		[]string{"The list is bounded (default 20, max 100); a short list is not none."})
}

// readDef builds the shared shape of a read-only egress descriptor.
func readDef(name, desc, schema, snippet string, guidelines []string) tool.Def {
	s, err := tool.ParseSchema(json.RawMessage(schema))
	if err != nil {
		panic(fmt.Sprintf("github: %s schema: %v", name, err))
	}
	return tool.Def{
		Name:          name,
		Description:   desc,
		InputSchema:   s,
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"github", "egress", "read"},
		Version:       "1.0.0",
		PromptSnippet: snippet,
		PromptGuidelines: append([]string{
			"Never pass a token or credential as an argument — the connector resolves it itself.",
		}, guidelines...),
	}
}
