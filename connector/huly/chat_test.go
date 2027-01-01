package huly

import (
	"context"
	"encoding/json"
	"testing"
)

// seedChat populates the fake with the chat and presence the tests read: two
// channels, a DM, a channel message, a thread reply, a reaction, a user status,
// and a virtual office (floor, room, personal office, one participant).
//
// The shapes mirror the live Huly model: channel members are ACCOUNT uuids, a
// channel message's `space` is the channel, a thread reply is a ThreadMessage
// attached to the message, a reaction is an activity:class:Reaction.
func seedChat(f *fakeHuly) {
	f.channels = []map[string]any{
		{"_id": "chunter:space:General", "_class": classChannel, "name": "general", "topic": "General Channel",
			"members": []any{"acct-uuid", "acct-other"}, "modifiedOn": 2000},
	}
	f.directMessages = []map[string]any{
		{"_id": "dm-1", "_class": classDirectMessage, "name": "",
			"members": []any{"acct-uuid", "acct-other"}, "modifiedOn": 1000},
	}
	// acct-other resolves to a second Person so member names are observable.
	f.persons = append(f.persons, map[string]any{
		"_id": "person-other", "name": "Alice", "personUuid": "acct-other",
	})
	f.socialIdentities = append(f.socialIdentities, map[string]any{
		"_id": "social-alice", "attachedTo": "person-other",
	})
	f.chatMessages = []map[string]any{
		{"_id": "msg-1", "_class": classChatMessage, "space": "chunter:space:General",
			"attachedTo": "chunter:space:General", "attachedToClass": classChannel,
			"collection": collectionMessages, "createdBy": "social-alice", "modifiedBy": "social-alice",
			"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"hello there","marks":[]}]}]}`,
			"createdOn": int64(1000), "replies": 1},
	}
	f.threadMessages = []map[string]any{
		{"_id": "reply-1", "_class": classThreadMessage, "space": "chunter:space:General",
			"attachedTo": "msg-1", "attachedToClass": classChatMessage, "collection": collectionReplies,
			"createdBy": "social-alice", "modifiedBy": "social-alice",
			"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"a reply","marks":[]}]}]}`,
			"createdOn": int64(2000)},
	}
	f.reactions = []map[string]any{
		{"_id": "rx-1", "_class": classReaction, "attachedTo": "msg-1", "emoji": "thumbsup",
			"createBy": "person-other", "space": "chunter:space:General"},
	}
	f.userStatuses = []map[string]any{
		{"_id": "us-1", "_class": classUserStatus, "user": "acct-uuid", "online": true, "modifiedOn": int64(3000)},
		{"_id": "us-2", "_class": classUserStatus, "user": "acct-other", "online": false, "modifiedOn": int64(2000)},
	}
	f.floors = []map[string]any{
		{"_id": "love:ids:MainFloor", "_class": classOfficeFloor, "name": "Main"},
	}
	f.rooms = []map[string]any{
		{"_id": "room-1", "_class": classOfficeRoom, "name": "War Room", "floor": "love:ids:MainFloor",
			"type": 1, "access": 1, "x": 0, "y": 0, "width": 3, "height": 3},
	}
	f.offices = []map[string]any{
		{"_id": "room-2", "_class": classOffice, "name": "", "floor": "love:ids:MainFloor",
			"type": 1, "access": 1, "person": "person-other", "x": 4, "y": 0, "width": 2, "height": 2},
	}
	f.participants = []map[string]any{
		{"_id": "part-1", "_class": classParticipantInfo, "name": "Alice", "person": "person-other",
			"room": "room-1", "x": 1, "y": 1, "account": "acct-other", "modifiedOn": int64(4000)},
	}
}

// callChat invokes one of the chat/presence tools and decodes its JSON result.
func callChat(t *testing.T, c *Connector, name string, args map[string]any) (map[string]any, error) {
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

// TestChannelListIncludesDMsAndMemberNames pins the channel read: a Channel and
// a DirectMessage are separate classes, both listed, members resolved from
// account uuids to person names.
func TestChannelListIncludesDMsAndMemberNames(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolChannelList, map[string]any{})
	if err != nil {
		t.Fatalf("channel_list: %v", err)
	}
	chans, _ := out["channels"].([]any)
	if len(chans) != 2 {
		t.Fatalf("channels = %d, want 2 (one channel + one DM): %v", len(chans), out)
	}
	var sawChannel, sawDM bool
	for _, raw := range chans {
		ch := raw.(map[string]any)
		if ch["direct"] == true {
			sawDM = true
			if ch["id"] != "dm-1" {
				t.Errorf("DM id = %v, want dm-1", ch["id"])
			}
		} else {
			sawChannel = true
			if ch["name"] != "general" {
				t.Errorf("channel name = %v, want general", ch["name"])
			}
			members, _ := ch["members"].([]any)
			joined := ""
			for _, m := range members {
				joined += m.(string) + ","
			}
			if joined != "bastilli,Alice," {
				t.Errorf("channel members = %q, want the resolved names of both accounts", joined)
			}
		}
	}
	if !sawChannel || !sawDM {
		t.Errorf("saw channel=%v dm=%v, want both", sawChannel, sawDM)
	}

	// includeDirect=false drops the DM.
	only, err := callChat(t, c, ToolChannelList, map[string]any{"includeDirect": false})
	if err != nil {
		t.Fatalf("channel_list no DM: %v", err)
	}
	if rows, _ := only["channels"].([]any); len(rows) != 1 {
		t.Errorf("channels with includeDirect=false = %d, want 1", len(rows))
	}
}

// TestChannelReadMessagesAndThread pins the read path: a channel's messages by
// `space`, with the author named and the reaction summary, and a thread read of
// the replies.
func TestChannelReadMessagesAndThread(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolChannelRead, map[string]any{"channel": "general"})
	if err != nil {
		t.Fatalf("channel_read: %v", err)
	}
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1 (the channel message, not the thread reply): %v", len(msgs), out)
	}
	// The channel row resolves member account uuids to names, the same way
	// channel_list does.
	chRow, _ := out["channel"].(map[string]any)
	if members, _ := chRow["members"].([]any); len(members) == 0 || members[0] == "acct-uuid" {
		t.Errorf("channel_read members = %v, want resolved names", chRow["members"])
	}
	msg := msgs[0].(map[string]any)
	if msg["text"] != "hello there" {
		t.Errorf("text = %v, want hello there", msg["text"])
	}
	if msg["authorName"] != "Alice" {
		t.Errorf("authorName = %v, want Alice", msg["authorName"])
	}
	if n, _ := msg["replies"].(float64); n != 1 {
		t.Errorf("replies = %v, want 1", msg["replies"])
	}
	rx, _ := msg["reactions"].([]any)
	if len(rx) != 1 || rx[0].(map[string]any)["emoji"] != "thumbsup" {
		t.Errorf("reactions = %v, want a thumbsup", msg["reactions"])
	}

	// A thread read returns the reply, not the parent.
	thread, err := callChat(t, c, ToolChannelRead, map[string]any{"channel": "general", "thread": "msg-1"})
	if err != nil {
		t.Fatalf("channel_read thread: %v", err)
	}
	replies, _ := thread["messages"].([]any)
	if len(replies) != 1 || replies[0].(map[string]any)["text"] != "a reply" {
		t.Errorf("thread replies = %v, want the one reply", thread["messages"])
	}
}

// TestChatPostCreatesChannelMessage pins the post: a ChatMessage in the
// channel's messages collection, keyed on the channel as both space and parent.
func TestChatPostCreatesChannelMessage(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolChatPost, map[string]any{"channel": "general", "body": "hi from the navi"})
	if err != nil {
		t.Fatalf("chat_post: %v", err)
	}
	if out["ok"] != true {
		t.Errorf("ok = %v, want true", out["ok"])
	}
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatal("post returned no message id")
	}
	tx := lastCreateTx(t, f)
	if tx["objectClass"] != classChatMessage {
		t.Errorf("objectClass = %v, want %s", tx["objectClass"], classChatMessage)
	}
	if tx["collection"] != collectionMessages {
		t.Errorf("collection = %v, want %s", tx["collection"], collectionMessages)
	}
	if tx["attachedTo"] != "chunter:space:General" || tx["objectSpace"] != "chunter:space:General" {
		t.Errorf("attachedTo/space = %v/%v, want the channel id", tx["attachedTo"], tx["objectSpace"])
	}
	if tx["attachedToClass"] != classChannel {
		t.Errorf("attachedToClass = %v, want %s", tx["attachedToClass"], classChannel)
	}
}

// TestChatReplyCreatesThreadMessage pins the reply: a ThreadMessage attached to
// the parent message in its replies collection, with the channel as object.
func TestChatReplyCreatesThreadMessage(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolChatReply, map[string]any{"message": "msg-1", "body": "a navi reply"})
	if err != nil {
		t.Fatalf("chat_reply: %v", err)
	}
	if out["ok"] != true {
		t.Errorf("ok = %v, want true", out["ok"])
	}
	tx := lastCreateTx(t, f)
	if tx["objectClass"] != classThreadMessage {
		t.Errorf("objectClass = %v, want %s", tx["objectClass"], classThreadMessage)
	}
	if tx["attachedTo"] != "msg-1" {
		t.Errorf("attachedTo = %v, want the parent message msg-1", tx["attachedTo"])
	}
	if tx["collection"] != collectionReplies {
		t.Errorf("collection = %v, want %s", tx["collection"], collectionReplies)
	}
	if tx["objectSpace"] != "chunter:space:General" {
		t.Errorf("objectSpace = %v, want the channel id", tx["objectSpace"])
	}
	if tx["attachedToClass"] != classChatMessage {
		t.Errorf("attachedToClass = %v, want %s (the parent is a message)", tx["attachedToClass"], classChatMessage)
	}
	attrs, _ := tx["attributes"].(map[string]any)
	if attrs["objectClass"] != classChannel || attrs["objectId"] != "chunter:space:General" {
		t.Errorf("reply attributes = %v, want the channel as objectId/objectClass", attrs)
	}
}

// TestChatReplyInDMWritesDirectMessageClass pins the DM reply: the reply's
// objectClass must be the DirectMessage class, not hardcoded Channel.
func TestChatReplyInDMWritesDirectMessageClass(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	// A DM message: its space is the DirectMessage id.
	f.chatMessages = append(f.chatMessages, map[string]any{
		"_id": "dm-msg-1", "_class": classChatMessage, "space": "dm-1",
		"attachedTo": "dm-1", "attachedToClass": classDirectMessage,
		"collection": collectionMessages, "createdBy": "social-alice", "modifiedBy": "social-alice",
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"hi"}]}]}`,
		"createdOn": int64(3000),
	})
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	if _, err := callChat(t, c, ToolChatReply, map[string]any{"message": "dm-msg-1", "body": "reply in dm"}); err != nil {
		t.Fatalf("chat_reply in DM: %v", err)
	}
	attrs, _ := lastCreateTx(t, f)["attributes"].(map[string]any)
	if attrs["objectClass"] != classDirectMessage {
		t.Errorf("DM reply objectClass = %v, want %s", attrs["objectClass"], classDirectMessage)
	}
}

// TestChatReplyRefusesAnIssueComment pins the scope guard (the blocker a review
// of this change caught): findMessage reads the ChatMessage class, which an
// issue comment ALSO is, so a reply naming an issue comment must be refused
// rather than writing a ThreadMessage into the comment's replies with the
// project space as its object.
func TestChatReplyRefusesAnIssueComment(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	f.comments = append(f.comments, map[string]any{
		"_id": "issue-cm-1", "_class": classChatMessage, "space": "space-1",
		"attachedTo": "6acd168268c57585aac3fa3f", "attachedToClass": classIssue,
		"collection": "comments", "createdBy": "social-9", "modifiedBy": "social-9",
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"a comment"}]}]}`,
		"createdOn": int64(3000),
	})
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	if _, err := callChat(t, c, ToolChatReply, map[string]any{"message": "issue-cm-1", "body": "nope"}); err == nil {
		t.Fatal("chat_reply to an issue comment succeeded, want a refusal")
	}
	// And no transaction was posted.
	f.mu.Lock()
	txs := len(f.txs)
	f.mu.Unlock()
	if txs != 0 {
		t.Errorf("refused reply still posted %d transactions", txs)
	}
}

// TestChatReactRefusesAnIssueComment pins the same scope guard on the reaction
// path: a reaction must not land on an issue comment.
func TestChatReactRefusesAnIssueComment(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	f.comments = append(f.comments, map[string]any{
		"_id": "issue-cm-2", "_class": classChatMessage, "space": "space-1",
		"attachedTo": "6acd168268c57585aac3fa3f", "attachedToClass": classIssue,
		"collection": "comments", "createdBy": "social-9", "modifiedBy": "social-9",
		"message":   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"a comment"}]}]}`,
		"createdOn": int64(3000),
	})
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	if _, err := callChat(t, c, ToolChatReact, map[string]any{"message": "issue-cm-2", "emoji": "eyes"}); err == nil {
		t.Fatal("chat_react on an issue comment succeeded, want a refusal")
	}
}

// TestChatReplyRejectsCrossChannel pins the integrity guard: a reply naming a
// channel the parent message is not in is refused rather than posted.
func TestChatReplyRejectsCrossChannel(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	f.channels = append(f.channels, map[string]any{
		"_id": "chunter:space:Random", "_class": classChannel, "name": "random", "topic": "Random Talks",
		"members": []any{"acct-uuid"},
	})
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	if _, err := callChat(t, c, ToolChatReply, map[string]any{
		"message": "msg-1", "body": "wrong channel", "channel": "random",
	}); err == nil {
		t.Fatal("chat_reply to a message in another channel succeeded, want a refusal")
	}
}

// TestChatReactAddsAndRemoves pins the reaction write end to end: add is a
// Reaction in the message's reactions collection, a repeat add is a no-op with
// no new transaction, a remove of the account's own reaction is a TxRemoveDoc,
// and a remove of one it never gave is a no-op rather than an error.
func TestChatReactAddsAndRemoves(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	f.reactions = nil // start clean so the add creates the first reaction
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolChatReact, map[string]any{"message": "msg-1", "emoji": "eyes"})
	if err != nil {
		t.Fatalf("chat_react add: %v", err)
	}
	if out["added"] != true {
		t.Errorf("added = %v, want true", out["added"])
	}
	reactionID, _ := out["id"].(string)
	tx := lastCreateTx(t, f)
	if tx["objectClass"] != classReaction {
		t.Errorf("objectClass = %v, want %s", tx["objectClass"], classReaction)
	}
	if tx["attachedTo"] != "msg-1" || tx["collection"] != collectionReactions {
		t.Errorf("attachedTo/collection = %v/%v, want msg-1 / %s", tx["attachedTo"], tx["collection"], collectionReactions)
	}
	if tx["attachedToClass"] != classActivityMessage {
		t.Errorf("attachedToClass = %v, want %s", tx["attachedToClass"], classActivityMessage)
	}

	// The add is recorded on the fake so the next read sees the account's own
	// reaction (a real Huly creates the document).
	f.mu.Lock()
	f.reactions = append(f.reactions, map[string]any{
		"_id": reactionID, "_class": classReaction, "attachedTo": "msg-1", "emoji": "eyes",
		"createBy": "6aa2a3038376b1c099c0403d", "createdBy": "social-1", "space": "chunter:space:General",
	})
	before := len(f.txs)
	f.mu.Unlock()

	// A repeat add is a no-op: no new transaction, added:false.
	again, err := callChat(t, c, ToolChatReact, map[string]any{"message": "msg-1", "emoji": "eyes"})
	if err != nil {
		t.Fatalf("chat_react repeat add: %v", err)
	}
	if again["added"] != false {
		t.Errorf("repeat add added = %v, want false", again["added"])
	}
	f.mu.Lock()
	if len(f.txs) != before {
		t.Errorf("repeat add posted %d transactions, want 0", len(f.txs)-before)
	}
	f.mu.Unlock()

	// Removing the account's own reaction is a TxRemoveDoc of that reaction.
	removed, err := callChat(t, c, ToolChatReact, map[string]any{"message": "msg-1", "emoji": "eyes", "remove": true})
	if err != nil {
		t.Fatalf("chat_react remove: %v", err)
	}
	if removed["removed"] != true {
		t.Errorf("removed = %v, want true", removed["removed"])
	}
	f.mu.Lock()
	var removeTx map[string]any
	for i := len(f.txs) - 1; i >= 0; i-- {
		if f.txs[i]["_class"] == classTxRemoveDoc {
			removeTx = f.txs[i]
			break
		}
	}
	f.mu.Unlock()
	if removeTx == nil {
		t.Fatal("remove posted no TxRemoveDoc")
	}
	if removeTx["objectId"] != reactionID || removeTx["objectClass"] != classReaction {
		t.Errorf("remove tx = %v, want objectId %s class %s", removeTx, reactionID, classReaction)
	}

	// Removing a reaction the account does not have is a no-op, not an error.
	none, err := callChat(t, c, ToolChatReact, map[string]any{"message": "msg-1", "emoji": "thumbsdown", "remove": true})
	if err != nil {
		t.Fatalf("chat_react remove absent: %v", err)
	}
	if none["removed"] != false {
		t.Errorf("removed = %v, want false for an absent reaction", none["removed"])
	}
}

// TestPresenceListAndGet pins the user-status read: the presence records, the
// account resolved to a person name, and an online filter that narrows.
func TestPresenceListAndGet(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolPresenceList, map[string]any{})
	if err != nil {
		t.Fatalf("presence_list: %v", err)
	}
	rows, _ := out["statuses"].([]any)
	if len(rows) != 2 {
		t.Fatalf("statuses = %d, want 2", len(rows))
	}
	var names []string
	for _, raw := range rows {
		row := raw.(map[string]any)
		if n, _ := row["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	if len(names) != 2 {
		t.Errorf("names = %v, want both accounts resolved to a person name", names)
	}

	// online=true keeps only the connected account.
	online, err := callChat(t, c, ToolPresenceList, map[string]any{"online": true})
	if err != nil {
		t.Fatalf("presence_list online: %v", err)
	}
	if on, _ := online["statuses"].([]any); len(on) != 1 {
		t.Errorf("online statuses = %d, want 1", len(on))
	}

	// get reads one account, and reports absence without erroring.
	one, err := callChat(t, c, ToolPresenceGet, map[string]any{"user": "acct-uuid"})
	if err != nil {
		t.Fatalf("presence_get: %v", err)
	}
	if one["online"] != true || one["found"] != true {
		t.Errorf("presence_get = %v, want online:true found:true", one)
	}
	missing, err := callChat(t, c, ToolPresenceGet, map[string]any{"user": "acct-nobody"})
	if err != nil {
		t.Fatalf("presence_get absent: %v", err)
	}
	if missing["found"] != false {
		t.Errorf("absent presence_get found = %v, want false", missing["found"])
	}
}

// TestOfficeListAndParticipants pins the virtual-office read: floors with their
// rooms, a personal office's owner resolved, and the active participants.
func TestOfficeListAndParticipants(t *testing.T) {
	f := newFakeHuly(t)
	seedChat(f)
	c, _ := connectFake(t, f, map[string]string{"HULY_TOKEN": "account-token"})

	out, err := callChat(t, c, ToolOfficeList, map[string]any{})
	if err != nil {
		t.Fatalf("office_list: %v", err)
	}
	floors, _ := out["floors"].([]any)
	if len(floors) != 1 || floors[0].(map[string]any)["name"] != "Main" {
		t.Errorf("floors = %v, want the Main floor", out["floors"])
	}
	// The seed has ONE Room (War Room) and ONE Office (room-2, owned by Alice)
	// that is NOT in the Room class result: the office must be appended to the
	// room list and carry its resolved owner, so a personal office is never
	// omitted and its owner is named.
	rooms, _ := out["rooms"].([]any)
	if len(rooms) != 2 {
		t.Fatalf("rooms = %d, want 2 (the room + the personal office): %v", len(rooms), out["rooms"])
	}
	var sawRoom, ownerName string
	for _, raw := range rooms {
		r := raw.(map[string]any)
		switch r["id"] {
		case "room-1":
			sawRoom, _ = r["name"].(string)
			if _, ok := r["position"]; !ok {
				t.Errorf("room-1 = %v, want a position", r)
			}
		case "room-2":
			ownerName, _ = r["ownerName"].(string)
		}
	}
	if sawRoom != "War Room" {
		t.Errorf("room-1 name = %q, want War Room", sawRoom)
	}
	if ownerName != "Alice" {
		t.Errorf("room-2 ownerName = %q, want Alice (the office appended to the room list)", ownerName)
	}

	// Participants: who is in the office, with their room named.
	parts, err := callChat(t, c, ToolOfficeParticipants, map[string]any{})
	if err != nil {
		t.Fatalf("office_participants: %v", err)
	}
	rows, _ := parts["participants"].([]any)
	if len(rows) != 1 {
		t.Fatalf("participants = %d, want 1", len(rows))
	}
	p := rows[0].(map[string]any)
	if p["name"] != "Alice" || p["roomName"] != "War Room" {
		t.Errorf("participant = %v, want Alice in War Room", p)
	}

	// A participant document that carries no `name` resolves its `person`
	// instead, so the row is never nameless.
	f.participants = append(f.participants, map[string]any{
		"_id": "part-2", "_class": classParticipantInfo, "person": "person-other",
		"room": "room-1", "x": 2, "y": 2, "account": "acct-other", "modifiedOn": int64(4000),
	})
	named, err := callChat(t, c, ToolOfficeParticipants, map[string]any{})
	if err != nil {
		t.Fatalf("office_participants nameless: %v", err)
	}
	var found bool
	for _, raw := range named["participants"].([]any) {
		if r := raw.(map[string]any); r["id"] == "part-2" {
			found = true
			if r["name"] != "Alice" {
				t.Errorf("nameless participant name = %v, want Alice resolved from person", r["name"])
			}
		}
	}
	if !found {
		t.Errorf("nameless participant missing from %v", named["participants"])
	}
}

// lastCreateTx returns the most recent TxCreateDoc the fake recorded.
func lastCreateTx(t *testing.T, f *fakeHuly) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.txs) - 1; i >= 0; i-- {
		if f.txs[i]["_class"] == classTxCreateDoc {
			return f.txs[i]
		}
	}
	t.Fatal("no create transaction was recorded")
	return nil
}
