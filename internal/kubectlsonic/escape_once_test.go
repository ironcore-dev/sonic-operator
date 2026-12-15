// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// unescapeLine inverts EscapeLine; ok is false for text EscapeLine
// cannot produce.
func unescapeLine(s string) (string, bool) {
	var b []byte
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				return "", false
			}
			b = append(b, s[i:i+size]...)
			i += size
			continue
		}
		if i+1 >= len(s) {
			return "", false
		}
		switch s[i+1] {
		case 'n':
			b, i = append(b, '\n'), i+2
		case 't':
			b, i = append(b, '\t'), i+2
		case '\\':
			b, i = append(b, '\\'), i+2
		case 'x', 'u', 'U':
			n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[s[i+1]]
			if i+2+n > len(s) {
				return "", false
			}
			v, err := strconv.ParseUint(s[i+2:i+2+n], 16, 32)
			if err != nil {
				return "", false
			}
			if s[i+1] == 'x' {
				b = append(b, byte(v))
			} else {
				b = utf8.AppendRune(b, rune(v))
			}
			i += 2 + n
		default:
			return "", false
		}
	}
	return string(b), true
}

func randomEscapeInput(rng *rand.Rand) string {
	pool := []string{"a", "\\", "x", "u", "U", "0", "1", "b", "\n", "\t", "\r", "\x1b", "\x00", "\x7f", "\u0085", "\u009b", "\u00a0",
		"\u200b", "\u202e", "\u2028", "\u3000", "\u2800", "\ufeff", "\U000e0001", "\U0001f600", "\ufe0f", "\U000e0100", "\xff", "\xc3", "\xed\xa0\x80", "é", " "}
	var sb strings.Builder
	for range rng.IntN(12) {
		sb.WriteString(pool[rng.IntN(len(pool))])
	}
	return sb.String()
}

// EscapeLine is injective, prints no control character, and its result
// decodes back to the input.
func TestEscapeLineInjectiveRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	seen := map[string]string{}
	for range 200000 {
		s := randomEscapeInput(rng)
		e := EscapeLine(s)
		if strings.ContainsFunc(e, func(r rune) bool { return isControl(r) || r == '\n' || r == '\t' }) || !utf8.ValidString(e) {
			t.Fatalf("EscapeLine(%q) = %q prints a control character", s, e)
		}
		if back, ok := unescapeLine(e); !ok || back != s {
			t.Fatalf("EscapeLine(%q) = %q decodes to %q (%v)", s, e, back, ok)
		}
		if prev, ok := seen[e]; ok && prev != s {
			t.Fatalf("EscapeLine(%q) == EscapeLine(%q) == %q", s, prev, e)
		}
		seen[e] = s
	}
}

func FuzzEscapeLine(f *testing.F) {
	for _, s := range []string{"", "\\x1b", "\x1b", "\U000e0001", "\\U000e0001", "\xff", "\u00ff"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if back, ok := unescapeLine(EscapeLine(s)); !ok || back != s {
			t.Fatalf("EscapeLine(%q) = %q does not decode back: %q", s, EscapeLine(s), back)
		}
	})
}

// kubectl sonic status SWITCH prints a condition message escaped once: a
// backslash in it shows as \\, as EscapeLine prints it everywhere else.
func TestConditionMessageIsEscapedOnce(t *testing.T) {
	sw := leaf()
	msg := `path C:\tmp ESC` + "\x1b"
	meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "R", Message: msg})
	c := fakeClient(t, sw)
	var out bytes.Buffer
	if err := SwitchStatus(t.Context(), c, ns, "leaf", &out); err != nil {
		t.Fatal(err)
	}
	want := EscapeLine(msg) // path C:\\tmp ESC\x1b
	if !strings.Contains(out.String(), want) {
		t.Fatalf("condition message %q printed as\n%s\nwant it escaped once: %q", msg, out.String(), want)
	}
}

// An error printed by main is escaped exactly once: an escaped error, one
// escaped again, and one that wraps an escaped error with more text from
// the cluster, which is escaped as well.
//
// Before, an escaped error wrapped with fmt.Errorf was escaped twice.
func TestErrorLineEscapesOnce(t *testing.T) {
	inner := escapeError(errors.New(`a\b` + "\x1b"))
	for _, tc := range []struct {
		err  error
		want string
	}{
		{inner, `a\\b\x1b`},
		{escapeError(inner), `a\\b\x1b`},
		{fmt.Errorf("c\\d\x1b: %w", inner), `c\\d\x1b: a\\b\x1b`},
		{escapeError(fmt.Errorf("c\\d: %w (e\\f)", inner)), `c\\d: a\\b\x1b (e\\f)`},
		{fmt.Errorf("x: %w", fmt.Errorf("y\\: %w", inner)), `x: y\\: a\\b\x1b`},
	} {
		if got := ErrorLine(tc.err); got != tc.want {
			t.Errorf("ErrorLine(%q) = %q, want %q", tc.err, got, tc.want)
		}
		if !errors.Is(escapeError(tc.err), inner.(escapedError).err) {
			t.Errorf("escapeError(%q) hides the error it wraps", tc.err)
		}
	}
}
