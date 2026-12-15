// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// ParseDiff reads the output of a Diff command.
func ParseDiff(output string) (*switchcommand.DiffReport, error) {
	rep := &switchcommand.DiffReport{}
	if err := json.Unmarshal([]byte(output), rep); err != nil {
		return nil, fmt.Errorf("the switch's Diff output is not a diff report (cut at the output limit?): %w", err)
	}
	return rep, nil
}

// PrintDiff renders a diff report: a line per listed entry, and for each
// entry that differs the paths whose values differ, "-" running and "+"
// desired. Entries in sync are counted; a report cut at the switch's output
// limit is shown as a partial diff and says so.
func PrintDiff(w io.Writer, rep *switchcommand.DiffReport) {
	// Everything in the report comes from the switch.
	out := escaping(w)
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format, args...) }
	// Every value from the report is escaped to one line (see EscapeLine).
	p("SwitchConfig %s generation %d (applied %d)\n", EscapeLine(rep.SwitchConfig), rep.Generation, rep.AppliedGeneration)
	if rep.NotTranslated != "" {
		p("! the switch cannot translate this generation, nothing compared: %s\n", oneLine(rep.NotTranslated, 2048))
	}
	counts := map[switchcommand.DiffState]int{}
	for _, e := range rep.Entries {
		counts[e.State]++
		p("%-8s %s", EscapeLine(string(e.State)), EscapeLine(e.Source))
		if e.Message != "" {
			p("  (%s)", oneLine(e.Message, 160))
		}
		p("\n")
		if e.State != switchcommand.DiffDrifted && e.State != switchcommand.DiffMissing {
			continue
		}
		desired, observed := switchcommand.Flatten(e.Desired), switchcommand.Flatten(e.Observed)
		if e.State == switchcommand.DiffMissing {
			observed = map[string]string{}
		}
		for _, path := range slices.Sorted(maps.Keys(union(desired, observed))) {
			shown := EscapeLine(path)
			d, inD := desired[path]
			o, inO := observed[path]
			switch {
			case inD && inO && d == o:
				continue
			case inO:
				p("    - %s: %s\n", shown, diffValue(o))
				if inD {
					p("    + %s: %s\n", shown, diffValue(d))
				}
			default:
				p("    + %s: %s\n", shown, diffValue(d))
			}
		}
	}
	for _, c := range rep.ExtraClaims {
		p("%-8s %s  (owned on the switch, not in the desired generation)\n", "Extra", EscapeLine(c))
	}
	if rep.Truncated {
		p("! partial diff: the report was cut at the switch's output limit; %d more differing entries and %d more extra claims are not shown (raise the switch's --switchlet-command-output-bytes to see them)\n",
			rep.OmittedEntries, rep.OmittedExtraClaims)
	}
	p("%d in sync, %d drifted, %d missing, %d errors, %d extra", counts[switchcommand.DiffInSync]+rep.InSyncEntries, counts[switchcommand.DiffDrifted],
		counts[switchcommand.DiffMissing], counts[switchcommand.DiffError], len(rep.ExtraClaims)+rep.OmittedExtraClaims)
	if rep.Truncated {
		p(", %d differing not shown", rep.OmittedEntries)
	}
	p("\n")
}

// diffValue returns a value of switchcommand.Flatten, a JSON literal, for
// one line: JSON escapes newline, tab, backslash and the C0 controls, and
// the other characters EscapeLine escapes are escaped as JSON escapes too
// (see escapeJSONControls), so that the literal is escaped once and stays
// valid JSON. A value that is not JSON is escaped with EscapeLine.
func diffValue(s string) string {
	if !utf8.ValidString(s) || !json.Valid([]byte(s)) || strings.ContainsAny(s, "\n\t") {
		return EscapeLine(s)
	}
	return escapeJSONControls(s)
}

func union(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}
