package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// TokenSource yields the bearer token for a request. It is an interface rather
// than a plain string for the same reason Forgejo's is (ADR 0020 decision 8): a
// credential that must be minted (an OAuth2 token exchange) is expressible
// without changing the tools, and a test can inject one. A static source reads
// the reference on every call, so a rotated token is picked up without a
// restart.
//
// An implementation must never write the token it yields to a log, an error, or
// the transcript.
type TokenSource interface {
	// Token returns a usable access token. The context bounds any minting the
	// source has to do; a static source ignores it. The error must name what is
	// missing (a reference) and never a secret value.
	Token(ctx context.Context) (string, error)
}

// StaticToken is a TokenSource over a credential REFERENCE (ADR 0008): it reads
// the value from Env at each call, so a rotated token is picked up without a
// restart and the value is never stored (ADR 0014 decision 6). Ref names an
// ENVIRONMENT VARIABLE and nothing else: this connector has no file-backed
// credential.
type StaticToken struct {
	// Ref names where the token lives — an environment variable, never the
	// value (ADR 0008).
	Ref string
	// Env resolves Ref. Nil = os.Getenv.
	Env func(string) string
}

// Token implements TokenSource. The two failures are deliberately distinct: an
// undeclared reference is a composition bug and names the field to set, an
// unset variable is a deployment gap and names the variable. Both fail closed —
// no request is attempted without a token.
func (s StaticToken) Token(context.Context) (string, error) {
	ref := strings.TrimSpace(s.Ref)
	if ref == "" {
		return "", fmt.Errorf("discord: no credential declared; set Config.Credential to the reference (ADR 0008)")
	}
	env := s.Env
	if env == nil {
		env = os.Getenv
	}
	token := strings.TrimSpace(env(ref))
	if token == "" {
		return "", fmt.Errorf("discord: credential %q is unset; the connector is disabled (fail closed)", ref)
	}
	return token, nil
}

// client is the request-time Discord REST client. It holds the credential
// SOURCE, not a token: every call resolves the reference so a rotated or
// newly-set token is used without a restart, and so a missing credential is
// reported as itself rather than as a failed request.
type client struct {
	base    string
	channel string
	cred    TokenSource
	http    *http.Client
}

// token resolves the credential through the configured source.
func (c *client) token(ctx context.Context) (string, error) {
	return c.cred.Token(ctx)
}

// send posts a message to a channel: POST /channels/{channel}/messages with
// {"content": ...}.
func (c *client) send(ctx context.Context, args map[string]any) (string, error) {
	// The credential first, so a missing token is reported as itself rather
	// than masked by an argument error.
	token, err := c.token(ctx)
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
	payload := map[string]any{
		"content": content,
		// An empty parse list means nothing the model writes can ping a user,
		// a role, or @everyone: the declared audience is the channel, and the
		// model cannot widen it by pasting a mention into the text.
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	respBody, err := c.do(ctx, token, http.MethodPost, messagesPath(channel), "send", payload)
	if err != nil {
		return "", err
	}
	// Discord answers with the created message object. The model has no read
	// tool, so the id in the result is how it later replies to or reacts to
	// what it just posted.
	out := map[string]any{"channel": channel, "sent": true}
	if id := createdMessageID(respBody); id != "" {
		out["message_id"] = id
	}
	return result(out)
}

// reply posts a message that references an earlier one in the same channel:
// the same POST with message_reference.message_id set.
func (c *client) reply(ctx context.Context, args map[string]any) (string, error) {
	token, err := c.token(ctx)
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
		"allowed_mentions":  map[string]any{"parse": []string{}},
	}
	respBody, err := c.do(ctx, token, http.MethodPost, messagesPath(channel), "reply", payload)
	if err != nil {
		return "", err
	}
	out := map[string]any{"channel": channel, "replied_to": messageID, "sent": true}
	if id := createdMessageID(respBody); id != "" {
		out["message_id"] = id
	}
	return result(out)
}

// react adds a reaction: PUT
// /channels/{channel}/messages/{message}/reactions/{emoji}/@me. Discord
// answers 204 with no body, so any 2xx is success. The emoji is
// path-escaped: an emoji is a non-ASCII path segment, and a custom emoji is
// written name:id.
func (c *client) react(ctx context.Context, args map[string]any) (string, error) {
	token, err := c.token(ctx)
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

// createdMessageID reads the id of the message Discord created out of the
// response body of POST /channels/{channel}/messages. A body that is not the
// expected object, or that carries no id, yields "" rather than an error: the
// message WAS created, and failing the call over an unread id would invite the
// caller to post it again. Note this reads the full body, which do bounds.
func createdMessageID(body string) string {
	var msg struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		return ""
	}
	return strings.TrimSpace(msg.ID)
}

// messagesPath is the messages collection for a channel.
func messagesPath(channel string) string {
	return "/channels/" + url.PathEscape(channel) + "/messages"
}

// channelPath is the channel resource itself.
func channelPath(id string) string {
	return "/channels/" + url.PathEscape(id)
}

// resolveChannel reads what a channel id actually is: GET /channels/{id}. It is
// the REST-backed default behind GatewayConfig.ResolveChannel, needed because a
// gateway dispatch does not say whether a message arrived in a thread.
func (c *client) resolveChannel(ctx context.Context, id string) (ChannelInfo, error) {
	token, err := c.token(ctx)
	if err != nil {
		return ChannelInfo{}, err
	}
	body, err := c.do(ctx, token, "GET", channelPath(id), "resolve channel", nil)
	if err != nil {
		return ChannelInfo{}, err
	}
	var info ChannelInfo
	if err := json.Unmarshal([]byte(body), &info); err != nil {
		return ChannelInfo{}, fmt.Errorf("discord: resolve channel %s: %w", id, err)
	}
	return info, nil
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
