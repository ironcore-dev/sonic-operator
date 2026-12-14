// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// hostile is a string with every kind of control character the plugin must
// not print as it is: ESC sequences (OSC and CSI), BEL, CR, the 8-bit CSI
// as UTF-8 (U+009B) and as a raw byte, a bidi override and a line
// separator.
const hostile = "x\x1b]0;owned\x07\r\x1b[2J\u009b2J\u202e\u2028\x9by"

// forge, after a value, would print a line of its own and an invisible
// character if newlines were not escaped in one-line values.
const forge = "\nFORGED line\t\u200b"

// hasCtl reports a control character, or a byte that is not UTF-8, other
// than newline and tab.
func hasCtl(s string) bool {
	return EscapeControl(s) != s
}

func TestEscapeControl(t *testing.T) {
	if got := EscapeControl("a\x1b[2Jb\r\n\tc\u009b\u202e"); got != `a\x1b[2Jb\x0d`+"\n\t"+`c\u009b\u202e` {
		t.Fatalf("%q", got)
	}
	if got := EscapeControl("a\x9bb é"); got != `a\x9bb é` {
		t.Fatalf("raw 8-bit CSI: %q", got)
	}
	// A rune split across two writes is escaped once it is complete.
	var out bytes.Buffer
	w := &escapingWriter{w: &out}
	csi := []byte("\u009b")
	_, _ = w.Write(append([]byte("a"), csi[0]))
	_, _ = w.Write(append(csi[1:], 'b'))
	if out.String() != `a\u009bb` {
		t.Fatalf("split rune: %q", out.String())
	}
	if err := escapeError(errors.Join(ErrDifferences, errors.New(hostile))); !errors.Is(err, ErrDifferences) || hasCtl(err.Error()) {
		t.Fatalf("escaped error: %v", err)
	}
}

// result prints status.requestID and status.reason escaped, and the error
// of a failed request (printed to stderr by main) carries status.reason
// escaped.
func TestResultFieldsAreEscaped(t *testing.T) {
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1\x1b]0;owned\x07", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded, Reason: "Completed"}}
	out, _ := plugin(t.Context(), fakeClient(t, leaf(), cmd), time.Now(), true, "result", "leaf")
	if hasCtl(out) {
		t.Fatalf("result prints status.requestID raw: %q", out)
	}
	cmd = &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandFailed, Reason: "X\x1b[2J"}}
	_, err := plugin(t.Context(), fakeClient(t, leaf(), cmd), time.Now(), true, "result", "leaf")
	if err == nil || hasCtl(err.Error()) {
		t.Fatalf("error carries status.reason raw: %v", err)
	}
}

func TestStatusFieldsAreEscaped(t *testing.T) {
	sw := leaf()
	sw.Status.SKU, sw.Status.FirmwareVersion = "sku\x1b[2J", "fw"
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1\r\x1b[1A", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded}}
	out, _ := plugin(t.Context(), fakeClient(t, sw, cmd), time.Now(), true, "status", "leaf")
	if hasCtl(out) {
		t.Fatalf("status prints switch-reported fields raw: %q", out)
	}
}

func TestDiffHeaderAndValuesAreEscaped(t *testing.T) {
	rep, err := ParseDiff(`{"switchConfig":"leaf\u001b]0;owned\u0007","generation":1,"appliedGeneration":1,"entries":[` +
		`{"source":"VRF/a","kind":"VRF","state":"Drifted","desired":{"name":"a"},"observed":{"name":"a\u202e\u009b2J"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	PrintDiff(&out, rep)
	if hasCtl(out.String()) {
		t.Fatalf("diff prints switch-reported text raw: %q", out.String())
	}
}

// answer plays the switch: it reports every request written to the
// SwitchCommand with the status st returns for it.
func answer(t *testing.T, c client.Client, st func(id string) api.SwitchCommandStatus) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
			cmd := &api.SwitchCommand{}
			if c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd) != nil || cmd.Spec.Request == nil || cmd.Status.RequestID == cmd.Spec.Request.ID {
				continue
			}
			cmd.Status = st(cmd.Spec.Request.ID)
			_ = c.Status().Update(t.Context(), cmd)
		}
	}()
}

const driftedReport = `{"switchConfig":"leaf","generation":1,"appliedGeneration":1,"entries":[{"source":"VRF/a","state":"Drifted","desired":{"vni":1},"observed":{"vni":2}}]}`

// diff --raw follows the documented exit codes, like diff: 1 when the
// switch differs, and prints valid JSON with every control character
// escaped, C1 and bidi controls included.
func TestDiffRawExitCodeAndJSON(t *testing.T) {
	for _, tc := range []struct {
		report string
		want   error
	}{
		{driftedReport, ErrDifferences},
		{`{"switchConfig":"leaf","generation":1,"appliedGeneration":1,"inSyncEntries":2}`, nil},
		{`{"switchConfig":"leaf","entries":[{"source":"VRF/a","state":"Error"}]}`, ErrDiffIncomplete},
		{`{"switchConfig":"leaf","generation":1,"truncated":true,"omittedEntries":3}`, ErrDifferences},
	} {
		for _, raw := range []bool{false, true} {
			c := fakeClient(t, leaf())
			answer(t, c, func(id string) api.SwitchCommandStatus {
				now := metav1.Now()
				return api.SwitchCommandStatus{RequestID: id, Command: api.SwitchCommandDiff, Phase: api.SwitchCommandSucceeded, CompletionTime: &now, Output: tc.report}
			})
			args := []string{"diff", "leaf"}
			if raw {
				args = append(args, "--raw")
			}
			_, err := plugin(t.Context(), c, time.Now(), false, args...)
			if (tc.want == nil) != (err == nil) || (tc.want != nil && !errors.Is(err, tc.want)) || (tc.want == ErrDiffIncomplete && errors.Is(err, ErrDifferences)) {
				t.Errorf("raw=%v report %s: err %v, want %v", raw, tc.report, err, tc.want)
			}
		}
	}

	c := fakeClient(t, leaf())
	report := `{"switchConfig":"leaf\u001b]0;x\u0007","entries":[{"source":"VRF/a` + "\u009b\u202e" + `","state":"Drifted","desired":{"n":"a"},"observed":{"n":"b` + "\u2066" + `"}}]}`
	answer(t, c, func(id string) api.SwitchCommandStatus {
		return api.SwitchCommandStatus{RequestID: id, Command: api.SwitchCommandDiff, Phase: api.SwitchCommandSucceeded, Output: report}
	})
	out, err := plugin(t.Context(), c, time.Now(), false, "diff", "leaf", "--raw")
	if !errors.Is(err, ErrDifferences) {
		t.Fatalf("--raw: %v", err)
	}
	if hasCtl(out) || !json.Valid([]byte(out)) {
		t.Fatalf("--raw is not escaped, valid JSON: %q", out)
	}
	rep, err := ParseDiff(out)
	if err != nil || rep.SwitchConfig != "leaf\x1b]0;x\x07" || rep.Entries[0].Source != "VRF/a\u009b\u202e" {
		t.Fatalf("--raw does not decode to the switch's report: %+v %v", rep, err)
	}
}

// Every subcommand, in table, plain and error output, on a terminal and
// not, escapes what it read from the cluster: names, labels, and every
// field a switch writes in the status of Switch, SwitchConfig and
// SwitchCommand. Only a command's output to something other than a
// terminal is passed on as it is, and it is benign here.
//
// Every value is escaped exactly once, at every print site: a backslash in
// it prints as \\ (EscapeLine), or as itself in a command's output and in
// JSON's own escape, never as \\\\.
func TestHostileClusterStringsAreEscapedEverywhere(t *testing.T) {
	// Every value but the output also tries to forge a line, and carries a
	// backslash.
	const hostile = hostile + forge + backslashed
	cond := []metav1.Condition{{Type: "Ready" + hostile, Status: metav1.ConditionStatus("True" + hostile), Reason: "R" + hostile, Message: "m" + hostile}}
	objects := func(output string) []client.Object {
		sw := leaf()
		sw.Labels = map[string]string{"l": hostile}
		sw.Spec.ConfigDelivery = api.ConfigDelivery("Switchlet" + hostile)
		sw.Status.SKU, sw.Status.FirmwareVersion, sw.Status.State = hostile, hostile, api.SwitchState(hostile)
		sw.Status.Conditions = append(cond, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse, Reason: hostile})
		other := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "spine" + hostile, UID: "uid-spine"}}
		sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", Generation: 2},
			Status: api.SwitchConfigStatus{Driver: &api.SwitchConfigDriverStatus{Name: hostile, Version: hostile, Capabilities: []string{hostile}},
				Conditions: append(cond, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: hostile})}}
		cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", Labels: map[string]string{LabelSwitch: hostile},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: ptr(true)}}},
			Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "pending" + hostile, Command: api.SwitchCommandName("Show" + hostile)}},
			Status: api.SwitchCommandStatus{RequestID: hostile, Command: api.SwitchCommandName(hostile), Phase: api.SwitchCommandPhase("Running" + hostile),
				Reason: hostile, Message: hostile, Output: output, ExecutedBy: hostile, BootID: hostile}}
		return []client.Object{sw, other, sc, cmd}
	}
	// The switch reports every request with hostile strings in every field.
	reply := func(output string) func(string) api.SwitchCommandStatus {
		return func(id string) api.SwitchCommandStatus {
			now := metav1.Now()
			return api.SwitchCommandStatus{RequestID: id, Command: api.SwitchCommandName(hostile), Phase: api.SwitchCommandFailed, Reason: hostile, Message: hostile,
				Output: output, ExecutedBy: hostile, BootID: hostile, StartTime: &now, CompletionTime: &now}
		}
	}
	diffReply := func(id string) api.SwitchCommandStatus {
		return api.SwitchCommandStatus{RequestID: id, Command: api.SwitchCommandDiff, Phase: api.SwitchCommandSucceeded, Message: hostile,
			Output: `{"switchConfig":"` + hostileJSON + `","entries":[{"source":"` + hostileJSON + `","kind":"` + hostileJSON + `","state":"Drifted","message":"` + hostileJSON +
				`","desired":{"` + hostileJSON + `":"` + hostileJSON + `"},"observed":{"` + hostileJSON + `":1}},{"source":"b","state":"` + hostileJSON +
				`"}],"extraClaims":["` + hostileJSON + `"],"notTranslated":"` + hostileJSON + `"}`}
	}
	for _, terminal := range []bool{true, false} {
		output := strings.ReplaceAll(hostile, forge, "")
		if !terminal {
			output = "benign output\n"
		}
		for _, tc := range []struct {
			args  []string
			reply func(string) api.SwitchCommandStatus
			fresh bool
			// noValue: it prints nothing read from the cluster.
			noValue bool
		}{
			{args: []string{"status"}},
			{args: []string{"status", "leaf"}},
			{args: []string{"result", "leaf"}},
			{args: []string{"cancel", "leaf"}},
			{args: []string{"show", "leaf", "version"}, reply: reply(output), fresh: true},
			{args: []string{"run", "leaf", "ShowPorts"}, reply: reply(output), fresh: true},
			{args: []string{"reboot", "leaf", "--yes"}, reply: reply(output), fresh: true},
			{args: []string{"diff", "leaf"}, reply: diffReply, fresh: true},
			{args: []string{"diff", "leaf", "--raw"}, reply: diffReply, fresh: true},
			{args: []string{"show", "leaf", "version", "--wait", "50ms"}, fresh: true, noValue: true},
			{args: []string{"show", "leaf", "version", "--no-wait"}, fresh: true, noValue: true},
			{args: []string{"status", "spine" + hostile}},
		} {
			objs := objects(output)
			if tc.fresh {
				// No request pending, so that a new one can be issued.
				objs[3].(*api.SwitchCommand).Spec.Request = nil
				objs[3].(*api.SwitchCommand).Status.Phase = api.SwitchCommandSucceeded
			}
			c := fakeClient(t, objs...)
			if tc.reply != nil {
				answer(t, c, tc.reply)
			}
			out, err := plugin(t.Context(), c, time.Now(), terminal, tc.args...)
			if hasCtl(out) {
				t.Errorf("terminal=%v %v printed control characters: %q", terminal, tc.args, out)
			}
			printed := out
			if err != nil {
				printed += "\n" + ErrorLine(err)
			}
			if strings.Contains(printed, EscapeLine(EscapeLine(backslashed))) {
				t.Errorf("terminal=%v %v printed a value escaped twice: %q", terminal, tc.args, printed)
			}
			if !strings.Contains(printed, EscapeLine(backslashed)) && !tc.noValue && !slices.Contains(tc.args, "--raw") {
				t.Errorf("terminal=%v %v printed no value escaped: %q", terminal, tc.args, printed)
			}
			if err != nil && hasCtl(err.Error()) {
				t.Errorf("terminal=%v %v returned control characters: %q", terminal, tc.args, err.Error())
			}
			if err != nil && strings.ContainsAny(err.Error(), "\n\t") {
				t.Errorf("terminal=%v %v returned an error of more than one line: %q", terminal, tc.args, err.Error())
			}
			for _, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(strings.TrimSpace(l), "FORGED") {
					t.Errorf("terminal=%v %v printed a line a value forged: %q", terminal, tc.args, out)
				}
			}
		}
	}
}

// backslashed is a value with a backslash: EscapeLine prints it as q\\z,
// and twice escaped as q\\\\z.
const backslashed = `q\z`

// hostileJSON is hostile, with forge and backslashed, as the inside of a
// JSON string.
var hostileJSON = func() string {
	b, _ := json.Marshal(hostile + forge + backslashed)
	return string(b[1 : len(b)-1])
}()

// cancel removes a request the switch has not started, and one it
// finished, and says which; a request the switch is running cannot be
// cancelled: it is left in place and cancel fails.
func TestCancelReportsTruthfully(t *testing.T) {
	c := fakeClient(t, leaf())
	if _, err := plugin(t.Context(), c, time.Now(), false, "show", "leaf", "version", "--no-wait"); err != nil {
		t.Fatal(err)
	}
	out, err := plugin(t.Context(), c, time.Now(), false, "cancel", "leaf")
	if err != nil || !strings.Contains(out, "before the switch reported starting it; the switch does not start it now") || pending(t, c) != nil {
		t.Fatalf("not started: %q %v", out, err)
	}
	if out, err := plugin(t.Context(), c, time.Now(), false, "cancel", "leaf"); err != nil || !strings.Contains(out, "has no pending request") {
		t.Fatalf("nothing pending: %q %v", out, err)
	}

	setStatus := func(phase api.SwitchCommandPhase) string {
		if _, err := plugin(t.Context(), c, time.Now(), false, "reboot", "leaf", "--yes", "--no-wait"); err != nil {
			t.Fatal(err)
		}
		cmd := &api.SwitchCommand{}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd); err != nil {
			t.Fatal(err)
		}
		cmd.Status = api.SwitchCommandStatus{RequestID: cmd.Spec.Request.ID, Command: api.SwitchCommandReboot, Phase: phase}
		if err := c.Status().Update(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		return cmd.Spec.Request.ID
	}
	id := setStatus(api.SwitchCommandRunning)
	out, err = plugin(t.Context(), c, time.Now(), false, "cancel", "leaf")
	if !errors.Is(err, ErrAlreadyRunning) || strings.Contains(out, "removed") || !strings.Contains(err.Error(), id) {
		t.Fatalf("running: %q %v", out, err)
	}
	if r := pending(t, c); r == nil || r.ID != id {
		t.Fatalf("a running request was removed: %+v", r)
	}

	cmd := &api.SwitchCommand{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd); err != nil {
		t.Fatal(err)
	}
	cmd.Status.Phase = api.SwitchCommandSucceeded
	if err := c.Status().Update(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	out, err = plugin(t.Context(), c, time.Now(), false, "cancel", "leaf")
	if err != nil || !strings.Contains(out, "had already finished") || !strings.Contains(out, "nothing was cancelled") || pending(t, c) != nil {
		t.Fatalf("finished: %q %v", out, err)
	}
}

// A newline in a reported diff value cannot print a line of its own.
func TestDiffValueNewlineCannotForgeLines(t *testing.T) {
	rep, err := ParseDiff(`{"switchConfig":"leaf","generation":1,"appliedGeneration":1,"entries":[{"source":"VRF/a","state":"Drifted","desired":{"vni":"1"},"observed":{"vni":"2\nInSync   VRF/forged\n0 in sync, 0 drifted, 0 missing, 0 errors, 0 extra"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	PrintDiff(&out, rep)
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "InSync   VRF/forged") {
			t.Fatalf("a reported value printed a line of its own: %q", l)
		}
	}
}

// status.message cannot forge lines of kubectl sonic result's output: it is
// printed on one line, its newlines escaped. Only status.output prints
// lines of its own.
//
// Before, "[msg]" went through the escaping writer, which keeps newlines,
// and a message could print, for example, a "# request" header claiming that
// another request succeeded.
func TestResultMessageCannotForgeLines(t *testing.T) {
	forged := "# request 20261213t000000-deadbeef Reboot: Succeeded Rebooted"
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded, Reason: "Completed",
			Message: "ok]\n" + forged + "\n[done", Output: "line 1\nline 2\n"}}
	out, err := plugin(t.Context(), fakeClient(t, leaf(), cmd), time.Now(), true, "result", "leaf")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(out, "\n") {
		if line == forged {
			t.Fatalf("status.message forged a line of kubectl sonic result's output:\n%s", out)
		}
	}
	if !strings.Contains(out, "line 1\nline 2\n") || !strings.Contains(out, `[ok]\n# request`) {
		t.Fatalf("output: %q", out)
	}
}

// The error of a failed request, which main prints as "error: ...", is one
// line: a newline in status.message cannot add a line that looks like the
// plugin's own.
func TestErrorMessageCannotForgeLines(t *testing.T) {
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandFailed, Reason: "CommandFailed",
			Message: "x\nrequest r2 removed from leaf before the switch started it; it never runs"}}
	_, err := plugin(t.Context(), fakeClient(t, leaf(), cmd), time.Now(), true, "result", "leaf")
	if err == nil {
		t.Fatal("no error")
	}
	for _, msg := range []string{err.Error(), EscapeLine(err.Error()), EscapeControl(err.Error())} {
		if strings.Contains(msg, "\n") {
			t.Fatalf("the error main prints carries a newline from status.message:\n%s", msg)
		}
	}
}

// Invisible format characters (Unicode category Cf: zero-width space and
// joiner, word joiner, byte order mark, soft hyphen) are escaped: they would
// make two different values print alike.
func TestInvisibleFormatCharactersAreEscaped(t *testing.T) {
	for _, r := range []rune{0x200b, 0x200c, 0x200d, 0x2060, 0xfeff, 0x00ad, 0x061c, 0x180e} {
		s := "leaf" + string(r)
		if EscapeControl(s) == s || EscapeLine(s) == s {
			t.Errorf("U+%04X is printed as is: %q", r, s)
		}
	}
	if got := EscapeLine("a\tb\nc\u200b"); got != `a\tb\nc\u200b` {
		t.Fatalf("EscapeLine: %q", got)
	}
}

// oneLine cuts on rune boundaries and between escapes: what it prints is
// valid UTF-8 and every escape is whole.
//
// Before, it cut at a byte offset after escaping, splitting a multi-byte
// rune (printed as \xNN garbage) or an escape.
func TestConditionMessageCutKeepsRunes(t *testing.T) {
	s := string(oneLine(strings.Repeat("é", 100), 120))
	if !strings.HasSuffix(s, "...") || !utf8.ValidString(s) || len(s) > 120 {
		t.Fatalf("oneLine split a rune: %q", s)
	}
	// "a" escapes to 1 byte, ESC to 4: a cut is whole only at a multiple
	// of 5, or one more.
	full := EscapeLine(strings.Repeat("a\x1b", 20))
	for n := 10; n < 40; n++ {
		s := string(oneLine(strings.Repeat("a\x1b", 20), n))
		body := strings.TrimSuffix(s, "...")
		if len(s) > n || !strings.HasPrefix(full, body) || len(body)%5 > 1 {
			t.Fatalf("n=%d: oneLine split an escape: %q", n, s)
		}
	}
	if got := oneLine("short", 120); got != "short" {
		t.Fatalf("%q", got)
	}
}

// Two different values never print alike on one line: a backslash is
// escaped too, so that the text \x1b does not print like an ESC byte, the
// text \n not like a newline, and the text \u202e not like the bidi
// control. An error escaped by a command is not escaped again.
//
// Before, a backslash was printed as it is.
func TestEscapeLineIsInjective(t *testing.T) {
	for _, p := range [][2]string{
		{"\x1b[31m", `\x1b[31m`},
		{"a\nb", `a\nb`},
		{"\u202e", `\u202e`},
		{"\U000e0100", `\U000e0100`},
		{"\U000e0100", "\ue010" + "0"},
		{`a\`, `a\\`},
	} {
		if EscapeLine(p[0]) == EscapeLine(p[1]) {
			t.Errorf("%q and %q both print as %q", p[0], p[1], EscapeLine(p[0]))
		}
	}
	if got := EscapeLine(`C:\dir` + "\x1b"); got != `C:\\dir\x1b` {
		t.Fatalf("EscapeLine: %q", got)
	}
	err := escapeError(errors.New(`bad \x1b` + "\x1b"))
	if got := ErrorLine(escapeError(err)); got != `bad \\x1b\x1b` {
		t.Fatalf("an escaped error was escaped again: %q", got)
	}
	// Multi-line output keeps its backslashes.
	if got := EscapeControl(`a\b` + "\n"); got != "a\\b\n" {
		t.Fatalf("EscapeControl: %q", got)
	}
}

// Characters that print as nothing or as a plain space are escaped, also
// outside category Cf, so that two different names do not print alike:
// Hangul fillers (Lo), the combining grapheme joiner and variation
// selectors (Mn), the braille pattern blank (So), and spaces other than the
// space itself (Zs). --raw keeps valid JSON for them.
//
// Before, only category Cf was escaped.
func TestInvisibleCharactersAreEscaped(t *testing.T) {
	for _, r := range []rune{'\u3164', '\u115f', '\u1160', '\uffa0', '\u034f', '\ufe0f', '\U000e0100', '\u2800', '\u00a0', '\u2002', '\u3000', '\u202f'} {
		s := "leaf" + string(r)
		if EscapeLine(s) == s || EscapeControl(s) == s {
			t.Errorf("U+%04X is printed as is: %q looks like %q", r, s, "leaf")
		}
		raw, _ := json.Marshal(map[string]string{"name": s})
		out, err := escapeJSON(raw)
		var back map[string]string
		if err != nil || json.Unmarshal(out, &back) != nil || back["name"] != s || strings.ContainsRune(string(out), r) {
			t.Errorf("U+%04X in --raw: %s %v", r, out, err)
		}
	}
	if s := "leaf one"; EscapeLine(s) != s {
		t.Fatalf("a space was escaped: %q", EscapeLine(s))
	}
}
