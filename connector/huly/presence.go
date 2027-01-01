package huly

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// Presence tools (NAVI-1030): who is online, and where people sit in Huly's
// virtual office. There are two surfaces, and they are different models:
//
//   - **User status** (`user-statuses`, 1 tool in the Huly MCP): a
//     `core:class:UserStatus` document per account, carrying `online` (bool)
//     and `user` (an ACCOUNT uuid, not a Person id). It is the live presence
//     record the Huly desktop/web client writes.
//   - **Virtual office** (`virtual-office`, 15 tools): the `love` plugin's
//     spatial model — `love:class:Floor`, `love:class:Room`, `love:class:Office`
//     (a personal office, `person` names its owner), `love:class:RoomInfo` (who
//     is in a room now) and `love:class:ParticipantInfo` (a person's position
//     in a room).
//
// This is a SLICE, not the 15-tool surface the Huly MCP carries: the read
// paths a worker actually touches — list presence, read one user's presence,
// and see who is in the office (rooms + active participants). The count on the
// issue is the slate, not a parity target (NAVI-1030).
//
// Every tool here is read-only: presence is observed, not driven. A navi's own
// presence is whatever its Huly account's client reports — the connector has no
// business forging an online flag for it.

const (
	// ToolPresenceList lists workspace presence records (online accounts).
	ToolPresenceList = "huly_presence_list"
	// ToolPresenceGet reads one account's presence record.
	ToolPresenceGet = "huly_presence_get"
	// ToolOfficeList lists the virtual office's floors and rooms.
	ToolOfficeList = "huly_office_list"
	// ToolOfficeParticipants lists who is currently in the virtual office.
	ToolOfficeParticipants = "huly_office_participants"
)

// Huly's presence and virtual-office classes.
const (
	classUserStatus      = "core:class:UserStatus"
	classOfficeFloor     = "love:class:Floor"
	classOfficeRoom      = "love:class:Room"
	classOffice          = "love:class:Office"
	classRoomInfo        = "love:class:RoomInfo"
	classParticipantInfo = "love:class:ParticipantInfo"
)

// ── tool definitions ───────────────────────────────────────────────────

func presenceListDef() tool.Def {
	return tool.Def{
		Name: ToolPresenceList,
		Description: "Lists Huly user presence records (account, online, last modified), optionally only the " +
			"online accounts or one account. Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(presenceListSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "presence"},
		Version:       "1.0.0",
		PromptSnippet: "huly_presence_list: list who is online in Huly",
		PromptGuidelines: []string{
			"Pass online=true to list only the currently connected accounts.",
			"The account is a Huly account uuid; names are resolved where the workspace knows them.",
		},
	}
}

func presenceGetDef() tool.Def {
	return tool.Def{
		Name: ToolPresenceGet,
		Description: "Reads one Huly account's presence record: online flag, last modified, and its display name. " +
			"Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(presenceGetSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "presence"},
		Version:       "1.0.0",
		PromptSnippet: "huly_presence_get: read one Huly account's presence",
		PromptGuidelines: []string{
			"Pass the account uuid (from huly_presence_list); a person name or id is not an account uuid.",
		},
	}
}

func officeListDef() tool.Def {
	return tool.Def{
		Name: ToolOfficeList,
		Description: "Lists the Huly virtual office: its floors and their rooms (id, name, type, floor, position). " +
			"Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(officeListSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "presence", "office"},
		Version:       "1.0.0",
		PromptSnippet: "huly_office_list: list the virtual office's floors and rooms",
		PromptGuidelines: []string{
			"Pass floor to narrow the rooms to one floor.",
			"A room with an owner `person` is a personal office; the rest are shared rooms.",
		},
	}
}

func officeParticipantsDef() tool.Def {
	return tool.Def{
		Name: ToolOfficeParticipants,
		Description: "Lists who is currently in the Huly virtual office: each participant's name, room, and the " +
			"rooms that are occupied. Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(officeParticipantsSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "presence", "office"},
		Version:       "1.0.0",
		PromptSnippet: "huly_office_participants: who is in the Huly virtual office",
		PromptGuidelines: []string{
			"Each participant carries a room id and a room name; a room id resolves from huly_office_list.",
			"Pass room to narrow to one room's participants.",
		},
	}
}

const presenceListSchema = `{
	"type": "object",
	"properties": {
		"online": {"type": "boolean", "description": "Only accounts with this online flag (true = connected)."},
		"user": {"type": "string", "description": "Only this Huly account uuid."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 500, "description": "Maximum records to return (default 200)."}
	},
	"additionalProperties": false
}`

const presenceGetSchema = `{
	"type": "object",
	"properties": {
		"user": {"type": "string", "description": "The Huly account uuid."}
	},
	"required": ["user"],
	"additionalProperties": false
}`

const officeListSchema = `{
	"type": "object",
	"properties": {
		"floor": {"type": "string", "description": "Only rooms on this floor id (optional)."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum rooms per floor (default 100)."}
	},
	"additionalProperties": false
}`

const officeParticipantsSchema = `{
	"type": "object",
	"properties": {
		"room": {"type": "string", "description": "Only participants in this room id (optional)."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 500, "description": "Maximum participants to return (default 200)."}
	},
	"additionalProperties": false
}`

// ── egress handlers ────────────────────────────────────────────────────

// presenceList lists the workspace's user-status records.
func (c *Client) presenceList(ctx context.Context, args map[string]any) (string, error) {
	limit := intArg(args, "limit", 200)
	if limit < 1 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	query := map[string]any{}
	if online, ok := args["online"].(bool); ok {
		query["online"] = online
	}
	if user := strings.TrimSpace(stringArg(args, "user")); user != "" {
		query["user"] = user
	}
	statuses, err := c.findAll(ctx, classUserStatus, query, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"modifiedOn": -1},
	})
	if err != nil {
		return "", err
	}
	accounts := make([]string, 0, len(statuses))
	for _, st := range statuses {
		accounts = appendUnique(accounts, stringField(st, "user"))
	}
	names, err := c.personNamesByAccount(ctx, accounts)
	if err != nil {
		return "", err
	}
	rows := make([]map[string]any, 0, len(statuses))
	for _, st := range statuses {
		user := stringField(st, "user")
		rows = append(rows, map[string]any{
			"id":         stringField(st, "_id"),
			"user":       user,
			"name":       names[user],
			"online":     st["online"],
			"modifiedOn": st["modifiedOn"],
		})
	}
	return encodeResult(map[string]any{"statuses": rows, "count": len(rows)})
}

// presenceGet reads one account's presence record.
func (c *Client) presenceGet(ctx context.Context, args map[string]any) (string, error) {
	user := strings.TrimSpace(stringArg(args, "user"))
	if user == "" {
		return "", fmt.Errorf("huly: user is required (a Huly account uuid)")
	}
	statuses, err := c.findAll(ctx, classUserStatus, map[string]any{"user": user}, map[string]any{"limit": 1})
	if err != nil {
		return "", err
	}
	if len(statuses) == 0 {
		// No record is a real answer: the account has never connected (or Huly
		// pruned its presence record). Report it as absence, not an error.
		return encodeResult(map[string]any{"user": user, "found": false})
	}
	names, err := c.personNamesByAccount(ctx, []string{user})
	if err != nil {
		return "", err
	}
	st := statuses[0]
	return encodeResult(map[string]any{
		"id":         stringField(st, "_id"),
		"user":       user,
		"name":       names[user],
		"online":     st["online"],
		"modifiedOn": st["modifiedOn"],
		"found":      true,
	})
}

// officeList lists the virtual office's floors and rooms.
func (c *Client) officeList(ctx context.Context, args map[string]any) (string, error) {
	limit := intArg(args, "limit", 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	floors, err := c.findAll(ctx, classOfficeFloor, nil, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"name": 1},
	})
	if err != nil {
		return "", err
	}
	floorID := strings.TrimSpace(stringArg(args, "floor"))
	roomQuery := map[string]any{}
	if floorID != "" {
		roomQuery["floor"] = floorID
	}
	// A room is a `love:class:Room`; a personal office is a `love:class:Office`
	// that extends Room and carries the `person` owner. Both classes are read — a
	// Room read may or may not include the Office subclass depending on the
	// instance — and an Office absent from the Room list is appended so a
	// personal office is never omitted.
	rooms, err := c.findAll(ctx, classOfficeRoom, roomQuery, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"name": 1},
	})
	if err != nil {
		return "", err
	}
	offices, err := c.findAll(ctx, classOffice, roomQuery, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"name": 1},
	})
	if err != nil {
		return "", err
	}
	// The Office class is what carries `person`; index it by id so a room row
	// that is a personal office picks up its owner and type.
	officeByID := make(map[string]map[string]any, len(offices))
	var owners []string
	for _, o := range offices {
		officeByID[stringField(o, "_id")] = o
		if p := stringField(o, "person"); p != "" {
			owners = appendUnique(owners, p)
		}
	}
	ownerNames, err := c.personNames(ctx, owners)
	if err != nil {
		return "", err
	}
	seenRoom := make(map[string]bool, len(rooms))
	for _, r := range rooms {
		seenRoom[stringField(r, "_id")] = true
	}
	rows := make([]map[string]any, 0, len(rooms)+len(offices))
	emit := func(r map[string]any) map[string]any {
		row := roomRow(r)
		if o, ok := officeByID[stringField(r, "_id")]; ok {
			if p := stringField(o, "person"); p != "" {
				row["owner"] = p
				row["ownerName"] = ownerNames[p]
			}
		}
		return row
	}
	for _, r := range rooms {
		rows = append(rows, emit(r))
	}
	for _, o := range offices {
		if !seenRoom[stringField(o, "_id")] {
			rows = append(rows, emit(o))
		}
	}
	floorRows := make([]map[string]any, 0, len(floors))
	for _, f := range floors {
		floorRows = append(floorRows, map[string]any{
			"id":   stringField(f, "_id"),
			"name": stringField(f, "name"),
		})
	}
	return encodeResult(map[string]any{"floors": floorRows, "rooms": rows, "count": len(rows)})
}

// officeParticipants lists who is currently in the virtual office.
func (c *Client) officeParticipants(ctx context.Context, args map[string]any) (string, error) {
	limit := intArg(args, "limit", 200)
	if limit < 1 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	query := map[string]any{}
	if room := strings.TrimSpace(stringArg(args, "room")); room != "" {
		query["room"] = room
	}
	participants, err := c.findAll(ctx, classParticipantInfo, query, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"name": 1},
	})
	if err != nil {
		return "", err
	}
	roomIDs := make([]string, 0, len(participants))
	personIDs := make([]string, 0, len(participants))
	for _, p := range participants {
		roomIDs = appendUnique(roomIDs, stringField(p, "room"))
		// A participant's `name` is usually carried on the document; when it is
		// not, resolve its `person` so the row is never nameless.
		if stringField(p, "name") == "" {
			personIDs = appendUnique(personIDs, stringField(p, "person"))
		}
	}
	personNames, err := c.personNames(ctx, personIDs)
	if err != nil {
		return "", err
	}
	roomNames := map[string]string{}
	if len(roomIDs) > 0 {
		ids := make([]any, 0, len(roomIDs))
		for _, id := range roomIDs {
			ids = append(ids, id)
		}
		for _, class := range []string{classOfficeRoom, classOffice} {
			rooms, err := c.findAll(ctx, class, map[string]any{"_id": map[string]any{"$in": ids}}, map[string]any{"limit": len(roomIDs)})
			if err != nil {
				return "", err
			}
			for _, r := range rooms {
				roomNames[stringField(r, "_id")] = stringField(r, "name")
			}
		}
	}
	rows := make([]map[string]any, 0, len(participants))
	for _, p := range participants {
		roomID := stringField(p, "room")
		name := stringField(p, "name")
		if name == "" {
			name = personNames[stringField(p, "person")]
		}
		row := map[string]any{
			"id":         stringField(p, "_id"),
			"name":       name,
			"person":     stringField(p, "person"),
			"room":       roomID,
			"roomName":   roomNames[roomID],
			"x":          p["x"],
			"y":          p["y"],
			"account":    stringField(p, "account"),
			"modifiedOn": p["modifiedOn"],
		}
		rows = append(rows, row)
	}
	return encodeResult(map[string]any{"participants": rows, "count": len(rows)})
}

// roomRow projects a virtual-office room document to the tool result shape.
func roomRow(r map[string]any) map[string]any {
	row := map[string]any{
		"id":      stringField(r, "_id"),
		"name":    stringField(r, "name"),
		"type":    r["type"],
		"floor":   stringField(r, "floor"),
		"private": r["private"],
		"access":  r["access"],
	}
	if x, ok := r["x"]; ok {
		row["position"] = map[string]any{
			"x": x, "y": r["y"], "width": r["width"], "height": r["height"],
		}
	}
	if d := stringField(r, "description"); d != "" {
		row["description"] = d
	}
	return row
}
