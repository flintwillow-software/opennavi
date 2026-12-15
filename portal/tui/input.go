package tui

import "strings"

// An editable text buffer with a cursor (NAVI-661).
//
// The input used to be a plain string with append and backspace, so the cursor
// was always at the end: you could not fix a typo mid-sentence, and a steer
// message could only be corrected by deleting back to the mistake. This type
// carries the buffer AND the cursor position, and is the single place edit
// operations live, so the two input paths (the staged enqueue flow and the
// steer box) cannot disagree about what left/right/home/end do.
//
// It is deliberately value-semantic (a string plus an int) rather than a
// bubbles/textarea: the field is one logical line that WRAPS for display, which
// is not what a textarea models, and the package's Charm scope is already an
// exception we should not widen for one int.

// input is the buffer plus the cursor's rune offset from the start.
type input struct {
	text []rune
	cur  int // 0..len(text); the insertion point, between runes
}

// newInput builds an input from a string, with the cursor at the end.
func newInput(s string) input {
	r := []rune(s)
	return input{text: r, cur: len(r)}
}

// String is the buffer's text.
func (in input) String() string { return string(in.text) }

// Empty reports whether there is nothing to submit.
func (in input) Empty() bool { return strings.TrimSpace(string(in.text)) == "" }

// Reset clears the buffer and the cursor.
func (in input) Reset() input { return input{} }

// Insert writes runes at the cursor and advances it past them.
func (in input) Insert(s string) input {
	add := []rune(s)
	if len(add) == 0 {
		return in
	}
	out := make([]rune, 0, len(in.text)+len(add))
	out = append(out, in.text[:in.cur]...)
	out = append(out, add...)
	out = append(out, in.text[in.cur:]...)
	in.text = out
	in.cur += len(add)
	return in
}

// Backspace deletes the rune BEFORE the cursor.
func (in input) Backspace() input {
	if in.cur == 0 {
		return in
	}
	in.text = append(in.text[:in.cur-1], in.text[in.cur:]...)
	in.cur--
	return in
}

// Delete deletes the rune AFTER the cursor (the `delete` key).
func (in input) Delete() input {
	if in.cur >= len(in.text) {
		return in
	}
	in.text = append(in.text[:in.cur], in.text[in.cur+1:]...)
	return in
}

// Left and Right move by one rune; Home and End jump to the ends. They clamp
// rather than wrap: a caret that jumps from the end to the start on one key is
// disorienting in a one-line field.
func (in input) Left() input {
	if in.cur > 0 {
		in.cur--
	}
	return in
}

func (in input) Right() input {
	if in.cur < len(in.text) {
		in.cur++
	}
	return in
}

func (in input) Home() input { in.cur = 0; return in }

func (in input) End() input { in.cur = len(in.text); return in }

// KillToStart deletes from the cursor back to the beginning (`ctrl+u`), which
// is the shell's rule and what the key advertises as "clear line".
func (in input) KillToStart() input {
	in.text = append([]rune{}, in.text[in.cur:]...)
	in.cur = 0
	return in
}

// KillToEnd deletes from the cursor to the end (`ctrl+k`).
func (in input) KillToEnd() input {
	in.text = []rune(string(in.text[:in.cur]))
	return in
}

// CursorOnRunes reports whether the cursor is past the last rune, which is what
// the renderer needs to know to draw the caret at the very end of the text
// rather than before a character.
func (in input) CursorOnRunes() bool { return in.cur >= len(in.text) }

// Render returns the buffer with the caret drawn at the cursor. The caret is a
// string rather than a bool so the caller supplies its own styling (the theme's
// marker), keeping presentation out of this type.
//
// The caret is inserted BETWEEN runes, so a cursor at the end renders after the
// last character and a cursor mid-text renders before the rune it precedes —
// which is where the next keystroke will land.
func (in input) Render(caret string) string {
	if in.cur >= len(in.text) {
		return string(in.text) + caret
	}
	if in.cur <= 0 {
		return caret + string(in.text)
	}
	return string(in.text[:in.cur]) + caret + string(in.text[in.cur:])
}
