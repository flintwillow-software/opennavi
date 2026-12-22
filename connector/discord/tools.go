package discord

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// sendDef describes discord_send.
func sendDef() tool.Def {
	schema, err := tool.ParseSchema(json.RawMessage(`{
  "type": "object",
  "properties": {
    "content": {
      "type": "string",
      "minLength": 1,
      "description": "The message text to post."
    },
    "channel": {
      "type": "string",
      "minLength": 1,
      "description": "Target channel id. Omit to use the connector's default channel."
    }
  },
  "required": ["content"],
  "additionalProperties": false
}`))
	if err != nil {
		panic(fmt.Sprintf("discord: send schema: %v", err))
	}
	return tool.Def{
		Name:          ToolSend,
		Description:   "Post a message to a Discord channel. The message appears as the bot, in the channel named by `channel` or the connector's configured default.",
		InputSchema:   schema,
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"discord", "egress"},
		Version:       "1.0.0",
		PromptSnippet: "discord_send — post a message to a Discord channel as the bot",
		PromptGuidelines: []string{
			"Use discord_send to start a new message in a channel; use discord_reply to answer a specific earlier message so the reference is visible in Discord.",
			"A send is not idempotent: a call that reports a transport error may still have been delivered. Do not repeat it blindly — check the channel before sending again.",
			"Messages are public to the channel's members. Do not post credentials, tokens, or private customer data.",
		},
	}
}

// replyDef describes discord_reply.
func replyDef() tool.Def {
	schema, err := tool.ParseSchema(json.RawMessage(`{
  "type": "object",
  "properties": {
    "content": {
      "type": "string",
      "minLength": 1,
      "description": "The reply text to post."
    },
    "message_id": {
      "type": "string",
      "minLength": 1,
      "description": "The id of the message being replied to, in the same channel."
    },
    "channel": {
      "type": "string",
      "minLength": 1,
      "description": "Channel id holding the referenced message. Omit to use the connector's default channel."
    }
  },
  "required": ["content", "message_id"],
  "additionalProperties": false
}`))
	if err != nil {
		panic(fmt.Sprintf("discord: reply schema: %v", err))
	}
	return tool.Def{
		Name:          ToolReply,
		Description:   "Reply to an existing Discord message as the bot, referencing it so the reply is threaded under the original.",
		InputSchema:   schema,
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"discord", "egress"},
		Version:       "1.0.0",
		PromptSnippet: "discord_reply — reply to a specific Discord message, referencing it",
		PromptGuidelines: []string{
			"Use discord_reply when answering a particular message, so the reader can see what is being answered; use discord_send for a new message.",
			"message_id and the referenced message must live in the same channel, and the id must come from an actual message — do not invent one.",
			"Like a send, a reply that reports a transport error may still have been delivered. Do not repeat it blindly.",
		},
	}
}

// reactDef describes discord_react.
func reactDef() tool.Def {
	schema, err := tool.ParseSchema(json.RawMessage(`{
  "type": "object",
  "properties": {
    "message_id": {
      "type": "string",
      "minLength": 1,
      "description": "The id of the message to react to."
    },
    "emoji": {
      "type": "string",
      "minLength": 1,
      "description": "A unicode emoji (e.g. 👍) or a custom emoji as name:id."
    },
    "channel": {
      "type": "string",
      "minLength": 1,
      "description": "Channel id holding the message. Omit to use the connector's default channel."
    }
  },
  "required": ["message_id", "emoji"],
  "additionalProperties": false
}`))
	if err != nil {
		panic(fmt.Sprintf("discord: react schema: %v", err))
	}
	return tool.Def{
		Name:          ToolReact,
		Description:   "Add an emoji reaction to an existing Discord message as the bot. Discord answers a successful reaction with no body.",
		InputSchema:   schema,
		OutputFormat:  "json",
		Access:        tool.AccessExecute,
		Timeout:       20 * time.Second,
		Recovery:      "capture_response",
		Mode:          tool.ToolModeSequential,
		Tags:          []string{"discord", "egress"},
		Version:       "1.0.0",
		PromptSnippet: "discord_react — add an emoji reaction to a Discord message",
		PromptGuidelines: []string{
			"A reaction is the lightest acknowledgement Discord offers: prefer it over a reply when only an acknowledgement is meant.",
			"An emoji is either a unicode character or a custom emoji written name:id; a malformed one is rejected by Discord rather than silently dropped.",
		},
	}
}
