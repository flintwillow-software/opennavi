package hub

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/flintwillow-software/opennavi/portal/tui"
)

// The settings tab's hub seam (NAVI-751; UX doc §5): the hub owns settings.yaml,
// the TUI renders and edits it without importing the hub. These are the two
// conversions between the hub's Settings document and the TUI's snapshot, plus
// the $EDITOR op the peers row asks for.

// SettingsToTUI projects the hub's settings into the TUI's snapshot for the
// settings tab. The peers path is the path the hub read the peer list from
// (PeersPath when empty).
func SettingsToTUI(s *Settings, peersPath string) tui.HubSettings {
	if s == nil {
		s = DefaultSettings()
	}
	if peersPath == "" {
		peersPath = PeersPath()
	}
	return tui.HubSettings{
		PeersPath:         peersPath,
		Favourites:        append([]string(nil), s.Favourites...),
		DefaultPeer:       s.DefaultPeer,
		DefaultCredential: formatCredentialRef(s.DefaultCredential),
		Theme:             s.Theme,
		Keymap:            s.Keymap,
		Refresh:           s.Refresh,
		Telemetry:         s.Telemetry,
	}
}

// SettingsFromTUI folds an edited snapshot back into the hub's Settings
// document. The other fields the TUI does not show (none today) start from the
// base — the document the snapshot was read from — so an edit is a change to
// one field, not a replacement of the file.
func SettingsFromTUI(v tui.HubSettings, base *Settings) *Settings {
	if base == nil {
		base = DefaultSettings()
	}
	s := *base
	s.Favourites = append([]string(nil), v.Favourites...)
	s.DefaultPeer = v.DefaultPeer
	s.DefaultCredential = parseCredentialRef(v.DefaultCredential)
	s.Theme = v.Theme
	s.Keymap = v.Keymap
	s.Refresh = v.Refresh
	s.Telemetry = v.Telemetry
	s.applyDefaults()
	return &s
}

// formatCredentialRef renders a credential REFERENCE for the settings row:
// empty when unset, `token_env:<VAR>` for a bearer, or the principal ref with
// optional `key=`/`id=` tokens for a signer. Never a key's contents (ADR 0008).
func formatCredentialRef(c *Credential) string {
	if c == nil {
		return ""
	}
	if c.TokenEnv != "" {
		return "token_env:" + c.TokenEnv
	}
	out := c.Principal
	if c.Key != "" {
		out += " key=" + c.Key
	}
	if c.KeyID != "" {
		out += " id=" + c.KeyID
	}
	return strings.TrimSpace(out)
}

// parseCredentialRef reads the settings row's text back into a credential
// reference: empty → absent, `token_env:NAME` → a bearer, anything else → the
// first token is the principal and `key=`/`id=` tokens are the signer's key
// path and key id. Validation happens in Settings.Validate on save.
func parseCredentialRef(s string) *Credential {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "token_env:") {
		return &Credential{TokenEnv: strings.TrimSpace(strings.TrimPrefix(s, "token_env:"))}
	}
	fields := strings.Fields(s)
	c := &Credential{Principal: fields[0]}
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "key":
			c.Key = v
		case "id", "key_id":
			c.KeyID = v
		}
	}
	return c
}

// OpenInEditor opens path in the operator's editor ($EDITOR, else $VISUAL,
// else vi). The hub never edits peers.yaml itself — the settings row hands the
// file to the operator's editor and waits for it to close (UX doc §5).
func OpenInEditor(path string) error {
	editor := strings.TrimSpace(os.Getenv("EDITOR"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("VISUAL"))
	}
	if editor == "" {
		editor = "vi"
	}
	parts := strings.Fields(editor)
	args := append(parts[1:], path)
	cmd := exec.Command(parts[0], args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor %q %s: %w", editor, path, err)
	}
	return nil
}
