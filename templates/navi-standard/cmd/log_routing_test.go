package main

import (
	"path/filepath"
	"testing"
)

// TestLogRoutingDecisionTable: the two combinations of the simplified routing.
func TestLogRoutingDecisionTable(t *testing.T) {
	dir := t.TempDir()
	explicit := filepath.Join(dir, "custom.log")

	cases := []struct {
		name     string
		logFile  string
		wantStde bool
		wantFile string
	}{
		{"no-file", "", true, ""},
		{"explicit-file", explicit, false, explicit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route := resolveLogRoute(tc.logFile)
			if route.stderr != tc.wantStde {
				t.Fatalf("stderr = %v, want %v", route.stderr, tc.wantStde)
			}
			if route.path != tc.wantFile {
				t.Fatalf("file = %q, want %q", route.path, tc.wantFile)
			}
		})
	}
}
