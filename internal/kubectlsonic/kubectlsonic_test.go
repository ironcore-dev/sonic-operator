// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

const ns = api.SwitchConfigNamespace

func fakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&api.SwitchCommand{}, &api.SwitchConfig{}, &api.Switch{}).Build()
}

func leaf() *api.Switch {
	return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "uid-leaf"}}
}

func TestRequestIDIsADNSLabel(t *testing.T) {
	id := NewRequestID(time.Date(2026, 12, 12, 15, 4, 5, 0, time.UTC))
	if !regexp.MustCompile(`^20261212t150405-[0-9a-f]{8}$`).MatchString(id) {
		t.Fatalf("%q", id)
	}
	if _, err := switchcommand.Validate(&api.SwitchCommandRequest{ID: id, Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatal(err)
	}
}

// Issue writes only the SwitchCommand: it creates it bound to the Switch,
// refuses a request the allowlist does not accept before writing anything,
// refuses a second request while one is pending, and never writes into a
// SwitchCommand of another Switch object.
func TestIssue(t *testing.T) {
	ctx := t.Context()
	c := fakeClient(t, leaf())
	if _, err := Issue(ctx, c, ns, "leaf", api.SwitchCommandRequest{ID: "r1", Command: "ShowVersion; reboot"}); !errors.Is(err, switchcommand.ErrInvalid) {
		t.Fatalf("invalid request: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "leaf"}, &api.SwitchCommand{}); err == nil {
		t.Fatal("an invalid request created the SwitchCommand")
	}
	cmd, err := Issue(ctx, c, ns, "leaf", api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowVersion})
	if err != nil {
		t.Fatal(err)
	}
	ref := metav1.GetControllerOf(cmd)
	if ref == nil || ref.UID != "uid-leaf" || ref.Kind != "Switch" || cmd.Labels[LabelSwitch] != "leaf" {
		t.Fatalf("SwitchCommand: %+v", cmd.ObjectMeta)
	}
	if _, err := Issue(ctx, c, ns, "leaf", api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowPorts}); !errors.Is(err, ErrPending) {
		t.Fatalf("second request: %v", err)
	}
	cmd.Status = api.SwitchCommandStatus{RequestID: "r1", Phase: api.SwitchCommandSucceeded}
	if err := c.Status().Update(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := Issue(ctx, c, ns, "leaf", api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowPorts}); err != nil {
		t.Fatalf("request after the first finished: %v", err)
	}
	if id, err := Cancel(ctx, c, ns, "leaf"); err != nil || id != "r2" {
		t.Fatalf("cancel: %q %v", id, err)
	}

	stale := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "spine", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "spine", UID: "old", Controller: ptr(true)}}}}
	c = fakeClient(t, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "spine", UID: "new"}}, stale)
	if _, err := Issue(ctx, c, ns, "spine", api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowVersion}); err == nil || !strings.Contains(err.Error(), "not controlled by the current Switch") {
		t.Fatalf("stale SwitchCommand: %v", err)
	}
}

func TestWaitTimesOut(t *testing.T) {
	c := fakeClient(t, leaf())
	if _, err := Issue(t.Context(), c, ns, "leaf", api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := Wait(t.Context(), c, ns, "leaf", "r1", 100*time.Millisecond, 10*time.Millisecond); !errors.Is(err, ErrWaitTimeout) {
		t.Fatalf("%v", err)
	}
}

func TestPrintDiff(t *testing.T) {
	rep := &switchcommand.DiffReport{SwitchConfig: "leaf", Generation: 3, AppliedGeneration: 3,
		Entries: []switchcommand.DiffEntry{
			{Source: "VRF/Vrf-a", State: switchcommand.DiffInSync, Desired: json.RawMessage(`{"name":"Vrf-a"}`)},
			{Source: "VRF/Vrf-b", State: switchcommand.DiffDrifted, Desired: json.RawMessage(`{"name":"Vrf-b","vni":10}`), Observed: json.RawMessage(`{"name":"Vrf-b","vni":20}`)},
			{Source: "VRF/Vrf-c", State: switchcommand.DiffMissing, Desired: json.RawMessage(`{"name":"Vrf-c"}`)},
		},
		ExtraClaims: []string{"VRF/old"},
	}
	var out bytes.Buffer
	PrintDiff(&out, rep)
	for _, want := range []string{"InSync   VRF/Vrf-a", "Drifted  VRF/Vrf-b", "    - vni: 20", "    + vni: 10", "Missing  VRF/Vrf-c", `    + name: "Vrf-c"`,
		"Extra    VRF/old", "1 in sync, 1 drifted, 1 missing, 0 errors, 1 extra"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), `name: "Vrf-b"`) {
		t.Fatalf("equal values shown:\n%s", out.String())
	}
	if rep.InSync() {
		t.Fatal("report in sync")
	}
}

// A report the switch cut at its output limit parses and is shown as a
// partial diff that is not in sync.
func TestPrintPartialDiff(t *testing.T) {
	rep, err := ParseDiff(`{"switchConfig":"leaf","generation":3,"appliedGeneration":3,"inSyncEntries":250,` +
		`"entries":[{"source":"VRF/Vrf-b","kind":"VRF","ownerID":"x","state":"Drifted","desired":{"vni":10},"observed":{"vni":20}}],` +
		`"truncated":true,"omittedEntries":40,"omittedExtraClaims":2}` + "\n")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	PrintDiff(&out, rep)
	for _, want := range []string{"Drifted  VRF/Vrf-b", "! partial diff", "40 more differing entries and 2 more extra claims are not shown",
		"250 in sync, 1 drifted, 0 missing, 0 errors, 2 extra, 40 differing not shown"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	if rep.InSync() {
		t.Fatal("a partial report is not in sync")
	}
}

func TestStatus(t *testing.T) {
	sw := leaf()
	sw.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse, Reason: "LeaseExpired"})
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", Generation: 4}, Status: api.SwitchConfigStatus{AppliedGeneration: 3, FailedGeneration: 4}}
	meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: "RolledBack", Message: "generation 4 rolled back"})
	orphan := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gone", Generation: 1}}
	c := fakeClient(t, sw, sc, orphan)
	var out bytes.Buffer
	if err := FleetStatus(t.Context(), c, ns, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "gone") || !strings.Contains(lines[1], "<no Switch>") {
		t.Fatalf("fleet:\n%s", out.String())
	}
	for _, want := range []string{"Switchlet", "False (LeaseExpired)", "False (RolledBack)"} {
		if !strings.Contains(lines[2], want) {
			t.Fatalf("missing %q in %q", want, lines[2])
		}
	}
	out.Reset()
	if err := SwitchStatus(t.Context(), c, ns, "leaf", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Applied / attempted / failed:", "3 / 0 / 4", "generation 4 rolled back", "SwitchletConnected"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	if err := SwitchStatus(t.Context(), c, ns, "nope", &out); err == nil {
		t.Fatal("status of an unknown switch")
	}
}

// plugin runs kubectl sonic against c and returns its output.
func plugin(ctx context.Context, c client.Client, now time.Time, terminal bool, args ...string) (string, error) {
	var out bytes.Buffer
	cmd := NewCommand(&Options{Client: c, Out: &out, PollInterval: 10 * time.Millisecond, Now: func() time.Time { return now }, Terminal: &terminal})
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func pending(t *testing.T, c client.Client) *api.SwitchCommandRequest {
	t.Helper()
	cmd := &api.SwitchCommand{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd); err != nil {
		t.Fatal(err)
	}
	return cmd.Spec.Request
}

// Every request carries its validity: issued now, and by default for
// switchcommand.DefaultValidity; --no-wait says until when the switch may
// start it.
func TestRequestValidity(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 4, 5, 600e6, time.UTC)
	c := fakeClient(t, leaf())
	out, err := plugin(t.Context(), c, now, false, "show", "leaf", "version", "--no-wait")
	if err != nil {
		t.Fatal(err)
	}
	r := pending(t, c)
	issued := now.Truncate(time.Second)
	if r == nil || !r.IssuedAt.Equal(&metav1.Time{Time: issued}) || !r.NotAfter.Time.Equal(issued.Add(switchcommand.DefaultValidity)) {
		t.Fatalf("request: %+v", r)
	}
	if !strings.Contains(out, "starts it only until 2026-12-12T15:09:05Z") {
		t.Fatalf("--no-wait output: %q", out)
	}
	if _, err := Cancel(t.Context(), c, ns, "leaf"); err != nil {
		t.Fatal(err)
	}
	if _, err := plugin(t.Context(), c, now, false, "reboot", "leaf", "--yes", "--no-wait", "--valid-for", "2m"); err != nil {
		t.Fatal(err)
	}
	if r := pending(t, c); r.Command != api.SwitchCommandReboot || r.NotAfter.Sub(r.IssuedAt.Time) != 2*time.Minute {
		t.Fatalf("reboot: %+v", r)
	}
	for _, v := range []string{"0s", "2h"} {
		if _, err := plugin(t.Context(), c, now, false, "reboot", "leaf", "--yes", "--valid-for", v); err == nil || !strings.Contains(err.Error(), "--valid-for") {
			t.Fatalf("--valid-for %s: %v", v, err)
		}
	}
}

// A request the plugin gives up waiting for, or whose wait is interrupted,
// is removed unless the switch already started it: it must not run later at
// a time nobody planned.
func TestGivenUpRequestIsWithdrawn(t *testing.T) {
	c := fakeClient(t, leaf())
	_, err := plugin(t.Context(), c, time.Now(), false, "reboot", "leaf", "--yes", "--wait", "100ms")
	if !errors.Is(err, ErrWaitTimeout) || !strings.Contains(err.Error(), "giving up") || !strings.Contains(err.Error(), "was removed before the switch started it") {
		t.Fatalf("timeout: %v", err)
	}
	if r := pending(t, c); r != nil {
		t.Fatalf("request left behind: %+v", r)
	}

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = plugin(ctx, c, time.Now(), false, "reboot", "leaf", "--yes")
	if err == nil || !strings.Contains(err.Error(), "interrupted") || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("interrupt: %v", err)
	}
	if r := pending(t, c); r != nil {
		t.Fatalf("request left behind: %+v", r)
	}

	// Started by the switch: left alone.
	if _, err := plugin(t.Context(), c, time.Now(), false, "show", "leaf", "version", "--no-wait"); err != nil {
		t.Fatal(err)
	}
	cmd := &api.SwitchCommand{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, cmd); err != nil {
		t.Fatal(err)
	}
	id := cmd.Spec.Request.ID
	cmd.Status = api.SwitchCommandStatus{RequestID: id, Phase: api.SwitchCommandRunning}
	if err := c.Status().Update(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	if w, err := Withdraw(t.Context(), c, ns, "leaf", id); err != nil || w != AlreadyStarted {
		t.Fatalf("withdraw a started request: %v %v", w, err)
	}
	if w, err := Withdraw(t.Context(), c, ns, "leaf", "another"); err != nil || w != Gone {
		t.Fatalf("withdraw another request: %v %v", w, err)
	}
	if r := pending(t, c); r == nil || r.ID != id {
		t.Fatalf("request: %+v", r)
	}
}

// What the switch reports cannot drive the terminal: control characters in
// the output are escaped on a terminal, in the message always.
func TestControlCharactersAreEscaped(t *testing.T) {
	if got := EscapeControl("a\x1b[2Jb\r\n\tc\u009b\u202e"); got != `a\x1b[2Jb\x0d`+"\n\t"+`c\u009b\u202e` {
		t.Fatalf("%q", got)
	}
	sw := leaf()
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandFailed, Reason: "CommandFailed",
			Message: "bad\x1b]0;owned\x07", Output: "out\x1b[31mred\n"}}
	c := fakeClient(t, sw, cmd)
	out, err := plugin(t.Context(), c, time.Now(), true, "result", "leaf")
	if strings.ContainsRune(out, 0x1b) || !strings.Contains(out, `out\x1b[31mred`) || err == nil || strings.ContainsRune(err.Error(), 0x1b) || !strings.Contains(err.Error(), `bad\x1b]0;owned\x07`) {
		t.Fatalf("terminal: %q %v", out, err)
	}
	out, _ = plugin(t.Context(), c, time.Now(), false, "result", "leaf")
	if !strings.Contains(out, "out\x1b[31mred") {
		t.Fatalf("not a terminal: the output is passed on as it is: %q", out)
	}
}

// diff exits with 2 (any error but ErrDifferences) when the switch could not
// compare an entry, and with 1 when it differs.
func TestDiffResult(t *testing.T) {
	inSync := &switchcommand.DiffReport{InSyncEntries: 3}
	drifted := &switchcommand.DiffReport{Entries: []switchcommand.DiffEntry{{State: switchcommand.DiffDrifted}}}
	unread := &switchcommand.DiffReport{Entries: []switchcommand.DiffEntry{{State: switchcommand.DiffDrifted}, {State: switchcommand.DiffError}}}
	untranslated := &switchcommand.DiffReport{NotTranslated: "bad"}
	if err := DiffResult(inSync); err != nil {
		t.Fatal(err)
	}
	if err := DiffResult(drifted); !errors.Is(err, ErrDifferences) {
		t.Fatal(err)
	}
	for _, rep := range []*switchcommand.DiffReport{unread, untranslated} {
		if err := DiffResult(rep); !errors.Is(err, ErrDiffIncomplete) || errors.Is(err, ErrDifferences) {
			t.Fatalf("%+v: %v", rep, err)
		}
	}
}
