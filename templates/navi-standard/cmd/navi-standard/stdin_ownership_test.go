package main

import (
	"os"
	"strings"
	"testing"
)

// TestRunNoTUIInHost: source-level tripwire confirming run is headless —
// host.go must not import or use tui, and reference.go must not add an
// in-process portal.
func TestRunNoTUIInHost(t *testing.T) {
	src := readTestFile(t, "host.go")
	if strings.Contains(string(src), "\"github.com/flintwillow-software/opennavi/portal/tui\"") {
		t.Fatal("host.go imports TUI package — run should be headless")
	}

	ref := readTestFile(t, "reference.go")
	if strings.Contains(string(ref), "tui.NewPortal()") {
		t.Fatal("reference.go still adds in-process TUI portal — run should be headless")
	}
}

func readTestFile(t *testing.T, name string) []byte {
	t.Helper()
	blob, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return blob
}
