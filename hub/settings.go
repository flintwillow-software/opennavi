package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Theme, keymap and telemetry values the settings tab edits (UX doc §5).
const (
	ThemeAuto  = "auto"
	ThemeDark  = "dark"
	ThemeLight = "light"

	KeymapDefault = "default"
	KeymapVimlike = "vim-like"

	TelemetryOff = "off"
	TelemetryOn  = "on"

	// DefaultRefresh is the hub's default refresh interval when the settings
	// file does not name one.
	DefaultRefresh = 2 * time.Second
)

// Settings is the hub's own state — the hub WRITES this file (settings.yaml in
// the config dir). It is about the hub, not any navi: a navi's provider, model,
// queue concurrency and webhook path are the navi's (its page's config region
// shows them read-only).
type Settings struct {
	// Favourites is the local pin list home renders — the same pins the navis
	// table toggles with `f`. A pin survives a restart and a navi being
	// offline.
	Favourites []string `yaml:"favourites,omitempty"`
	// DefaultPeer is the peer an `opennavi portal <name>` command uses when no
	// --url and no --peer is given.
	DefaultPeer string `yaml:"default_peer,omitempty"`
	// DefaultCredential is the credential used for a navi with no per-peer
	// credential (a relay-discovered navi, the hub's own principal). A
	// REFERENCE, never a key (ADR 0008).
	DefaultCredential *Credential `yaml:"default_credential,omitempty"`
	// Theme is auto, dark or light.
	Theme string `yaml:"theme,omitempty"`
	// Keymap is default or vim-like.
	Keymap string `yaml:"keymap,omitempty"`
	// Refresh is how often the hub refreshes its peers.
	Refresh time.Duration `yaml:"refresh,omitempty"`
	// Telemetry is off or on.
	Telemetry string `yaml:"telemetry,omitempty"`
}

// DefaultSettings returns the settings a hub starts from when the file is
// absent (or names no value): no favourites, no default peer, auto theme, the
// default keymap, a 2s refresh, telemetry off.
func DefaultSettings() *Settings {
	return &Settings{
		Theme:     ThemeAuto,
		Keymap:    KeymapDefault,
		Refresh:   DefaultRefresh,
		Telemetry: TelemetryOff,
	}
}

// LoadSettings reads settings at path and fills unset fields with defaults. A
// missing file yields the defaults (not an error); a malformed or invalid file
// is a clear error.
func LoadSettings(path string) (*Settings, error) {
	s := DefaultSettings()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("hub: read settings %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("hub: parse settings %s: %w", path, err)
	}
	s.applyDefaults()
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("hub: settings %s: %w", path, err)
	}
	return s, nil
}

// applyDefaults fills the enum and refresh defaults for values an unmarshalled
// file left empty.
func (s *Settings) applyDefaults() {
	if strings.TrimSpace(s.Theme) == "" {
		s.Theme = ThemeAuto
	}
	if strings.TrimSpace(s.Keymap) == "" {
		s.Keymap = KeymapDefault
	}
	if s.Refresh == 0 {
		s.Refresh = DefaultRefresh
	}
	if strings.TrimSpace(s.Telemetry) == "" {
		s.Telemetry = TelemetryOff
	}
}

// Validate checks the settings: the enum values, a non-negative refresh, and
// the default credential shape (a reference, never a key).
func (s *Settings) Validate() error {
	switch s.Theme {
	case ThemeAuto, ThemeDark, ThemeLight:
	default:
		return fmt.Errorf("theme %q is not %q, %q or %q", s.Theme, ThemeAuto, ThemeDark, ThemeLight)
	}
	switch s.Keymap {
	case KeymapDefault, KeymapVimlike:
	default:
		return fmt.Errorf("keymap %q is not %q or %q", s.Keymap, KeymapDefault, KeymapVimlike)
	}
	switch s.Telemetry {
	case TelemetryOff, TelemetryOn:
	default:
		return fmt.Errorf("telemetry %q is not %q or %q", s.Telemetry, TelemetryOff, TelemetryOn)
	}
	if s.Refresh < 0 {
		return fmt.Errorf("refresh must not be negative (got %s)", s.Refresh)
	}
	if s.DefaultCredential != nil {
		if err := s.DefaultCredential.validate(); err != nil {
			return fmt.Errorf("default_credential: %w", err)
		}
	}
	return nil
}

// IsFavourite reports whether name is pinned.
func (s *Settings) IsFavourite(name string) bool {
	for _, f := range s.Favourites {
		if f == name {
			return true
		}
	}
	return false
}

// ToggleFavourite pins or unpins name and reports the new state. The pin list
// keeps its first-pin order.
func (s *Settings) ToggleFavourite(name string) bool {
	for i, f := range s.Favourites {
		if f == name {
			s.Favourites = append(s.Favourites[:i], s.Favourites[i+1:]...)
			return false
		}
	}
	s.Favourites = append(s.Favourites, name)
	return true
}

// SaveSettings validates and writes settings to path, creating its directory
// if needed. It is the hub writing its OWN file — peers.yaml is never written
// by the hub.
func SaveSettings(path string, s *Settings) error {
	if s == nil {
		return fmt.Errorf("hub: settings is nil")
	}
	cp := *s
	cp.applyDefaults()
	if err := cp.Validate(); err != nil {
		return fmt.Errorf("hub: settings: %w", err)
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("hub: create settings dir %s: %w", dir, err)
		}
	}
	data, err := yaml.Marshal(&cp)
	if err != nil {
		return fmt.Errorf("hub: marshal settings: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("hub: write settings %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("hub: replace settings %s: %w", path, err)
	}
	return nil
}
