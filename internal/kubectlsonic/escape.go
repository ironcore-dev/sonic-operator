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
	"unicode/utf8"
)

// Everything kubectl sonic prints passes one escaping step: what it reads
// from the cluster (any object's names, labels, spec and status, which a
// switch, another user or a compromised controller may have written) can
// carry control characters, and printed as they are, escape sequences or
// carriage returns would drive the terminal it is shown on. The plugin's
// standard output is an escapingWriter (see Options.out), and every error a
// command returns is escaped (see escapedError); main escapes what it
// prints to stderr as well. The one exception is a command's output
// (status.output) printed with --raw-output to something other than a
// terminal, which is passed on as the switch reported it, for programs that
// read it (see Options.rawOut); whoever opts in must not pass it on to a
// terminal (less -R, tee). --raw prints JSON whose strings have every control
// character escaped by the encoder (see escapeJSON).

// EscapeControl escapes the control characters of s other than newline and
// tab, and bytes that are not UTF-8, so that what a switch reports cannot
// drive the terminal it is shown on: C0 and C1 controls (escape sequences,
// carriage returns that overwrite a line, the 8-bit CSI), Unicode bidi
// controls and the line and paragraph separators.
func EscapeControl(s string) string {
	if utf8.ValidString(s) && !strings.ContainsFunc(s, isControl) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case !isControl(r):
			b.WriteString(s[i : i+size])
		case r < 0x80:
			fmt.Fprintf(&b, "\\x%02x", r)
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
		i += size
	}
	return b.String()
}

func isControl(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.In(r, unicode.Bidi_Control))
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

// escapedError is an error whose text is escaped; errors.Is and errors.As
// still see the error it wraps.
type escapedError struct{ err error }

func (e escapedError) Error() string { return EscapeControl(e.err.Error()) }
func (e escapedError) Unwrap() error { return e.err }

func escapeError(err error) error {
	if err == nil {
		return nil
	}
	var done escapedError
	if errors.As(err, &done) && done.err == err {
		return err
	}
	return escapedError{err}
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
	var b bytes.Buffer
	for _, r := range indented.String() {
		if r != '\n' && isControl(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// escaping returns w as an escapingWriter, for the exported printers that
// may be called with any writer.
func escaping(w io.Writer) io.Writer {
	if _, ok := w.(*escapingWriter); ok {
		return w
	}
	return &escapingWriter{w: w}
}
