package huly

import (
	"context"
	"os"
	"testing"
)

func TestLiveChatSmoke(t *testing.T) {
	if os.Getenv("HULY_LIVE_SMOKE") == "" {
		t.Skip("set HULY_LIVE_SMOKE=1 to run")
	}
	cl := smokeClient(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func(context.Context, map[string]any) (string, error)
		args map[string]any
	}{
		{"channel_list", cl.channelList, map[string]any{}},
		{"presence_list", cl.presenceList, map[string]any{}},
		{"office_list", cl.officeList, map[string]any{}},
		{"office_participants", cl.officeParticipants, map[string]any{}},
	} {
		out, err := tc.call(ctx, tc.args)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if len(out) > 600 {
			out = out[:600]
		}
		t.Logf("%s => %s", tc.name, out)
	}
	// channel_read on the general channel
	if out, err := cl.channelRead(ctx, map[string]any{"channel": "general", "limit": 5}); err != nil {
		t.Errorf("channel_read: %v", err)
	} else {
		if len(out) > 600 {
			out = out[:600]
		}
		t.Logf("channel_read => %s", out)
	}
}

// TestLiveChatWriteSmoke exercises the write paths against the real workspace
// and removes what it created.
func TestLiveChatWriteSmoke(t *testing.T) {
	if os.Getenv("HULY_LIVE_SMOKE") == "" {
		t.Skip("set HULY_LIVE_SMOKE=1 to run")
	}
	cl := smokeClient(t)
	ctx := context.Background()
	postOut, err := cl.chatPost(ctx, map[string]any{"channel": "general", "body": "navi live smoke — deleting this"})
	if err != nil {
		t.Fatalf("chat_post: %v", err)
	}
	m := smokeDecode(t, postOut)
	msgID, _ := m["id"].(string)
	t.Logf("post => %s", postOut)
	defer func() {
		s, _ := cl.session(ctx)
		_ = cl.tx(ctx, map[string]any{
			"_id": newID(), "_class": classTxRemoveDoc, "space": spaceTx,
			"objectId": msgID, "objectClass": classChatMessage, "objectSpace": "chunter:space:General",
			"modifiedOn": 1, "modifiedBy": s.socialID,
		})
	}()
	replyOut, err := cl.chatReply(ctx, map[string]any{"message": msgID, "body": "a navi reply"})
	if err != nil {
		t.Fatalf("chat_reply: %v", err)
	}
	rm := smokeDecode(t, replyOut)
	t.Logf("reply => %s", replyOut)
	if rid, _ := rm["id"].(string); rid != "" {
		defer func() {
			s, _ := cl.session(ctx)
			_ = cl.tx(ctx, map[string]any{
				"_id": newID(), "_class": classTxRemoveDoc, "space": spaceTx,
				"objectId": rid, "objectClass": classThreadMessage, "objectSpace": "chunter:space:General",
				"modifiedOn": 1, "modifiedBy": s.socialID,
			})
		}()
	}
	reactOut, err := cl.chatReact(ctx, map[string]any{"message": msgID, "emoji": "eyes"})
	if err != nil {
		t.Fatalf("chat_react add: %v", err)
	}
	t.Logf("react add => %s", reactOut)
	rm2, err := cl.chatReact(ctx, map[string]any{"message": msgID, "emoji": "eyes", "remove": true})
	if err != nil {
		t.Fatalf("chat_react remove: %v", err)
	}
	t.Logf("react remove => %s", rm2)
	readOut, err := cl.channelRead(ctx, map[string]any{"channel": "general", "limit": 5})
	if err != nil {
		t.Fatalf("channel_read: %v", err)
	}
	if len(readOut) > 800 {
		readOut = readOut[:800]
	}
	t.Logf("read => %s", readOut)
}
