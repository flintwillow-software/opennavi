package discord

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/tool"
)

// ── the credential seam ────────────────────────────────────────────────

// TestDiscordTokenSourceKeepsBothFailClosedMessages pins the two messages the
// credential seam must keep, now that they live in StaticToken rather than in
// the client: an undeclared reference names the field to set, an unset variable
// names the variable, and neither ever yields a token.
func TestDiscordTokenSourceKeepsBothFailClosedMessages(t *testing.T) {
	ctx := context.Background()
	if _, err := (StaticToken{Ref: "  "}).Token(ctx); err == nil ||
		!strings.Contains(err.Error(), "set Config.Credential to the reference") {
		t.Fatalf("undeclared reference = %v, want the composition-bug message", err)
	}
	src := StaticToken{Ref: "DISCORD_TEST_TOKEN", Env: func(string) string { return "   " }}
	if _, err := src.Token(ctx); err == nil ||
		!strings.Contains(err.Error(), `"DISCORD_TEST_TOKEN" is unset`) {
		t.Fatalf("unset variable = %v, want the deployment-gap message naming the variable", err)
	}
	got, err := (StaticToken{Ref: " DISCORD_TEST_TOKEN ", Env: func(string) string { return " tok " }}).Token(ctx)
	if err != nil || got != "tok" {
		t.Fatalf("Token() = (%q, %v), want the trimmed value", got, err)
	}
	// The client resolves through the configured source, so an injected one is
	// what every call uses (the seam a test or a minted credential needs).
	c := newClient(Config{Token: StaticToken{Ref: "X", Env: func(string) string { return "injected" }}})
	if tok, err := c.token(ctx); err != nil || tok != "injected" {
		t.Fatalf("client.token() = (%q, %v), want the injected source's token", tok, err)
	}
}

// ── channelArg ──────────────────────────────────────────────────────────

// TestDiscordChannelArgExplicitBadValueIsAnError pins the fail-closed channel
// rule (B1): only an ABSENT "channel" argument falls back to the configured
// default. A present-but-unusable one is an error, so a caller that meant to
// name a channel never has its message posted to the default instead.
func TestDiscordChannelArgExplicitBadValueIsAnError(t *testing.T) {
	t.Run("absent falls back to the default", func(t *testing.T) {
		got, err := newClient(Config{Channel: "c-default"}).channelArg(map[string]any{})
		if err != nil {
			t.Fatalf("channelArg: %v, want the default channel", err)
		}
		if got != "c-default" {
			t.Fatalf("channel = %q, want %q", got, "c-default")
		}
	})

	t.Run("absent with no default is an error", func(t *testing.T) {
		_, err := newClient(Config{}).channelArg(map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "channel is required") {
			t.Fatalf("channelArg error = %v, want the \"channel is required\" error", err)
		}
	})

	t.Run("present but empty is an error even with a default", func(t *testing.T) {
		c := newClient(Config{Channel: "c-default"})
		for _, arg := range []any{"", "   "} {
			_, err := c.channelArg(map[string]any{"channel": arg})
			if err == nil {
				t.Fatalf("channelArg(%q) = nil error, want an error rather than a fallback to the default", arg)
			}
			if !strings.Contains(err.Error(), "channel must not be empty") {
				t.Fatalf("channelArg(%q) error = %v, want \"channel must not be empty\"", arg, err)
			}
		}
	})

	t.Run("present but not a string is an error", func(t *testing.T) {
		c := newClient(Config{Channel: "c-default"})
		for _, arg := range []any{42, nil} {
			_, err := c.channelArg(map[string]any{"channel": arg})
			if err == nil {
				t.Fatalf("channelArg(%v) = nil error, want an error rather than a fallback to the default", arg)
			}
			if !strings.Contains(err.Error(), "channel must be a string") {
				t.Fatalf("channelArg(%v) error = %v, want \"channel must be a string\"", arg, err)
			}
		}
	})

	t.Run("present and usable is trimmed and returned", func(t *testing.T) {
		got, err := newClient(Config{Channel: "c-default"}).channelArg(map[string]any{"channel": "  c-explicit  "})
		if err != nil {
			t.Fatalf("channelArg: %v", err)
		}
		if got != "c-explicit" {
			t.Fatalf("channel = %q, want %q", got, "c-explicit")
		}
	})
}

// ── tool schemas ────────────────────────────────────────────────────────

// TestDiscordToolSchemasCloseTheirObjects pins B2 by decoding the schema the
// tool definition actually carries (InputSchema.Raw()), not the Go literal the
// definition was built from: every egress tool's top-level object must set
// "additionalProperties": false, so a typo'd key (say "channle") is rejected
// rather than silently ignored and the message posted to the default channel.
//
// The string properties listed here must carry "minLength": 1 — including
// react's "emoji", which gained one in this rework; asserting it here is what
// pins the fix.
func TestDiscordToolSchemasCloseTheirObjects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		def   func() tool.Def
		props []string
	}{
		{"send", sendDef, []string{"content", "channel"}},
		{"reply", replyDef, []string{"content", "message_id", "channel"}},
		{"react", reactDef, []string{"emoji", "message_id", "channel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := tc.def()
			var doc map[string]any
			if err := json.Unmarshal(def.InputSchema.Raw(), &doc); err != nil {
				t.Fatalf("InputSchema.Raw: %v", err)
			}
			if got := doc["type"]; got != "object" {
				t.Fatalf("schema type = %v, want \"object\"", got)
			}
			got, ok := doc["additionalProperties"]
			if !ok {
				t.Fatal("schema has no additionalProperties; want false so an unknown key is rejected")
			}
			if got != false {
				t.Fatalf("additionalProperties = %v, want false", got)
			}
			props, ok := doc["properties"].(map[string]any)
			if !ok {
				t.Fatalf("schema properties = %T, want an object", doc["properties"])
			}
			for _, name := range tc.props {
				p, ok := props[name].(map[string]any)
				if !ok {
					t.Fatalf("property %q missing from the schema", name)
				}
				if ml, ok := p["minLength"]; !ok || ml != float64(1) {
					t.Errorf("property %q minLength = %v (present %t), want 1", name, ml, ok)
				}
			}
		})
	}
}
