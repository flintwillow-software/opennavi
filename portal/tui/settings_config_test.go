package tui

import (
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/object"
)

// configSurface wraps the thought surface and adds the read-only navi_config
// singleton the navi exposes (NAVI-705).
type configSurface struct {
	*multiSurface
}

func (s configSurface) Types() ([]object.Type, error) {
	ts, err := s.multiSurface.Types()
	if err != nil {
		return nil, err
	}
	return append(ts, object.Type{
		Name: "navi_config", Label: "Navi config", ID: "id",
		Fields: []object.Field{
			{Name: "id", Label: "ID", Kind: object.KindString, ReadOnly: true},
			{Name: "name", Label: "Name", Kind: object.KindString, ReadOnly: true},
			{Name: "provider", Label: "Provider", Kind: object.KindString, ReadOnly: true},
			{Name: "model", Label: "Model", Kind: object.KindString, ReadOnly: true},
			{Name: "context_budget", Label: "Context budget", Kind: object.KindInt, ReadOnly: true},
			{Name: "max_turns", Label: "Max turns", Kind: object.KindInt, ReadOnly: true},
			{Name: "max_concurrent", Label: "Max concurrent", Kind: object.KindInt, ReadOnly: true},
		},
	}), nil
}

func (s configSurface) List(typeName string, _ object.Query) ([]object.Object, string, error) {
	if typeName == "navi_config" {
		return []object.Object{{Type: "navi_config", ID: "config", Fields: map[string]any{
			"id": "config", "name": "cfgtest", "provider": "openrouter",
			"model": "qwen/test-model", "context_budget": 8000,
			"max_turns": 16, "max_concurrent": 3,
		}}}, "", nil
	}
	return s.multiSurface.List(typeName, object.Query{})
}

// TestSettingsShowsNaviConfigValues pins NAVI-705: the settings tab renders the
// navi's effective config values from the read-only navi_config object, through
// the same object surface every other screen uses.
func TestSettingsShowsNaviConfigValues(t *testing.T) {
	q := newQueue(t)
	s := configSurface{multiSurface: &multiSurface{q: q}}
	m := newMultiModel(t, q, s)
	resize(m, 100, 30)

	m.goTab(tabSettings)
	out := m.View()
	for _, want := range []string{
		"Context budget", "8000",
		"Max turns", "16",
		"Max concurrent", "3",
		"openrouter", "qwen/test-model", "cfgtest",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("settings page missing %q:\n%s", want, out)
		}
	}
	// The old stub text must be gone.
	if strings.Contains(out, "nothing to configure yet") {
		t.Errorf("settings page still shows the stub text:\n%s", out)
	}
}

// TestSettingsFallsBackWithoutConfigType: a surface that exposes no
// navi_config type gets the honest "no config type" message rather than the
// old stub or invented values.
func TestSettingsFallsBackWithoutConfigType(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q}
	m := newMultiModel(t, q, s)
	resize(m, 100, 30)

	m.goTab(tabSettings)
	out := m.View()
	if !strings.Contains(out, "navi_config") {
		t.Errorf("settings page does not say the config type is missing:\n%s", out)
	}
}
