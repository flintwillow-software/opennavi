package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// client is the request-time Discord REST client. It holds the credential
// REFERENCE and the resolver, not a token: every call resolves the reference
// so a rotated or newly-set token is used without a restart, and so a missing
// credential is reported as itself rather than as a failed request.
type client struct {
	base    string
	channel string
	ref     string
	env     func(string) string
	http    *http.Client
}

// token resolves the credential reference. The two failures are deliberately
// distinct: an undeclared reference is a composition bug and names the field
// to set, an unset variable is a deployment gap and names the variable. Both
// fail closed — no request is attempted without a token.
func (c *client) token() (string, error) {
	if c.ref == "" {
		return "", fmt.Errorf("discord: no credential declared; set Config.Credential to the reference (ADR 0008)")
	}
	token := strings.TrimSpace(c.env(c.ref))
	if token == "" {
		return "", fmt.Errorf("discord: credential %q is unset; the connector is disabled (fail closed)", c.ref)
	}
	return token, nil
}

// send posts a message to a channel: POST /channels/{channel}/messages with
// {"content": ...}.
func (c *client) send(ctx context.Context, args map[string]any) (string, error) {
	// The credential first, so a missing token is reported as itself rather
	// than masked by an argument error.
	token, err := c.token()
	if err != nil {
		return "", err
	}
	channel, err := c.channelArg(args)
	if err != nil {
		return "", fmt.Errorf("discord: send: %w", err)
	}
	content, err := stringArg(args, "content")
	if err != nil {
		return "", fmt.Errorf("discord: send: %w", err)
	}
	payload := map[string]any{"content": content}
	if _, err := c.do(ctx, token, http.MethodPost, messagesPath(channel), "send", payload); err != nil {
		return "", err
	}
	return result(map[string]any{"channel": channel, "sent": true})
}

// reply posts a message that references an earlier one in the same channel:
// the same POST with message_reference.message_id set.
func (c *client) reply(ctx context.Context, args map[string]any) (string, error) {
	token, err := c.token()
	if err != nil {
		return "", err
	}
	channel, err := c.channelArg(args)
	if err != nil {
		return "", fmt.Errorf("discord: reply: %w", err)
	}
	content, err := stringArg(args, "content")
	if err != nil {
		return "", fmt.Errorf("discord: reply: %w", err)
	}
	messageID, err := stringArg(args, "message_id")
	if err != nil {
		return "", fmt.Errorf("discord: reply: %w", err)
	}
	payload := map[string]any{
		"content":           content,
		"message_reference": map[string]any{"message_id": messageID},
	}
	if _, err := c.do(ctx, token, http.MethodPost, messagesPath(channel), "reply", payload); err != nil {
		return "", err
	}
	return result(map[string]any{"channel": channel, "replied_to": messageID, "sent": true})
}

// react adds a reaction: PUT
// /channels/{channel}/messages/{message}/reactions/{emoji}/@me. Discord
// answers 204 with no body, so any 2xx is success. The emoji is
// path-escaped: an emoji is a non-ASCII path segment, and a custom emoji is
// written name:id.
func (c *client) react(ctx context.Context, args map[string]any) (string, error) {
	token, err := c.token()
	if err != nil {
		return "", err
	}
	channel, err := c.channelArg(args)
	if err != nil {
		return "", fmt.Errorf("discord: react: %w", err)
	}
	messageID, err := stringArg(args, "message_id")
	if err != nil {
		return "", fmt.Errorf("discord: react: %w", err)
	}
	emoji, err := stringArg(args, "emoji")
	if err != nil {
		return "", fmt.Errorf("discord: react: %w", err)
	}
	path := messagesPath(channel) + "/" + url.PathEscape(messageID) + "/reactions/" + url.PathEscape(emoji) + "/@me"
	if _, err := c.do(ctx, token, http.MethodPut, path, "react", nil); err != nil {
		return "", err
	}
	return result(map[string]any{"channel": channel, "message_id": messageID, "reacted": emoji})
}

// do performs one request and returns the raw body on success (empty for a
// 2xx with no body). It sets the Authorization header per request rather than
// on a shared client so a token never outlives the call.
func (c *client) do(ctx context.Context, token, method, path, op string, payload any) (string, error) {
	var body io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("discord: %s: %w", op, err)
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return "", fmt.Errorf("discord: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "opennavi")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Deliberately not wrapping the request: a transport error must not
		// be able to echo the Authorization header back into a transcript.
		return "", fmt.Errorf("discord: %s: %w", op, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("discord: %s: http %d: %s", op, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return string(respBody), nil
}

// messagesPath is the messages collection for a channel.
func messagesPath(channel string) string {
	return "/channels/" + url.PathEscape(channel) + "/messages"
}

// channelArg returns the call's channel. Only an ABSENT "channel" argument
// falls back to the configured default: a present-but-unusable one (not a
// string, or empty) is an error rather than a silent fallback, so a caller
// that meant to name a channel never has its message posted to the default
// instead. A call with no channel at all is likewise an error, because
// guessing would post a message somewhere nobody meant to write.
func (c *client) channelArg(args map[string]any) (string, error) {
	v, ok := args["channel"]
	if !ok {
		if c.channel != "" {
			return c.channel, nil
		}
		return "", fmt.Errorf("channel is required (no default channel is configured)")
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("channel must be a string")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("channel must not be empty")
	}
	return s, nil
}

// stringArg reads a non-empty string argument.
func stringArg(args map[string]any, name string) (string, error) {
	v, ok := args[name]
	if !ok {
		return "", fmt.Errorf("%s is required", name)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	return s, nil
}

// result renders a tool's structured success value as the JSON string its
// descriptor promises (OutputFormat "json").
func result(m map[string]any) (string, error) {
	out, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("discord: %w", err)
	}
	return string(out), nil
}
