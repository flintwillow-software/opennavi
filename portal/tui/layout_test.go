package tui

import (
	"fmt"
	"strings"
	"testing"
)

// TestFrameGeometryIsExact is the property test for the region arithmetic.
//
// regionRows decides how tall each region is and render emits them; the two
// must agree EXACTLY, because a disagreement is silent — the frame pads or
// clips, and the thing nearest the edge (the footer) is what disappears. That
// happened twice during the tabbed-client work: once because the footer was
// gated on the navi's name, and once because the gutter count conflated ROWS
// with REGIONS (the editor is five rows but one region), which clipped the
// footer off the bottom.
//
// The invariants below are what the contract actually promises:
//   - exactly `height` lines, each exactly `width` columns
//   - the footer is on the LAST line, never floating or clipped
//   - no leading blank row when the frame has enough room
func TestFrameGeometryIsExact(t *testing.T) {
	widths := []int{40, 50, 60, 80, 99, 100, 120, 160}
	heights := []int{10, 14, 20, 24, 40}

	for _, w := range widths {
		for _, h := range heights {
			for _, withEditor := range []bool{true, false} {
				for _, withHeader := range []bool{true, false} {
					name := fmt.Sprintf("%dx%d/editor=%v/header=%v", w, h, withEditor, withHeader)
					t.Run(name, func(t *testing.T) {
						f := newFrame(w, h, newThemeFor(false))
						f.tabs = tabLabels
						f.naviName = "navi"
						f.help = "? to view keybinds"
						if withHeader {
							f.title = "a screen"
							f.hasHeader = true
						}
						if withEditor {
							f.inputPrompt = "steer ›"
						}

						out := f.render("", []string{"body"}, "")
						lines := strings.Split(out, "\n")

						if len(lines) != h {
							t.Fatalf("rendered %d lines, want %d", len(lines), h)
						}
						for i, l := range lines {
							if got := displayWidth(l); got != w {
								t.Fatalf("line %d is %d columns, want %d: %q", i, got, w, l)
							}
						}

						// The footer's own text must be on the final line. On a
						// terminal too short for the chrome it may be shed, so
						// only assert when the frame had room for it.
						r := f.regionRows()
						if r.footer > 0 {
							last := lines[len(lines)-1]
							if !strings.Contains(last, "navi") && !strings.Contains(last, "keybinds") {
								t.Errorf("footer is not on the last line; last=%q", last)
							}
						}

						// With room to spare the chrome starts at the very top:
						// leading blanks mean the arithmetic over-budgeted.
						if h >= 20 && strings.TrimSpace(lines[0]) == "" {
							t.Errorf("frame starts with a blank line at %s:\n%s", name, out)
						}
					})
				}
			}
		}
	}
}
