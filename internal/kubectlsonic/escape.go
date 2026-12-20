// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Everything kubectl sonic prints passes one escaping step: what it reads
// from the cluster (any object's names, labels, spec and status, which a
// switch, another user or a compromised controller may have written) can
// carry control characters, and printed as they are, escape sequences or
// carriage returns would drive the terminal it is shown on, and newlines
// would forge lines of the plugin's own output. The plugin's standard
// output is an escapingWriter (see Options.out), which keeps newlines; every
// value the plugin prints on one line (names, phases, reasons, messages,
// hints, annotations) is escaped with EscapeLine before, so that only the
// plugin's own newlines and a command's output (status.output) start a
// line. Every error a command returns is escaped to one line (see
// escapedError); main escapes what it prints to stderr as well. The one exception is a command's output
// (status.output) printed with --raw-output to something other than a
// terminal, which is passed on as the switch reported it, for programs that
// read it (see Options.rawOut); whoever opts in must not pass it on to a
// terminal (less -R, tee). --raw prints JSON whose strings have every control
// character escaped by the encoder (see escapeJSON).

// EscapeControl escapes the control characters of s other than newline and
// tab, and bytes that are not UTF-8, so that what a switch reports cannot
// drive the terminal it is shown on: C0 and C1 controls (escape sequences,
// carriage returns that overwrite a line, the 8-bit CSI), Unicode bidi
// controls, the line and paragraph separators, and the characters that
// print as nothing or as a plain space (see isControl). It is for
// multi-line text: a command's output. A backslash in it is kept, so that
// output stays readable: a literal "\x1b" in a command's output prints like
// an escaped ESC.
func EscapeControl(s string) string { return escape(s, false) }

// EscapeLine is EscapeControl that also escapes newline, tab and backslash
// (as \n, \t and \\): for every value printed on one line (a name, a
// reason, a message, an error), so that it can add no line and no column
// to what the plugin prints, and two different values never print alike.
func EscapeLine(s string) string { return escape(s, true) }

func escape(s string, line bool) string {
	special := func(r rune) bool { return isControl(r) || (line && (r == '\n' || r == '\t' || r == '\\')) }
	if utf8.ValidString(s) && !strings.ContainsFunc(s, special) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		size := escapeNext(&b, s[i:], line)
		i += size
	}
	return b.String()
}

// escapeNext writes the first rune of s, escaped, to b, and returns its
// length in s.
func escapeNext(b *strings.Builder, s string, line bool) int {
	r, size := utf8.DecodeRuneInString(s)
	switch {
	case r == utf8.RuneError && size == 1:
		fmt.Fprintf(b, "\\x%02x", s[0])
	case line && r == '\n':
		b.WriteString(`\n`)
	case line && r == '\t':
		b.WriteString(`\t`)
	case line && r == '\\':
		b.WriteString(`\\`)
	case !isControl(r):
		b.WriteString(s[:size])
	case r < 0x80:
		fmt.Fprintf(b, "\\x%02x", r)
	case r > 0xffff:
		fmt.Fprintf(b, "\\U%08x", r)
	default:
		fmt.Fprintf(b, "\\u%04x", r)
	}
	return size
}

// EscapeLineCut is EscapeLine cut to at most n bytes, with "..." in place
// of what is cut: the cut falls between runes and between escapes, never
// inside one.
func EscapeLineCut(s string, n int) string {
	full := EscapeLine(s)
	if len(full) <= n {
		return full
	}
	var b, piece strings.Builder
	for i := 0; i < len(s); {
		piece.Reset()
		i += escapeNext(&piece, s[i:], true)
		if b.Len()+piece.Len() > n-3 {
			break
		}
		b.WriteString(piece.String())
	}
	return b.String() + "..."
}

// isControl reports whether r is escaped: a control character other than
// newline and tab (C0, C1), a bidi control, the line and paragraph
// separators, and every character that prints as nothing or as a plain
// space, so that two different values do not print alike: the format
// characters (category Cf: zero-width space and joiners, word joiner, byte
// order mark, soft hyphen), the other default-ignorable code points
// (Hangul fillers, combining grapheme joiner, variation selectors), the
// space separators other than the space itself (no-break, en, em, thin,
// ideographic and other spaces) and the braille pattern blank.
func isControl(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) || r == '\u2028' || r == '\u2029' ||
		unicode.In(r, unicode.Bidi_Control, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) ||
		(unicode.Is(unicode.Zs, r) && r != ' ') || r == '\u2800')
}

// escapingWriter escapes what is written to it with EscapeControl. A rune
// split across two writes is held back until it is complete.
type escapingWriter struct {
	w       io.Writer
	partial []byte
}

func (e *escapingWriter) Write(p []byte) (int, error) {
	data := append(e.partial, p...)
	cut := len(data)
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				cut = i
			}
			break
		}
	}
	e.partial = append([]byte(nil), data[cut:]...)
	if _, err := io.WriteString(e.w, EscapeControl(string(data[:cut]))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// escapedError is an error whose text is escaped to one line (see
// EscapeLine); errors.Is and errors.As still see the error it wraps.
type escapedError struct {
	err  error
	text string
}

func (e escapedError) Error() string { return e.text }
func (e escapedError) Unwrap() error { return e.err }

// escapeError returns err escaped to one line, every part of its text
// escaped exactly once: EscapeLine escapes the backslashes of its own
// escapes again, so it must not be applied to escaped text. An error that
// is escaped already is returned as it is. An error that wraps an escaped
// one (fmt.Errorf("...: %w", escaped)) carries the escaped text in its
// own: only the text around it is escaped.
func escapeError(err error) error {
	if err == nil {
		return nil
	}
	if _, done := err.(escapedError); done {
		return err
	}
	text := err.Error()
	var inner escapedError
	if errors.As(err, &inner) {
		if i := strings.LastIndex(text, inner.text); i >= 0 {
			return escapedError{err: err, text: EscapeLine(text[:i]) + inner.text + EscapeLine(text[i+len(inner.text):])}
		}
	}
	return escapedError{err: err, text: EscapeLine(text)}
}

// ErrorLine returns the text of err escaped to one line (see EscapeLine),
// escaped once also when the plugin's command escaped it already.
func ErrorLine(err error) string {
	return escapeError(err).Error()
}

// escapeJSON returns raw, which must be JSON, indented, with every control
// character in its strings escaped as \uXXXX: encoding/json escapes C0
// controls and the line separators, but not C1 or bidi controls. Outside
// strings JSON has only ASCII structure and whitespace, so the result is
// the same JSON value.
func escapeJSON(raw []byte) ([]byte, error) {
	var compact, indented bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	if err := json.Indent(&indented, compact.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	return []byte(escapeJSONControls(indented.String()) + "\n"), nil
}

// escapeJSONControls returns s, JSON text, with every control character
// in its strings (see isControl) escaped as \uXXXX. Outside strings JSON
// has only ASCII structure and white space, which is kept.
func escapeJSONControls(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r != '\n' && r != ' ' && isControl(r) {
			// JSON escapes a character beyond U+FFFF as its UTF-16
			// surrogate pair.
			if r1, r2 := utf16.EncodeRune(r); r1 != unicode.ReplacementChar {
				fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
				continue
			}
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// escaping returns w as an escapingWriter, for the exported printers that
// may be called with any writer.
func escaping(w io.Writer) io.Writer {
	if _, ok := w.(*escapingWriter); ok {
		return w
	}
	return &escapingWriter{w: w}
}
