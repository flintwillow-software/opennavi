package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/navi/cli"
)

// captureStdout runs fn with stdout redirected and returns what it printed.
func captureStdout(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = old
	blob, _ := io.ReadAll(r)
	return string(blob), code
}

// TestNoArgsListsPortalsAndClientRoles pins that `opennavi` with no arguments
// lists the portals and the client roles (ADR 0058 decision 1).
func TestNoArgsListsPortalsAndClientRoles(t *testing.T) {
	out, code := captureStdout(t, func() int { return dispatch(nil) })
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"opennavi portal", "opennavi thought", "opennavi health", "opennavi enqueue"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
}

// TestPortalListCarriesTUIAndGUI pins the portal command table.
func TestPortalListCarriesTUIAndGUI(t *testing.T) {
	out, code := captureStdout(t, func() int { return dispatch([]string{"portal"}) })
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"tui", "gui"} {
		if !strings.Contains(out, want) {
			t.Errorf("portal list missing %q:\n%s", want, out)
		}
	}
}

// TestPortalDefsCarryRun pins that every portal in the table has a Run or a
// RunHub (replacing the old hard-coded switch): the tui is the hub terminal
// portal (ADR 0077 — RunHub over the peer list), the gui slot reports that no
// graphical portal ships, and NO portal is the retired single-nav attach
// (tui.RunAttached a single endpoint).
func TestPortalDefsCarryRun(t *testing.T) {
	defs := portalDefs()
	seen := map[string]bool{}
	for _, d := range defs {
		seen[d.Name] = true
		if d.Run == nil && d.RunHub == nil {
			t.Errorf("portal %q has neither Run nor RunHub", d.Name)
		}
		if d.Name == "tui" {
			if d.RunHub == nil {
				t.Error("the tui portal must be the hub (RunHub); the single-nav RunAttached is removed")
			}
			if d.Run != nil {
				t.Error("the tui portal must not carry the single-nav Run")
			}
		}
	}
	for _, want := range []string{"tui", "gui"} {
		if !seen[want] {
			t.Errorf("portal table missing %q", want)
		}
	}

	// The gui slot is listed but reports it ships no graphical portal.
	for _, d := range defs {
		if d.Name == "gui" {
			if err := d.Run(context.Background(), "http://127.0.0.1:1", nil); err == nil {
				t.Error("the gui slot must report that no graphical portal ships")
			}
		}
	}
}

// TestPortalTUITakesThePeerListNotAnEndpoint pins the deprecation guard
// (NAVI-1047, ADR 0077 decision 4): `portal tui` is the hub over the peer
// list, so --url and a positional endpoint are refused rather than silently
// falling back to single-nav attach.
func TestPortalTUITakesThePeerListNotAnEndpoint(t *testing.T) {
	for _, args := range [][]string{
		{"portal", "tui", "--url", "http://127.0.0.1:8090"},
		{"portal", "tui", "http://127.0.0.1:8090"},
		{"portal", "tui", "--principal", "service:cli", "--key", "/tmp/k.pem", "--key-id", "k1"},
	} {
		if err := cli.Portal(args[1:], portalDefs()); err == nil {
			t.Errorf("cli.Portal(%v) must refuse the single-nav addressing", args)
		}
	}
}

// TestUnknownCommand pins the exit code for an unknown command.
func TestUnknownCommand(t *testing.T) {
	old := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w
	code := dispatch([]string{"frobnicate"})
	_ = w.Close()
	os.Stderr = old
	blob, _ := io.ReadAll(r)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(string(blob), "unknown command") {
		t.Errorf("stderr missing 'unknown command':\n%s", blob)
	}
}
