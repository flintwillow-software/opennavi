package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// TestDispatchHelpOnNoArgs pins the new behavior: no args prints usage.
func TestDispatchHelpOnNoArgs(t *testing.T) {
	out, code := captureStdout(t, func() int { return dispatch(nil) })
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"navi-standard run", "navi-standard portal", "navi-standard thought", "navi-standard health"} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage missing %q:\n%s", want, out)
		}
	}
}

// TestDispatchUnknownCommand tests that unknown commands print usage to stderr.
func TestDispatchUnknownCommand(t *testing.T) {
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
