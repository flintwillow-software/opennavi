package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSettingsToTUIProjectsEveryRow: the settings tab's snapshot carries the
// hub's own settings — favourites, default peer, default credential reference,
// theme, keymap, refresh, telemetry — and the peers path.
func TestSettingsToTUIProjectsEveryRow(t *testing.T) {
	s := DefaultSettings()
	s.Favourites = []string{"bastilli", "tutore"}
	s.DefaultPeer = "bastilli"
	s.DefaultCredential = &Credential{Principal: "user:operator"}
	s.Theme = ThemeDark
	s.Keymap = KeymapVimlike
	s.Refresh = 5 * time.Second
	s.Telemetry = TelemetryOn

	v := SettingsToTUI(s, "/etc/navi/peers.yaml")
	if v.PeersPath != "/etc/navi/peers.yaml" {
		t.Errorf("PeersPath = %q", v.PeersPath)
	}
	if len(v.Favourites) != 2 || v.Favourites[0] != "bastilli" {
		t.Errorf("Favourites = %v", v.Favourites)
	}
	if v.DefaultPeer != "bastilli" || v.DefaultCredential != "user:operator" {
		t.Errorf("default peer/credential = %q / %q", v.DefaultPeer, v.DefaultCredential)
	}
	if v.Theme != ThemeDark || v.Keymap != KeymapVimlike || v.Refresh != 5*time.Second || v.Telemetry != TelemetryOn {
		t.Errorf("view = %+v", v)
	}
	// An absent credential reads empty (rendered as — by the TUI).
	s.DefaultCredential = nil
	if v := SettingsToTUI(s, ""); v.DefaultCredential != "" {
		t.Errorf("nil credential rendered as %q, want empty", v.DefaultCredential)
	}
}

// TestSettingsFromTUIRoundTrips: an edit through the snapshot comes back as a
// valid settings document with the edited fields and the untouched ones kept.
func TestSettingsFromTUIRoundTrips(t *testing.T) {
	base := DefaultSettings()
	base.DefaultPeer = "old"
	v := SettingsToTUI(base, "")
	v.DefaultPeer = "bastilli"
	v.Favourites = []string{"bastilli"}
	v.Theme = ThemeLight
	v.Keymap = KeymapVimlike
	v.Refresh = 3 * time.Second
	v.Telemetry = TelemetryOn
	v.DefaultCredential = "token_env:NAVI_TOKEN"

	s := SettingsFromTUI(v, base)
	if err := s.Validate(); err != nil {
		t.Fatalf("edited settings invalid: %v", err)
	}
	if s.DefaultPeer != "bastilli" || len(s.Favourites) != 1 || s.Theme != ThemeLight ||
		s.Keymap != KeymapVimlike || s.Refresh != 3*time.Second || s.Telemetry != TelemetryOn {
		t.Errorf("settings = %+v", s)
	}
	if s.DefaultCredential == nil || s.DefaultCredential.TokenEnv != "NAVI_TOKEN" {
		t.Errorf("default credential = %+v, want token_env NAVI_TOKEN", s.DefaultCredential)
	}
}

// TestSettingsCredentialRefForms: the credential reference round-trips through
// its text form — a principal, a principal with key/id, a token_env, and
// empty — and never carries key material.
func TestSettingsCredentialRefForms(t *testing.T) {
	cases := []struct {
		in   string
		want Credential
	}{
		{"user:operator", Credential{Principal: "user:operator"}},
		{"user:operator key=/k.pem id=laptop-1", Credential{Principal: "user:operator", Key: "/k.pem", KeyID: "laptop-1"}},
		{"token_env:NAVI_TOKEN", Credential{TokenEnv: "NAVI_TOKEN"}},
	}
	for _, c := range cases {
		got := parseCredentialRef(c.in)
		if got == nil {
			t.Fatalf("parseCredentialRef(%q) = nil", c.in)
		}
		if *got != c.want {
			t.Errorf("parseCredentialRef(%q) = %+v, want %+v", c.in, *got, c.want)
		}
		if back := formatCredentialRef(got); back != strings.TrimSpace(c.in) {
			t.Errorf("round trip %q -> %q", c.in, back)
		}
	}
	if parseCredentialRef("") != nil {
		t.Error("empty credential text should parse to absent")
	}
}

// TestOpenInEditorRunsEditor: OpenInEditor hands the path to $EDITOR. A tiny
// script stands in for the operator's editor and records the path it got.
func TestOpenInEditorRunsEditor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.yaml")
	if err := os.WriteFile(path, []byte("peers: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "opened")
	script := filepath.Join(dir, "editor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$1\" > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	if err := OpenInEditor(path); err != nil {
		t.Fatalf("OpenInEditor: %v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("editor did not run: %v", err)
	}
	if strings.TrimSpace(string(got)) != path {
		t.Errorf("editor got %q, want %q", strings.TrimSpace(string(got)), path)
	}
}

// TestSettingsFromTUIWithDefaultSettings: a snapshot from a fresh defaults
// document (nothing edited) validates and keeps the defaults.
func TestSettingsFromTUIWithDefaultSettings(t *testing.T) {
	v := SettingsToTUI(DefaultSettings(), "")
	s := SettingsFromTUI(v, nil)
	if s.Theme != ThemeAuto || s.Keymap != KeymapDefault || s.Telemetry != TelemetryOff {
		t.Errorf("defaults lost: %+v", s)
	}
	if err := s.Validate(); err != nil {
		t.Errorf("validate: %v", err)
	}
}
