package tui

import (
	"errors"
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

// TestSettingsShowsNaviConfigValues pins NAVI-705, now on the NAVI PAGE's
// config region (NAVI-748): a navi's effective config is the navi's, not the
// hub's settings tab (NAVI-751). It renders from the read-only navi_config
// object, through the same object surface every other screen uses.
func TestSettingsShowsNaviConfigValues(t *testing.T) {
	q := newQueue(t)
	s := configSurface{multiSurface: &multiSurface{q: q}}
	m := newMultiModel(t, q, s)
	resize(m, 100, 30)

	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "cfgtest", Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.openNavipage(PeerRow{Name: "cfgtest", Kind: "navi", Via: "local", Status: "busy"})
	m.naviRegion = int(naviRegionConfig)
	m.loadNaviConfig()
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
	// It is the navi's config, not the hub's settings tab: the settings tab
	// names the hub, never this navi's provider/model.
	m.goTab(tabSettings)
	if strings.Contains(m.View(), "qwen/test-model") {
		t.Errorf("the hub settings tab shows a navi's config:\n%s", m.View())
	}
}

// TestSettingsFallsBackWithoutConfigType: a surface that exposes no
// navi_config type gets the honest "no config type" message on the navi page's
// config region rather than invented values.
func TestSettingsFallsBackWithoutConfigType(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q}
	m := newMultiModel(t, q, s)
	resize(m, 100, 30)

	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "plain", Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.openNavipage(PeerRow{Name: "plain", Kind: "navi", Via: "local", Status: "busy"})
	m.naviRegion = int(naviRegionConfig)
	m.loadNaviConfig()
	if out := m.View(); !strings.Contains(out, "no configuration reported") && !strings.Contains(out, "navi_config") {
		t.Errorf("navi page config region does not say the config is missing:\n%s", out)
	}
}

// failingConfigSurface exposes the navi_config type but fails the List read
// (e.g. an auth or transport failure).
type failingConfigSurface struct {
	*multiSurface
}

func (s failingConfigSurface) Types() ([]object.Type, error) {
	ts, err := s.multiSurface.Types()
	if err != nil {
		return nil, err
	}
	return append(ts, object.Type{
		Name: "navi_config", Label: "Navi config", ID: "id",
		Fields: []object.Field{{Name: "id", Kind: object.KindString, ReadOnly: true}},
	}), nil
}

func (s failingConfigSurface) List(typeName string, _ object.Query) ([]object.Object, string, error) {
	if typeName == "navi_config" {
		return nil, "", errors.New("permission denied: read:navi_config")
	}
	return s.multiSurface.List(typeName, object.Query{})
}

// TestSettingsReportsReadFailure: a navi_config type that exists but whose
// read failed is reported as a failed read in the navi page's config region,
// not as "no configuration reported" — the page must not misdiagnose an
// auth/transport error as a missing type.
func TestSettingsReportsReadFailure(t *testing.T) {
	q := newQueue(t)
	s := failingConfigSurface{multiSurface: &multiSurface{q: q}}
	m := newMultiModel(t, q, s)
	resize(m, 100, 30)

	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "cfgtest", Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.openNavipage(PeerRow{Name: "cfgtest", Kind: "navi", Via: "local", Status: "busy"})
	m.naviRegion = int(naviRegionConfig)
	m.loadNaviConfig()
	out := m.View()
	if !strings.Contains(out, "read failed") || !strings.Contains(out, "permission denied") {
		t.Errorf("navi page config region does not report the read failure:\n%s", out)
	}
}
