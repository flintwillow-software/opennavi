package huly

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// Chat tools (NAVI-1030): Huly's `channels` surface. Verified against the live
// Huly model (platform v0.7.426) rather than assumed:
//
//   - A workspace channel is a `chunter:class:Channel`; a direct message is a
//     SEPARATE class, `chunter:class:DirectMessage` (they share the
//     `chunter:class:ChunterSpace` base). Both carry `name`, `topic`, and a
//     `members` list of **account uuids** — not Person ids, so naming a member
//     resolves through `contact:class:Person.personUuid`.
//   - A channel message is a `chunter:class:ChatMessage` whose `space` and
//     `attachedTo` are the channel's `_id`, `collection` `messages`, and
//     `attachedToClass` `chunter:class:Channel`. An issue comment is the SAME
//     class with a `tracker:class:Issue` parent — the parent's class is what
//     tells the two apart.
//   - A thread reply is a `chunter:class:ThreadMessage` (a ChatMessage subclass)
//     attached to the parent MESSAGE, in the parent's `replies` collection,
//     with `objectId`/`objectClass` pointing back at the channel.
//   - A reaction is an `activity:class:Reaction` attached to the message, in its
//     `reactions` collection, carrying `emoji` and `createBy`.
//
// The tools are the five the issue names — list channels, read messages, post,
// reply in a thread, react. The count is the slate, not a parity target: the
// Huly MCP's `channels` category carries 39 tools and these are the ones a
// worker actually touches.
//
// Egress writes are execute-level, like every other Huly write (ADR 0020); the
// reads are read-only so a read-only navi can still read chat.

const (
	// ToolChannelList lists a workspace's channels and direct messages.
	ToolChannelList = "huly_channel_list"
	// ToolChannelRead reads the messages of a channel or DM.
	ToolChannelRead = "huly_channel_read"
	// ToolChatPost posts a message to a channel or DM.
	ToolChatPost = "huly_chat_post"
	// ToolChatReply replies to a message in a thread.
	ToolChatReply = "huly_chat_reply"
	// ToolChatReact adds or removes an emoji reaction on a message.
	ToolChatReact = "huly_chat_react"
)

// Huly's chunter (chat) and activity classes, and the collections a message
// hangs off.
const (
	classChannel       = "chunter:class:Channel"
	classDirectMessage = "chunter:class:DirectMessage"
	classThreadMessage = "chunter:class:ThreadMessage"
	classReaction      = "activity:class:Reaction"
	// classActivityMessage is the reaction's parent class: a ChatMessage is an
	// ActivityMessage subclass, and that is the class Huly's own client attaches
	// a reaction under.
	classActivityMessage = "activity:class:ActivityMessage"

	collectionMessages  = "messages"
	collectionReplies   = "replies"
	collectionReactions = "reactions"
)

// ── tool definitions ───────────────────────────────────────────────────

func channelListDef() tool.Def {
	return tool.Def{
		Name: ToolChannelList,
		Description: "Lists the Huly workspace's channels and direct messages (id, name, direct, members, " +
			"topic). Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(channelListSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "chat", "channel"},
		Version:       "1.0.0",
		PromptSnippet: "huly_channel_list: list Huly channels and direct messages",
		PromptGuidelines: []string{
			"A `direct` entry is a DM; a named one is a workspace channel.",
			"Members are resolved to person names where the workspace knows them.",
		},
	}
}

func channelReadDef() tool.Def {
	return tool.Def{
		Name: ToolChannelRead,
		Description: "Reads the messages of a Huly channel or direct message, oldest first, optionally only " +
			"after a time and/or only the thread replies to one message. Read-only; the credential is never an argument.",
		InputSchema:   parseSchema(channelReadSchema),
		OutputFormat:  "json",
		Access:        tool.AccessReadOnly,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "chat", "message"},
		Version:       "1.0.0",
		PromptSnippet: "huly_channel_read: read a Huly channel's or DM's messages",
		PromptGuidelines: []string{
			"Address the channel by name (e.g. general) or id; a DM is addressed by its id.",
			"Pass a thread id to read only the replies to one message.",
			"The result is bounded (limit, default 50, max 200); narrow it rather than fetching everything.",
		},
	}
}

func chatPostDef() tool.Def {
	return tool.Def{
		Name: ToolChatPost,
		Description: "Posts a message to a Huly channel or direct message and returns the created message's id. " +
			"Requires the connector's credential; the token is never an argument.",
		InputSchema:   parseSchema(chatPostSchema),
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "chat", "message"},
		Version:       "1.0.0",
		PromptSnippet: "huly_chat_post: post a message to a Huly channel or DM",
		PromptGuidelines: []string{
			"Write the message as you would post it by hand — it is visible to the whole channel.",
			"Address the channel by name or id; a DM is addressed by its id.",
			"Never pass a token or credential as an argument — the connector resolves it itself.",
		},
	}
}

func chatReplyDef() tool.Def {
	return tool.Def{
		Name: ToolChatReply,
		Description: "Replies to a message in a Huly channel's thread and returns the created reply's id. " +
			"Requires the connector's credential; the token is never an argument.",
		InputSchema:   parseSchema(chatReplySchema),
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "chat", "message"},
		Version:       "1.0.0",
		PromptSnippet: "huly_chat_reply: reply to a message in a Huly thread",
		PromptGuidelines: []string{
			"The message is addressed by its id (from huly_channel_read); the channel is resolved from the message.",
			"Never pass a token or credential as an argument — the connector resolves it itself.",
		},
	}
}

func chatReactDef() tool.Def {
	return tool.Def{
		Name: ToolChatReact,
		Description: "Adds or removes an emoji reaction on a Huly message. Returns what changed. " +
			"Requires the connector's credential; the token is never an argument.",
		InputSchema:   parseSchema(chatReactSchema),
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"huly", "egress", "chat", "reaction"},
		Version:       "1.0.0",
		PromptSnippet: "huly_chat_react: add or remove a reaction on a Huly message",
		PromptGuidelines: []string{
			"The message is addressed by its id (from huly_channel_read).",
			"The emoji is the reaction's short name (e.g. thumbsup, eyes), not a raw character.",
		},
	}
}

const channelListSchema = `{
	"type": "object",
	"properties": {
		"includeDirect": {"type": "boolean", "description": "Include direct messages (default true)."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum entries to return (default 50)."}
	},
	"additionalProperties": false
}`

const channelReadSchema = `{
	"type": "object",
	"properties": {
		"channel": {"type": "string", "description": "The channel name (e.g. general) or its id (a DM by id)."},
		"thread": {"type": "string", "description": "Only the thread replies to this message id."},
		"after": {"type": "string", "description": "Only messages created after this RFC3339 time."},
		"limit": {"type": "integer", "minimum": 1, "maximum": 200, "description": "Maximum messages to return (default 50)."}
	},
	"required": ["channel"],
	"additionalProperties": false
}`

const chatPostSchema = `{
	"type": "object",
	"properties": {
		"channel": {"type": "string", "description": "The channel name (e.g. general) or its id."},
		"body": {"type": "string", "description": "The message text."}
	},
	"required": ["channel", "body"],
	"additionalProperties": false
}`

const chatReplySchema = `{
	"type": "object",
	"properties": {
		"message": {"type": "string", "description": "The message id to reply to in a thread."},
		"body": {"type": "string", "description": "The reply text."},
		"channel": {"type": "string", "description": "The channel name or id (optional; resolved from the message)."}
	},
	"required": ["message", "body"],
	"additionalProperties": false
}`

const chatReactSchema = `{
	"type": "object",
	"properties": {
		"message": {"type": "string", "description": "The message id to react to."},
		"emoji": {"type": "string", "description": "The reaction's short name (e.g. thumbsup, eyes)."},
		"remove": {"type": "boolean", "description": "Remove the reaction instead of adding it."}
	},
	"required": ["message", "emoji"],
	"additionalProperties": false
}`

// ── egress handlers ────────────────────────────────────────────────────

// channelList lists the workspace's channels (and, unless excluded, DMs), with
// each entry's members resolved to person names. Members are account uuids, so
// the name lookup goes through `personUuid`, not the Person `_id`.
func (c *Client) channelList(ctx context.Context, args map[string]any) (string, error) {
	limit := intArg(args, "limit", 50)
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	includeDirect := true
	if raw, ok := args["includeDirect"].(bool); ok {
		includeDirect = raw
	}
	chans, err := c.findAll(ctx, classChannel, nil, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"modifiedOn": -1},
	})
	if err != nil {
		return "", err
	}
	var dms []map[string]any
	if includeDirect {
		dms, err = c.findAll(ctx, classDirectMessage, nil, map[string]any{
			"limit": limit,
			"sort":  map[string]any{"modifiedOn": -1},
		})
		if err != nil {
			return "", err
		}
	}

	var accounts []string
	for _, ch := range chans {
		for _, id := range channelMemberIDs(ch) {
			accounts = appendUnique(accounts, id)
		}
	}
	for _, dm := range dms {
		for _, id := range channelMemberIDs(dm) {
			accounts = appendUnique(accounts, id)
		}
	}
	names, err := c.personNamesByAccount(ctx, accounts)
	if err != nil {
		return "", err
	}

	rows := make([]map[string]any, 0, len(chans)+len(dms))
	for _, ch := range chans {
		rows = append(rows, channelRow(ch, false, names))
	}
	for _, dm := range dms {
		rows = append(rows, channelRow(dm, true, names))
	}
	return encodeResult(map[string]any{"channels": rows, "count": len(rows)})
}

// channelRead reads a channel's messages, oldest first (a conversation reads
// forward), optionally limited to a thread's replies or to messages after a
// time. Each message is projected to its text, author name, time and reaction
// summary, so the model reads a conversation rather than document ids.
func (c *Client) channelRead(ctx context.Context, args map[string]any) (string, error) {
	ref := strings.TrimSpace(stringArg(args, "channel"))
	if ref == "" {
		return "", fmt.Errorf("huly: channel is required")
	}
	ch, direct, err := c.findChannel(ctx, ref)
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

	// A thread read is a ThreadMessage read attached to the parent message; a
	// channel read is the channel's ChatMessage collection keyed on `space`.
	class := classChatMessage
	query := map[string]any{"space": stringField(ch, "_id"), "collection": collectionMessages}
	if thread := strings.TrimSpace(stringArg(args, "thread")); thread != "" {
		class = classThreadMessage
		query = map[string]any{"attachedTo": thread, "space": stringField(ch, "_id")}
	}
	if after := strings.TrimSpace(stringArg(args, "after")); after != "" {
		at, err := time.Parse(time.RFC3339, after)
		if err != nil {
			return "", fmt.Errorf("huly: after must be RFC3339: %w", err)
		}
		query["createdOn"] = map[string]any{"$gt": at.UnixMilli()}
	}
	// The read is the MOST RECENT `limit` messages (or the most recent after
	// `after`), returned oldest-first so the conversation reads forward: sorting
	// ascending and limiting would return the first N messages ever written on a
	// busy channel — never the current conversation.
	sortDir := -1
	if _, bounded := query["createdOn"]; bounded {
		sortDir = 1
	}
	msgs, err := c.findAll(ctx, class, query, map[string]any{
		"limit": limit,
		"sort":  map[string]any{"createdOn": sortDir},
	})
	if err != nil {
		return "", err
	}
	if sortDir < 0 {
		// reverse into oldest-first order
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}

	// Authors are social ids; resolve each to a Person and then to a name.
	authorIDs, err := c.personIDsForSocial(ctx, socialIDsOf(msgs))
	if err != nil {
		return "", err
	}
	personIDs := make([]string, 0, len(authorIDs))
	for _, id := range authorIDs {
		if id != "" {
			personIDs = appendUnique(personIDs, id)
		}
	}
	persons, err := c.personNames(ctx, personIDs)
	if err != nil {
		return "", err
	}
	reactions, err := c.reactionsFor(ctx, chatMessageIDs(msgs))
	if err != nil {
		return "", err
	}
	// The channel row's members are account uuids too; resolve them the same way
	// channel_list does so the two reads agree.
	memberNames, err := c.personNamesByAccount(ctx, channelMemberIDs(ch))
	if err != nil {
		return "", err
	}
	rows := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		id := stringField(m, "_id")
		social := stringField(m, "createdBy")
		if social == "" {
			social = stringField(m, "modifiedBy")
		}
		personID := authorIDs[social]
		row := map[string]any{
			"id":         id,
			"text":       proseMirrorText(stringField(m, "message")),
			"author":     personID,
			"authorName": persons[personID],
			"createdOn":  m["createdOn"],
		}
		if n := toInt(m["replies"]); n > 0 {
			row["replies"] = n
		}
		if rx := reactions[id]; len(rx) > 0 {
			row["reactions"] = rx
		}
		rows = append(rows, row)
	}
	return encodeResult(map[string]any{
		"channel":  channelRow(ch, direct, memberNames),
		"messages": rows,
		"count":    len(rows),
	})
}

// chatPost posts a message to a channel (or a DM), returning the created
// message's id. A chat message is an attached document in the channel's
// `messages` collection — the same create-transaction shape an issue comment
// uses, with the channel as both space and parent.
func (c *Client) chatPost(ctx context.Context, args map[string]any) (string, error) {
	ref := strings.TrimSpace(stringArg(args, "channel"))
	body := strings.TrimSpace(stringArg(args, "body"))
	if ref == "" {
		return "", fmt.Errorf("huly: channel is required")
	}
	if body == "" {
		return "", fmt.Errorf("huly: body is required")
	}
	ch, direct, err := c.findChannel(ctx, ref)
	if err != nil {
		return "", err
	}
	return c.postMessage(ctx, ch, direct, body)
}

// chatReply replies to a message in its channel's thread. A reply is a
// ThreadMessage attached to the parent message in the parent's channel; the
// channel is resolved from the message when the caller does not name it, so a
// reply cannot land in a channel the parent is not part of.
func (c *Client) chatReply(ctx context.Context, args map[string]any) (string, error) {
	msgRef := strings.TrimSpace(stringArg(args, "message"))
	body := strings.TrimSpace(stringArg(args, "body"))
	if msgRef == "" {
		return "", fmt.Errorf("huly: message is required")
	}
	if body == "" {
		return "", fmt.Errorf("huly: body is required")
	}
	parent, err := c.findMessage(ctx, msgRef)
	if err != nil {
		return "", err
	}
	// A reply to a reply joins the same thread: ThreadMessage's host is the
	// root ChatMessage, which it names in `attachedTo`.
	root := parent
	if stringField(parent, "_class") == classThreadMessage {
		if tp := stringField(parent, "attachedTo"); tp != "" {
			root, err = c.findMessage(ctx, tp)
			if err != nil {
				return "", err
			}
		}
	}
	// The parent must live in a CHAT CHANNEL. findMessage reads the ChatMessage
	// class, which an issue comment also is, and a reply attached to an issue
	// comment would write a ThreadMessage into that comment's replies with the
	// PROJECT space as its object — so the parent's space is resolved to a
	// channel/DM and a parent that has none is refused.
	ch, direct, err := c.findChannel(ctx, stringField(root, "space"))
	if err != nil {
		return "", fmt.Errorf("huly: message %q is not in a chat channel: %w", msgRef, err)
	}
	chID := stringField(ch, "_id")
	if ref := strings.TrimSpace(stringArg(args, "channel")); ref != "" {
		named, _, err := c.findChannel(ctx, ref)
		if err != nil {
			return "", err
		}
		if stringField(named, "_id") != chID {
			return "", fmt.Errorf("huly: message %q is not in the channel %q", msgRef, ref)
		}
	}
	return c.postThreadReply(ctx, chID, channelLabel(ch), direct, root, body)
}

// postMessage creates one chat message in a channel/DM's `messages` collection.
func (c *Client) postMessage(ctx context.Context, ch map[string]any, direct bool, body string) (string, error) {
	s, err := c.session(ctx)
	if err != nil {
		return "", err
	}
	msgID := newID()
	transaction := map[string]any{
		"_id":             newID(),
		"_class":          classTxCreateDoc,
		"space":           spaceTx,
		"objectId":        msgID,
		"objectClass":     classChatMessage,
		"objectSpace":     stringField(ch, "_id"),
		"modifiedOn":      time.Now().UnixMilli(),
		"modifiedBy":      s.socialID,
		"createdBy":       s.socialID,
		"attributes":      map[string]any{"message": markup(body), "attachments": 0},
		"collection":      collectionMessages,
		"attachedTo":      stringField(ch, "_id"),
		"attachedToClass": channelClass(direct),
	}
	if err := c.tx(ctx, transaction); err != nil {
		return "", err
	}
	return encodeResult(map[string]any{
		"ok": true, "id": msgID, "channel": channelLabel(ch),
	})
}

// postThreadReply creates a ThreadMessage attached to the parent message in
// its channel's `replies` collection. The reply carries the channel's
// `objectId`/`objectClass` attributes, the shape Huly's own client writes.
func (c *Client) postThreadReply(ctx context.Context, channelID, channelLabel string, direct bool, parent map[string]any, body string) (string, error) {
	s, err := c.session(ctx)
	if err != nil {
		return "", err
	}
	replyID := newID()
	transaction := map[string]any{
		"_id":         newID(),
		"_class":      classTxCreateDoc,
		"space":       spaceTx,
		"objectId":    replyID,
		"objectClass": classThreadMessage,
		"objectSpace": channelID,
		"modifiedOn":  time.Now().UnixMilli(),
		"modifiedBy":  s.socialID,
		"createdBy":   s.socialID,
		"attributes": map[string]any{
			"message":     markup(body),
			"attachments": 0,
			"objectId":    channelID,
			"objectClass": channelClass(direct),
		},
		"collection":      collectionReplies,
		"attachedTo":      stringField(parent, "_id"),
		"attachedToClass": classChatMessage,
	}
	if err := c.tx(ctx, transaction); err != nil {
		return "", err
	}
	return encodeResult(map[string]any{
		"ok": true, "id": replyID,
		"message": stringField(parent, "_id"),
		"channel": channelLabel,
	})
}

// chatReact adds or removes an emoji reaction on a message. A reaction is an
// `activity:class:Reaction` in the message's `reactions` collection; adding one
// this account already gave is a no-op, and removing one that is not there is a
// no-op rather than an error.
func (c *Client) chatReact(ctx context.Context, args map[string]any) (string, error) {
	msgRef := strings.TrimSpace(stringArg(args, "message"))
	emoji := strings.TrimSpace(stringArg(args, "emoji"))
	if msgRef == "" {
		return "", fmt.Errorf("huly: message is required")
	}
	if emoji == "" {
		return "", fmt.Errorf("huly: emoji is required")
	}
	msg, err := c.findMessage(ctx, msgRef)
	if err != nil {
		return "", err
	}
	// A reaction can only attach to a CHAT message: findMessage reads the
	// ChatMessage class, which an issue comment also is, and a chat reaction
	// attached to an issue comment would write an activity:class:Reaction into
	// the comment's reactions collection with the project space. The parent's
	// space must resolve to a channel/DM.
	if _, _, err := c.findChannel(ctx, stringField(msg, "space")); err != nil {
		return "", fmt.Errorf("huly: message %q is not in a chat channel: %w", msgRef, err)
	}
	s, err := c.session(ctx)
	if err != nil {
		return "", err
	}
	remove := false
	if raw, ok := args["remove"].(bool); ok {
		remove = raw
	}
	// The account's own reaction is the one an add reuses and a remove deletes:
	// two accounts reacting with the same emoji are two reaction documents. The
	// reaction's `createBy` is a Person id, so the account's Person is the match
	// key.
	existing, err := c.findAll(ctx, classReaction, map[string]any{
		"attachedTo": stringField(msg, "_id"),
		"emoji":      emoji,
	}, map[string]any{"limit": 50})
	if err != nil {
		return "", err
	}
	mine := ""
	for _, r := range existing {
		creator := stringField(r, "createBy")
		if creator != "" && creator == s.personID {
			mine = stringField(r, "_id")
			break
		}
		if creator == "" && stringField(r, "createdBy") == s.socialID {
			mine = stringField(r, "_id")
			break
		}
	}
	if remove {
		if mine == "" {
			return encodeResult(map[string]any{
				"ok": true, "message": stringField(msg, "_id"), "emoji": emoji,
				"removed": false, "reason": "no reaction to remove",
			})
		}
		transaction := map[string]any{
			"_id":         newID(),
			"_class":      classTxRemoveDoc,
			"space":       spaceTx,
			"objectId":    mine,
			"objectClass": classReaction,
			"objectSpace": messageSpace(msg),
			"modifiedOn":  time.Now().UnixMilli(),
			"modifiedBy":  s.socialID,
		}
		if err := c.tx(ctx, transaction); err != nil {
			return "", err
		}
		return encodeResult(map[string]any{
			"ok": true, "message": stringField(msg, "_id"), "emoji": emoji,
			"removed": true, "id": mine,
		})
	}
	if mine != "" {
		return encodeResult(map[string]any{
			"ok": true, "message": stringField(msg, "_id"), "emoji": emoji,
			"id": mine, "added": false, "reason": "already reacted",
		})
	}
	reactionID := newID()
	transaction := map[string]any{
		"_id":             newID(),
		"_class":          classTxCreateDoc,
		"space":           spaceTx,
		"objectId":        reactionID,
		"objectClass":     classReaction,
		"objectSpace":     messageSpace(msg),
		"modifiedOn":      time.Now().UnixMilli(),
		"modifiedBy":      s.socialID,
		"createdBy":       s.socialID,
		"attributes":      map[string]any{"emoji": emoji, "createBy": s.personID},
		"collection":      collectionReactions,
		"attachedTo":      stringField(msg, "_id"),
		"attachedToClass": classActivityMessage,
	}
	if err := c.tx(ctx, transaction); err != nil {
		return "", err
	}
	return encodeResult(map[string]any{
		"ok": true, "message": stringField(msg, "_id"), "emoji": emoji,
		"id": reactionID, "added": true,
	})
}

// ── lookups ─────────────────────────────────────────────────────────────

// findChannel resolves a channel or DM by name (case-insensitive) or by id.
// A DM has no name, so it is addressed by its id. `direct` reports which class
// it resolved to.
func (c *Client) findChannel(ctx context.Context, ref string) (map[string]any, bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, false, fmt.Errorf("huly: channel is required")
	}
	// A DM is a separate class, so an id lookup tries both.
	for _, candidate := range []struct {
		class  string
		direct bool
	}{{classChannel, false}, {classDirectMessage, true}} {
		chans, err := c.findAll(ctx, candidate.class, map[string]any{"_id": ref}, map[string]any{"limit": 1})
		if err != nil {
			return nil, false, err
		}
		if len(chans) > 0 {
			return chans[0], candidate.direct, nil
		}
	}
	// Then by name among the named channels, case-insensitively: channel names
	// are unique per workspace and the model usually holds the name from a list.
	all, err := c.findAll(ctx, classChannel, nil, map[string]any{"limit": 200})
	if err != nil {
		return nil, false, err
	}
	for _, ch := range all {
		if strings.EqualFold(stringField(ch, "name"), ref) {
			return ch, false, nil
		}
	}
	return nil, false, fmt.Errorf("huly: no channel %q", ref)
}

// findMessage resolves a chat message (a channel message or a thread reply) by
// id. Both classes are queried: a live Huly's find-all on ChatMessage returns
// the ThreadMessage subclass too, but relying on that only for some instances
// would make a reply unfindable on one that does not.
func (c *Client) findMessage(ctx context.Context, ref string) (map[string]any, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("huly: message is required")
	}
	msgs, err := c.findAll(ctx, classChatMessage, map[string]any{"_id": ref}, map[string]any{"limit": 1})
	if err != nil {
		return nil, err
	}
	if len(msgs) > 0 {
		return msgs[0], nil
	}
	replies, err := c.findAll(ctx, classThreadMessage, map[string]any{"_id": ref}, map[string]any{"limit": 1})
	if err != nil {
		return nil, err
	}
	if len(replies) > 0 {
		return replies[0], nil
	}
	return nil, fmt.Errorf("huly: no message %q", ref)
}

// reactionsFor reads the reactions of a set of messages, grouped by the message
// each is attached to and reduced to an emoji → count summary, so a channel
// read shows the reaction summary without a second RPC per message.
func (c *Client) reactionsFor(ctx context.Context, messageIDs []string) (map[string][]map[string]any, error) {
	out := map[string][]map[string]any{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	ids := make([]any, 0, len(messageIDs))
	for _, id := range messageIDs {
		ids = append(ids, id)
	}
	rx, err := c.findAll(ctx, classReaction,
		map[string]any{"attachedTo": map[string]any{"$in": ids}}, map[string]any{"limit": 500})
	if err != nil {
		return nil, err
	}
	counts := map[string]map[string]int{}
	for _, r := range rx {
		parent := stringField(r, "attachedTo")
		emoji := stringField(r, "emoji")
		if emoji == "" {
			continue
		}
		if counts[parent] == nil {
			counts[parent] = map[string]int{}
		}
		counts[parent][emoji]++
	}
	for parent, byEmoji := range counts {
		emojis := make([]string, 0, len(byEmoji))
		for e := range byEmoji {
			emojis = append(emojis, e)
		}
		sort.Strings(emojis)
		rows := make([]map[string]any, 0, len(emojis))
		for _, e := range emojis {
			rows = append(rows, map[string]any{"emoji": e, "count": byEmoji[e]})
		}
		out[parent] = rows
	}
	return out, nil
}

// personNamesByAccount maps ACCOUNT uuids to person names. A channel's `members`
// list holds account uuids, and a Person's `personUuid` is the account uuid it
// belongs to — the same field the session's own Person is resolved by.
func (c *Client) personNamesByAccount(ctx context.Context, accountUUIDs []string) (map[string]string, error) {
	names := map[string]string{}
	if len(accountUUIDs) == 0 {
		return names, nil
	}
	ids := make([]any, 0, len(accountUUIDs))
	for _, id := range accountUUIDs {
		ids = append(ids, id)
	}
	persons, err := c.findAll(ctx, classPerson,
		map[string]any{"personUuid": map[string]any{"$in": ids}},
		map[string]any{"limit": len(accountUUIDs)})
	if err != nil {
		return nil, err
	}
	for _, p := range persons {
		if uuid := stringField(p, "personUuid"); uuid != "" {
			names[uuid] = stringField(p, "name")
		}
	}
	return names, nil
}

// personIDsForSocial resolves a set of social ids to their Person ids into one
// map (one lookup per uncached author), returning socialID → personID. A social
// id with no Person maps to "" (the author is unknown), which the caller
// renders as an empty name rather than failing.
func (c *Client) personIDsForSocial(ctx context.Context, socialIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(socialIDs))
	for _, id := range socialIDs {
		pid, err := c.personIDForSocial(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = pid
	}
	return out, nil
}

// channelClass is the Huly class of a channel of the given kind.
func channelClass(direct bool) string {
	if direct {
		return classDirectMessage
	}
	return classChannel
}

// channelLabel is a channel's display label: its name, or its id for a DM.
func channelLabel(ch map[string]any) string {
	if name := stringField(ch, "name"); name != "" {
		return name
	}
	return stringField(ch, "_id")
}

// channelMemberIDs reads a channel's `members` list — bare account uuid strings.
func channelMemberIDs(ch map[string]any) []string {
	raw, _ := ch["members"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// channelRow projects a channel (or DM) document to the tool result shape.
func channelRow(ch map[string]any, direct bool, accountNames map[string]string) map[string]any {
	if direct || stringField(ch, "_class") == classDirectMessage {
		direct = true
	}
	row := map[string]any{
		"id":     stringField(ch, "_id"),
		"name":   stringField(ch, "name"),
		"direct": direct,
		"topic":  stringField(ch, "topic"),
	}
	if ids := channelMemberIDs(ch); len(ids) > 0 {
		names := make([]string, 0, len(ids))
		for _, id := range ids {
			if n, ok := accountNames[id]; ok && n != "" {
				names = append(names, n)
			} else {
				names = append(names, id)
			}
		}
		row["members"] = names
	}
	return row
}

// messageSpace is the space a message's child document (a reaction) lives in.
// A channel message's space IS the channel; a thread reply's space is the
// channel too, and falls back to the parent's.
func messageSpace(msg map[string]any) string {
	if s := stringField(msg, "space"); s != "" {
		return s
	}
	return stringField(msg, "attachedTo")
}

// socialIDsOf collects the distinct author social ids across messages.
func socialIDsOf(msgs []map[string]any) []string {
	var out []string
	for _, m := range msgs {
		social := stringField(m, "createdBy")
		if social == "" {
			social = stringField(m, "modifiedBy")
		}
		out = appendUnique(out, social)
	}
	return out
}

// chatMessageIDs pulls the `_id` of each message for a reactions lookup.
func chatMessageIDs(msgs []map[string]any) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if id := stringField(m, "_id"); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// appendUnique appends s to list when it is not already present.
func appendUnique(list []string, s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return list
	}
	for _, v := range list {
		if v == s {
			return list
		}
	}
	return append(list, s)
}
