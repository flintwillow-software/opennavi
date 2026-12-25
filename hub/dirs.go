// Package hub is the operator hub's own configuration (ADR 0058 decision 5;
// docs/design/navi-tui-ux.md, "The hub's files and where they live"): the
// OS-convention config and state dirs, the peer list (peers.yaml), the hub's
// own settings (settings.yaml), and the optional trust store (trust.yaml) a
// relay's presence assertions are verified against.
//
// Nothing secret is stored in either dir: credentials are REFERENCES (ADR
// 0008) — a principal plus a key path, or the name of an environment variable
// holding a bearer token — never a key or a token.
package hub

import (
	"os"
	"path/filepath"
	"runtime"
)

// Environment overrides (ADR 0058 decision 5). Each has an OS-convention
// default; an explicit value wins.
const (
	// EnvConfigDir overrides the config dir (peers.yaml, settings.yaml,
	// trust.yaml live here).
	EnvConfigDir = "NAVI_CONFIG_DIR"
	// EnvStateDir overrides the state dir (non-secret local state: last-known
	// navi stats and chat rows kept while a navi is unreachable).
	EnvStateDir = "NAVI_STATE_DIR"
	// EnvPeers overrides the peer-list path alone.
	EnvPeers = "NAVI_PEERS"
	// EnvSettings overrides the settings-file path alone.
	EnvSettings = "NAVI_SETTINGS"
	// EnvTrust overrides the trust-store path alone.
	EnvTrust = "NAVI_TRUST"
)

// ConfigDir returns the hub's config directory: $NAVI_CONFIG_DIR when set, else
// OS convention — Linux/BSD $XDG_CONFIG_HOME/navi else ~/.config/navi; macOS
// ~/Library/Application Support/navi; Windows %AppData%\navi.
func ConfigDir() string {
	if dir := os.Getenv(EnvConfigDir); dir != "" {
		return dir
	}
	return filepath.Join(userConfigBase(), "navi")
}

// StateDir returns the hub's state directory: $NAVI_STATE_DIR when set, else OS
// convention — Linux/BSD $XDG_STATE_HOME/navi else ~/.local/state/navi; macOS
// ~/Library/Application Support/navi; Windows %LocalAppData%\navi.
func StateDir() string {
	if dir := os.Getenv(EnvStateDir); dir != "" {
		return dir
	}
	return filepath.Join(userStateBase(), "navi")
}

// PeersPath returns the peer-list path: $NAVI_PEERS when set, else
// <config>/peers.yaml.
func PeersPath() string {
	if p := os.Getenv(EnvPeers); p != "" {
		return p
	}
	return filepath.Join(ConfigDir(), "peers.yaml")
}

// SettingsPath returns the settings path: $NAVI_SETTINGS when set, else
// <config>/settings.yaml.
func SettingsPath() string {
	if p := os.Getenv(EnvSettings); p != "" {
		return p
	}
	return filepath.Join(ConfigDir(), "settings.yaml")
}

// TrustPath returns the trust-store path: $NAVI_TRUST when set, else
// <config>/trust.yaml.
func TrustPath() string {
	if p := os.Getenv(EnvTrust); p != "" {
		return p
	}
	return filepath.Join(ConfigDir(), "trust.yaml")
}

// userConfigBase is the OS convention for an operator's config area (the
// directory holding the "navi" child). It intentionally mirrors
// os.UserConfigDir's Linux/BSD, macOS and Windows rules but is kept local so
// the hub's convention is explicit and testable.
func userConfigBase() string {
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support")
		}
	case "windows":
		if appData := os.Getenv("AppData"); appData != "" {
			return appData
		}
	default: // linux, bsd
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			return xdg
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".config")
		}
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return dir
	}
	return "."
}

// userStateBase is the OS convention for an operator's state area (the
// directory holding the "navi" child).
func userStateBase() string {
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support")
		}
	case "windows":
		if local := os.Getenv("LocalAppData"); local != "" {
			return local
		}
	default: // linux, bsd
		if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
			return xdg
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "state")
		}
	}
	return userConfigBase()
}
