package hub

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// clearHubEnv removes the hub's environment overrides so a test sees the OS
// convention cleanly.
func clearHubEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		EnvConfigDir, EnvStateDir, EnvPeers, EnvSettings, EnvTrust,
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "HOME",
	} {
		t.Setenv(k, "")
	}
}

func TestConfigAndStateDirsFollowOSConvention(t *testing.T) {
	clearHubEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "xdg-state"))

	cfg := ConfigDir()
	state := StateDir()
	switch runtime.GOOS {
	case "darwin":
		wantCfg := filepath.Join(home, "Library", "Application Support", "navi")
		if cfg != wantCfg {
			t.Fatalf("ConfigDir = %q, want %q", cfg, wantCfg)
		}
		if state != wantCfg {
			t.Fatalf("StateDir = %q, want %q", state, wantCfg)
		}
	case "windows":
		// AppData/LocalAppData are read from the OS env; skip the platform
		// path assertion here and pin the override below instead.
	default:
		if want := filepath.Join(home, "xdg-config", "navi"); cfg != want {
			t.Fatalf("ConfigDir = %q, want %q", cfg, want)
		}
		if want := filepath.Join(home, "xdg-state", "navi"); state != want {
			t.Fatalf("StateDir = %q, want %q", state, want)
		}
	}
}

func TestDirOverridesWin(t *testing.T) {
	clearHubEnv(t)
	t.Setenv(EnvConfigDir, "/tmp/navi-cfg")
	t.Setenv(EnvStateDir, "/tmp/navi-state")
	if got := ConfigDir(); got != "/tmp/navi-cfg" {
		t.Fatalf("ConfigDir = %q, want the override", got)
	}
	if got := StateDir(); got != "/tmp/navi-state" {
		t.Fatalf("StateDir = %q, want the override", got)
	}
	t.Setenv(EnvPeers, "/tmp/peers.yaml")
	t.Setenv(EnvSettings, "/tmp/settings.yaml")
	t.Setenv(EnvTrust, "/tmp/trust.yaml")
	if got := PeersPath(); got != "/tmp/peers.yaml" {
		t.Fatalf("PeersPath = %q", got)
	}
	if got := SettingsPath(); got != "/tmp/settings.yaml" {
		t.Fatalf("SettingsPath = %q", got)
	}
	if got := TrustPath(); got != "/tmp/trust.yaml" {
		t.Fatalf("TrustPath = %q", got)
	}
}

func TestPeersDefaultsAndNormalisation(t *testing.T) {
	clearHubEnv(t)
	path := filepath.Join(t.TempDir(), "peers.yaml")
	doc := `peers:
  - name: bastilli
    url: 10.0.0.51:8090
  - name: home-relay
    kind: relay
    url: https://relay.flintwillow.software/
    scopes: ["*"]
    credential:
      principal: user:operator
      key: ~/.config/navi/keys/operator.pem
      key_id: laptop-1
`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := LoadPeers(path)
	if err != nil {
		t.Fatalf("LoadPeers: %v", err)
	}
	if len(f.Peers) != 2 {
		t.Fatalf("peers = %d, want 2", len(f.Peers))
	}
	navi := f.Peers[0]
	if navi.Kind != KindNavi {
		t.Fatalf("kind defaulted to %q, want %q", navi.Kind, KindNavi)
	}
	if navi.URL != "http://10.0.0.51:8090" {
		t.Fatalf("bare host:port url = %q, want the http:// normalised form", navi.URL)
	}
	relay := f.Peers[1]
	if !relay.IsRelay() {
		t.Fatal("home-relay should be a relay")
	}
	if relay.URL != "https://relay.flintwillow.software" {
		t.Fatalf("relay url = %q, want the trailing slash trimmed", relay.URL)
	}
	if len(relay.Scopes) != 1 || relay.Scopes[0] != Wildcard {
		t.Fatalf("relay scopes = %v, want [*] (the everything-wildcard query)", relay.Scopes)
	}
}

func TestPeersValidationRefusesBadEntries(t *testing.T) {
	cases := map[string]string{
		"missing name": `peers:
  - url: http://x:1
`,
		"duplicate name": `peers:
  - name: a
    url: http://x:1
  - name: a
    url: http://x:2
`,
		"missing url": `peers:
  - name: a
`,
		"bad kind": `peers:
  - name: a
    url: http://x:1
    kind: gateway
`,
		"partial credential": `peers:
  - name: a
    url: http://x:1
    credential:
      principal: user:operator
`,
		"both credential shapes": `peers:
  - name: a
    url: http://x:1
    credential:
      principal: user:operator
      key: k.pem
      key_id: laptop-1
      token_env: NAVI_TOKEN
`,
		"wildcard scope segment": `peers:
  - name: a
    url: http://x:1
    scopes: ["team/*"]
`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "peers.yaml")
			if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadPeers(path); err == nil {
				t.Fatalf("LoadPeers accepted %s, want a validation error", name)
			}
		})
	}
}

func TestPeersMissingFileIsEmptyNotAnError(t *testing.T) {
	clearHubEnv(t)
	f, err := LoadPeers(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("LoadPeers on a missing file: %v", err)
	}
	if len(f.Peers) != 0 {
		t.Fatalf("peers = %d, want an empty list", len(f.Peers))
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	clearHubEnv(t)
	path := filepath.Join(t.TempDir(), "settings.yaml")

	s, err := LoadSettings(path)
	if err != nil {
		t.Fatalf("LoadSettings (missing): %v", err)
	}
	if s.Theme != ThemeAuto || s.Keymap != KeymapDefault || s.Refresh != DefaultRefresh || s.Telemetry != TelemetryOff {
		t.Fatalf("defaults = %+v", s)
	}

	if !s.ToggleFavourite("bastilli") {
		t.Fatal("ToggleFavourite(bastilli) = false, want true")
	}
	s.ToggleFavourite("tutore")
	if !s.IsFavourite("bastilli") || !s.IsFavourite("tutore") {
		t.Fatalf("favourites = %v", s.Favourites)
	}
	if s.ToggleFavourite("bastilli") {
		t.Fatal("second ToggleFavourite(bastilli) = true, want false (unpinned)")
	}
	s.DefaultPeer = "tutore"
	s.Theme = ThemeDark
	s.Refresh = 5 * time.Second
	s.DefaultCredential = &Credential{Principal: "user:operator", Key: "~/.config/navi/keys/operator.pem", KeyID: "laptop-1"}
	if err := SaveSettings(path, s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	got, err := LoadSettings(path)
	if err != nil {
		t.Fatalf("LoadSettings (round trip): %v", err)
	}
	if got.DefaultPeer != "tutore" || got.Theme != ThemeDark || got.Refresh != 5*time.Second {
		t.Fatalf("round-tripped settings = %+v", got)
	}
	if got.IsFavourite("bastilli") || !got.IsFavourite("tutore") {
		t.Fatalf("round-tripped favourites = %v", got.Favourites)
	}
	if got.DefaultCredential == nil || got.DefaultCredential.KeyID != "laptop-1" {
		t.Fatalf("round-tripped default credential = %+v", got.DefaultCredential)
	}

	// The file is a snake_case document a reader recognises.
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"favourites:", "default_peer:", "default_credential:", "key_id:", "refresh: 5s"} {
		if !strings.Contains(string(blob), want) {
			t.Errorf("settings.yaml lacks %q:\n%s", want, blob)
		}
	}
}

func TestSettingsValidationRefusesBadEnums(t *testing.T) {
	bad := []*Settings{
		{Theme: "neon"},
		{Keymap: "emacs"},
		{Telemetry: "always"},
		{Refresh: -1 * time.Second},
		{DefaultCredential: &Credential{Principal: "user:operator"}},
	}
	for _, s := range bad {
		s.applyDefaults()
		if err := s.Validate(); err == nil {
			t.Errorf("Validate accepted %+v", s)
		}
	}
}

func TestTrustAbsentIsNoSource(t *testing.T) {
	clearHubEnv(t)
	src, err := LoadTrustSource(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("LoadTrustSource on a missing file: %v", err)
	}
	if src != nil {
		t.Fatal("an absent trust store must yield no trust source (no discovery results)")
	}
}

func TestTrustPresentLoadsTheNaviDocument(t *testing.T) {
	clearHubEnv(t)
	path := filepath.Join(t.TempDir(), "trust.yaml")
	doc := `principals:
  - ref: navi:keeper
    keys:
      - id: k1
        type: ed25519
        public_key: "MCowBQYDK2VwAyEA0123456789012345678901234567890123456789"
`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	src, err := LoadTrustSource(path)
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	if src == nil {
		t.Fatal("a present trust store must yield a trust source")
	}
}
