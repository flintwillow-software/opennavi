package huly

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// Milestone tools (NAVI-1030): the worker loop lives in Huly, and the plan now
// lives in **milestones** (NAVI-1036 deprecated epic issues). A worker picking
// work needs to read which milestone an issue is in, list the milestones of a
// project, and set or clear the milestone on an issue — the surfaces it touches
// alongside the issue tools.
//
// The Huly milestone is `tracker:class:Milestone` with `label`, `status`
// (0 planned, 1 in-progress, 2 completed, 3 canceled), `targetDate` (ms) and a
// `space` pointing at the project. An issue references its milestone by id in
// the `milestone` field; writing it is a TxUpdateDoc of that field.

const (
	// ToolMilestoneList lists a project's milestones.
	ToolMilestoneList = "huly_milestone_list"
	// ToolMilestoneGet reads one milestone.
	ToolMilestoneGet = "huly_milestone_get"
	// ToolIssueMilestone reads an issue's milestone (or says it has none).
	ToolIssueMilestone = "huly_issue_milestone"
	// ToolIssueMilestoneSet sets or clears an issue's milestone.
	ToolIssueMilestoneSet = "huly_issue_milestone_set"
)

// classMilestone is Huly's milestone document class.
const classMilestone = "tracker:class:Milestone"

// milestoneStatusNames maps the stored milestone status int to the name the
// tool returns (the Huly MCP's vocabulary: planned / in-progress / completed /
// canceled).
func milestoneStatusName(v any) string {
	switch intFromAny(v) {
	case 0:
		return "planned"
	case 1:
		return "in-progress"
	case 2:
		return "completed"
	case 3:
		return "canceled"
	default:
		return ""
	}
}

// intFromAny reads a JSON number/int field leniently (float64 from JSON, or a
// Go int).
func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return -1
	}
}

func milestoneListDef() tool.Def {
	return tool.Def{
		Name: ToolMilestoneList,
		Description: "Lists a Huly project's milestones (label, status, target date), newest first. " +
			"Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(milestoneListSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "milestone"},
		Version:       "1.0.0",
		PromptSnippet: "huly_milestone_list: list a project's milestones",
		PromptGuidelines: []string{
			"The project is the project identifier (e.g. NAVI).",
			"A milestone is the container for work (there are no epic issues).",
		},
	}
}

func milestoneGetDef() tool.Def {
	return tool.Def{
		Name: ToolMilestoneGet,
		Description: "Reads one Huly milestone by id or label: label, status, target date, description." +
			" Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(milestoneGetSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "milestone"},
		Version:       "1.0.0",
		PromptSnippet: "huly_milestone_get: read one milestone by id or label",
		PromptGuidelines: []string{
			"Pass the milestone id (from huly_milestone_list) or its label.",
		},
	}
}

func issueMilestoneDef() tool.Def {
	return tool.Def{
		Name: ToolIssueMilestone,
		Description: "Reads the milestone an issue is in: the milestone's id, label, status and " +
			"target date, or null when the issue has no milestone. Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(issueMilestoneSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "milestone", "issue"},
		Version:       "1.0.0",
		PromptSnippet: "huly_issue_milestone: read an issue's milestone",
		PromptGuidelines: []string{
			"Address the issue by identifier (e.g. NAVI-1030) or id.",
			"A worker picking work reads the milestone an issue is in to know its plan and date.",
		},
	}
}

func issueMilestoneSetDef() tool.Def {
	return tool.Def{
		Name: ToolIssueMilestoneSet,
		Description: "Sets or clears the milestone on a Huly issue. Pass the milestone id or label; " +
			"pass an empty milestone (or null) to clear it. Returns what changed.",
		InputSchema:   parseSchema(issueMilestoneSetSchema),
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "milestone", "issue"},
		Version:       "1.0.0",
		PromptSnippet: "huly_issue_milestone_set: set or clear an issue's milestone",
		PromptGuidelines: []string{
			"Address the issue by identifier (e.g. NAVI-1030) or id; the milestone by id or label.",
			"An empty or omitted milestone clears it — no epic parent; a milestone is the container.",
			"The credential is never an argument.",
		},
	}
}

const milestoneListSchema = `{
	"type": "object",
	"required": ["project"],
	"properties": {
		"project": {"type": "string", "description": "Project identifier (e.g. NAVI)."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum milestones to return (default 50)."}
	},
	"additionalProperties": false
}`

const milestoneGetSchema = `{
	"type": "object",
	"properties": {
		"milestone": {"type": "string", "description": "The milestone id or its label."},
		"project": {"type": "string", "description": "Project identifier (optional; narrows a label lookup)."}
	},
	"required": ["milestone"],
	"additionalProperties": false
}`

const issueMilestoneSchema = `{
	"type": "object",
	"properties": {
		"issue": {"type": "string", "description": "The issue identifier (e.g. NAVI-1030) or its raw id."}
	},
	"required": ["issue"],
	"additionalProperties": false
}`

const issueMilestoneSetSchema = `{
	"type": "object",
	"properties": {
		"issue": {"type": "string", "description": "The issue identifier (e.g. NAVI-1030) or its raw id."},
		"milestone": {"type": ["string", "null"], "description": "The milestone id or label; empty or null clears it."}
	},
	"required": ["issue"],
	"additionalProperties": false
}`

// milestoneRows projects milestone documents to the tool result shape.
func milestoneRows(ms []map[string]any) []map[string]any {
	rows := make([]map[string]any, 0, len(ms))
	for _, m := range ms {
		rows = append(rows, map[string]any{
			"id":         stringField(m, "_id"),
			"label":      stringField(m, "label"),
			"status":     milestoneStatusName(m["status"]),
			"targetDate": m["targetDate"],
			"space":      stringField(m, "space"),
		})
	}
	return rows
}

// milestoneList lists a project's milestones.
func (c *Client) milestoneList(ctx context.Context, args map[string]any) (string, error) {
	project := strings.TrimSpace(stringArg(args, "project"))
	if project == "" {
		return "", fmt.Errorf("huly: project is required")
	}
	proj, err := c.findProject(ctx, project)
	if err != nil {
		return "", err
	}
	limit := intArg(args, "limit", 50)
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ms, err := c.findAll(ctx, classMilestone,
		map[string]any{"space": stringField(proj, "_id")},
		map[string]any{"limit": limit, "sort": map[string]any{"modifiedOn": -1}})
	if err != nil {
		return "", err
	}
	return encodeResult(map[string]any{"milestones": milestoneRows(ms), "project": project})
}

// findMilestone resolves a milestone by id or label, scoped to `space` (a
// project's _id) when non-empty. A milestone is a per-project document: the
// scope is what keeps a label lookup from resolving to another project's
// milestone in a multi-project workspace (write it onto an issue and the issue
// references a milestone of a different project).
func (c *Client) findMilestone(ctx context.Context, ref, space string) (map[string]any, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("huly: milestone is required")
	}
	// Try by id first.
	ms, err := c.findAll(ctx, classMilestone, map[string]any{"_id": ref}, map[string]any{"limit": 1})
	if err != nil {
		return nil, err
	}
	if len(ms) > 0 {
		if space != "" && stringField(ms[0], "space") != space {
			// An id naming another project's milestone is not a match for this
			// scope — fall through to the label lookup rather than silently
			// writing a cross-project reference.
			return nil, fmt.Errorf("huly: milestone %q is not in this project", ref)
		}
		return ms[0], nil
	}
	// Then by label, scoped to the project when known.
	query := map[string]any{"label": ref}
	if space != "" {
		query["space"] = space
	}
	ms, err = c.findAll(ctx, classMilestone, query, map[string]any{"limit": 1})
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, fmt.Errorf("huly: no milestone named %q", ref)
	}
	return ms[0], nil
}

// milestoneGet reads one milestone by id or label.
func (c *Client) milestoneGet(ctx context.Context, args map[string]any) (string, error) {
	space := ""
	if p := strings.TrimSpace(stringArg(args, "project")); p != "" {
		proj, err := c.findProject(ctx, p)
		if err != nil {
			return "", err
		}
		space = stringField(proj, "_id")
	}
	m, err := c.findMilestone(ctx, stringArg(args, "milestone"), space)
	if err != nil {
		return "", err
	}
	rows := milestoneRows([]map[string]any{m})
	row := rows[0]
	if desc := stringField(m, "description"); desc != "" {
		row["description"] = desc
	}
	return encodeResult(row)
}

// issueMilestone reads the milestone an issue is in.
func (c *Client) issueMilestone(ctx context.Context, args map[string]any) (string, error) {
	ref := strings.TrimSpace(stringArg(args, "issue"))
	if ref == "" {
		return "", fmt.Errorf("huly: issue is required")
	}
	issue, err := c.findIssue(ctx, ref)
	if err != nil {
		return "", err
	}
	mid := stringField(issue, "milestone")
	out := map[string]any{"issue": stringField(issue, "identifier"), "milestone": nil}
	if mid != "" {
		m, err := c.findMilestone(ctx, mid, stringField(issue, "space"))
		if err != nil {
			return "", err
		}
		out["milestone"] = milestoneRows([]map[string]any{m})[0]
	}
	return encodeResult(out)
}

// issueMilestoneSet sets or clears an issue's milestone (a TxUpdateDoc of the
// issue's `milestone` field).
func (c *Client) issueMilestoneSet(ctx context.Context, args map[string]any) (string, error) {
	ref := strings.TrimSpace(stringArg(args, "issue"))
	if ref == "" {
		return "", fmt.Errorf("huly: issue is required")
	}
	issue, err := c.findIssue(ctx, ref)
	if err != nil {
		return "", err
	}
	// A null or empty milestone clears it; anything else resolves to a milestone.
	var set any
	var label string
	if raw, ok := args["milestone"]; ok && raw != nil {
		if s := strings.TrimSpace(asString(raw)); s != "" {
			// Scope the milestone lookup to the issue's own project: a label is
			// not unique across projects, and a cross-project milestone on the
			// issue is the integrity bug this guards.
			m, err := c.findMilestone(ctx, s, stringField(issue, "space"))
			if err != nil {
				return "", err
			}
			set = stringField(m, "_id")
			label = stringField(m, "label")
		} else {
			set = nil
		}
	} else {
		set = nil
	}

	s, err := c.session(ctx)
	if err != nil {
		return "", err
	}
	transaction := map[string]any{
		"_id":         newID(),
		"_class":      classTxUpdateDoc,
		"space":       spaceTx,
		"objectId":    stringField(issue, "_id"),
		"objectClass": classIssue,
		"objectSpace": stringField(issue, "space"),
		"modifiedOn":  time.Now().UnixMilli(),
		"modifiedBy":  s.socialID,
		// Huly has no `$set`: a plain field map IS the assignment form.
		"operations": map[string]any{"milestone": set},
		"retrieve":   false,
	}
	if err := c.tx(ctx, transaction); err != nil {
		return "", err
	}
	return encodeResult(map[string]any{
		"ok": true, "issue": stringField(issue, "identifier"),
		"milestone": set, "label": label, "cleared": set == nil,
	})
}
