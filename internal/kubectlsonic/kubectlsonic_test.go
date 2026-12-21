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
	// managedFields are returned: the plugin reads the time kube-apiserver
	// recorded for a status write from them (see statusWrittenAt).
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&api.SwitchCommand{}, &api.SwitchConfig{}, &api.Switch{}).
		WithReturnManagedFields().Build()
}

// statusWrite is the managedFields entry kube-apiserver records for a write
// of a SwitchCommand's status at t, on its clock.
func statusWrite(t time.Time) []metav1.ManagedFieldsEntry {
	at := metav1.NewTime(t)
	return []metav1.ManagedFieldsEntry{{Manager: "sonic-switchlet", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status",
		APIVersion: api.GroupVersion.String(), Time: &at, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:status":{"f:requestID":{}}}`)}}}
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
	if res, err := Cancel(ctx, c, ns, "leaf"); err != nil || res.ID != "r2" || !res.Removed || res.Phase != "" {
		t.Fatalf("cancel: %+v %v", res, err)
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

// A paused Switch is shown as paused in the fleet and in its own status.
func TestStatusShowsPause(t *testing.T) {
	sw := leaf()
	sw.Spec.Paused, sw.Spec.PauseReason = true, "CHG-42"
	sw.Status.State = api.SwitchStateReady
	c := fakeClient(t, sw)
	var out bytes.Buffer
	if err := FleetStatus(t.Context(), c, ns, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Ready,Paused") {
		t.Fatalf("fleet does not show the pause:\n%s", out.String())
	}
	out.Reset()
	if err := SwitchStatus(t.Context(), c, ns, "leaf", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Paused:", "CHG-42", "spec.paused to false"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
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
	if !errors.Is(err, ErrWaitTimeout) || !strings.Contains(err.Error(), "giving up") || !strings.Contains(err.Error(), "was removed before the switch reported starting it") {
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
	sw := leaf()
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf"},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandFailed, Reason: "CommandFailed",
			Message: "bad\x1b]0;owned\x07", Output: "out\x1b[31mred\n"}}
	c := fakeClient(t, sw, cmd)
	out, err := plugin(t.Context(), c, time.Now(), true, "result", "leaf")
	if strings.ContainsRune(out, 0x1b) || !strings.Contains(out, `out\x1b[31mred`) || err == nil || strings.ContainsRune(err.Error(), 0x1b) || !strings.Contains(err.Error(), `bad\x1b]0;owned\x07`) {
		t.Fatalf("terminal: %q %v", out, err)
	}
	// Not a terminal: escaped too, unless --raw-output asks for the output
	// as the switch reported it.
	out, _ = plugin(t.Context(), c, time.Now(), false, "result", "leaf")
	if strings.ContainsRune(out, 0x1b) || !strings.Contains(out, `out\x1b[31mred`) {
		t.Fatalf("not a terminal, without --raw-output: %q", out)
	}
	out, _ = plugin(t.Context(), c, time.Now(), false, "result", "leaf", "--raw-output")
	if !strings.Contains(out, "out\x1b[31mred") {
		t.Fatalf("not a terminal, --raw-output: the output is passed on as it is: %q", out)
	}
	out, _ = plugin(t.Context(), c, time.Now(), true, "result", "leaf", "--raw-output")
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("a terminal, --raw-output: %q", out)
	}
}

// Values from the cluster cannot add a column or a row to a table: tab,
// newline and the other characters tabwriter acts on are escaped in every
// cell of kubectl sonic status, before tabwriter sees them.
func TestStatusCellsCannotShiftColumns(t *testing.T) {
	sw := leaf()
	sw.Status.State = api.SwitchState("Ready\tFAKE\tFAKE")
	sw.Status.SKU = "sku\nForged: row"
	sw.Status.Conditions = []metav1.Condition{{Type: "Ready\tX", Status: metav1.ConditionTrue, Reason: "R\v\f\r\xffY", Message: "m"}}
	other := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "spine", UID: "uid-spine"}}
	other.Status.State = api.SwitchState("Ready\nfake-switch\tReady\tPush")
	c := fakeClient(t, sw, other)
	out, err := plugin(t.Context(), c, time.Now(), true, "status")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 || strings.Contains(out, "\t") {
		t.Fatalf("rows: %q", out)
	}
	for _, l := range lines[1:] {
		if f := strings.Fields(l); len(f) != 9 {
			t.Fatalf("a value from the cluster shifted the columns: %q", l)
		}
	}
	if !strings.Contains(lines[1], `Ready\tFAKE\tFAKE`) {
		t.Fatalf("the state is not shown escaped: %q", lines[1])
	}
	out, err = plugin(t.Context(), c, time.Now(), true, "status", "leaf")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\t") || strings.Contains(out, "\nForged: row") || strings.ContainsAny(out, "\v\f\r") || strings.Contains(out, "\xff") {
		t.Fatalf("switch status: %q", out)
	}
	if !strings.Contains(out, `sku\nForged: row`) || !strings.Contains(out, `Ready\tX`) {
		t.Fatalf("switch status does not show the values escaped: %q", out)
	}
}

// A request the switch started and never reports (the switch did not come
// back after a reboot, it gave up the result, the Switch is gone) has a way
// out: cancel refuses it truthfully and says how and when it can be
// abandoned; issue says the same; cancel --abandon refuses before the
// request is overdue, and after that removes it without claiming to stop
// it, records that in an annotation, and a new request with a new id can be
// issued. A request the switch has not started is pointed to plain cancel.
func TestStuckRunningRequestHasAWayOut(t *testing.T) {
	started := time.Now().Add(-time.Minute).Truncate(time.Second)
	start := metav1.NewTime(started)
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", ManagedFields: statusWrite(started),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: ptr(true)}}},
		Spec:   api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandReboot, TimeoutSeconds: 30}},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandReboot, Phase: api.SwitchCommandRunning, StartTime: &start}}
	c := fakeClient(t, leaf(), cmd)
	due := started.Add(30*time.Second + switchcommand.RunningGrace).UTC().Format(time.RFC3339)

	_, cerr := plugin(t.Context(), c, time.Now(), true, "cancel", "leaf")
	_, ierr := Issue(t.Context(), c, ns, "leaf", api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowVersion})
	if !errors.Is(cerr, ErrAlreadyRunning) || !errors.Is(ierr, ErrPending) {
		t.Fatalf("cancel: %v\nissue: %v", cerr, ierr)
	}
	for _, err := range []error{cerr, ierr} {
		if !strings.Contains(err.Error(), "kubectl sonic cancel leaf --abandon") || !strings.Contains(err.Error(), due) || !strings.Contains(err.Error(), "without stopping it") {
			t.Fatalf("no way out offered: %v", err)
		}
	}
	if !strings.Contains(ierr.Error(), "wait for its result") || strings.Contains(ierr.Error(), "kubectl sonic cancel leaf removes it") {
		t.Fatalf("issue points to a command that refuses: %v", ierr)
	}

	// Not overdue: refused, left in place.
	out, err := plugin(t.Context(), c, time.Now(), true, "cancel", "leaf", "--abandon")
	if !errors.Is(err, ErrNotOverdue) || !strings.Contains(err.Error(), due) || pending(t, c) == nil {
		t.Fatalf("abandon before due: %q %v", out, err)
	}
	// Overdue: removed with a warning and recorded.
	later := started.Add(30*time.Second + switchcommand.RunningGrace + time.Second)
	out, err = plugin(t.Context(), c, later, true, "cancel", "leaf", "--abandon")
	if err != nil || !strings.Contains(out, "WARNING") || !strings.Contains(out, "NOT stopped") || !strings.Contains(out, "may have run") || pending(t, c) != nil {
		t.Fatalf("abandon after due: %q %v", out, err)
	}
	got := &api.SwitchCommand{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: "leaf"}, got); err != nil {
		t.Fatal(err)
	}
	if a := got.Annotations[AnnotationAbandoned]; !strings.HasPrefix(a, "r1 Reboot Running since ") || !strings.Contains(a, "abandoned at "+later.UTC().Format(time.RFC3339)) {
		t.Fatalf("annotation: %q", a)
	}
	if got.Status.RequestID != "r1" || got.Status.Phase != api.SwitchCommandRunning {
		t.Fatalf("abandon wrote status: %+v", got.Status)
	}
	out, err = plugin(t.Context(), c, time.Now(), true, "status")
	if err != nil || !strings.Contains(out, "Reboot Running (marked abandoned by annotation)") {
		t.Fatalf("status after abandon: %q %v", out, err)
	}
	out, err = plugin(t.Context(), c, time.Now(), true, "status", "leaf")
	if err != nil || !strings.Contains(out, "Abandoned request (annotation, a claim):") {
		t.Fatalf("status leaf after abandon: %q %v", out, err)
	}
	// A new request with a new id can be issued now.
	if _, err := Issue(t.Context(), c, ns, "leaf", api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatalf("issue after abandon: %v", err)
	}
	// A request the switch has not started: issue points to plain cancel.
	_, ierr = Issue(t.Context(), c, ns, "leaf", api.SwitchCommandRequest{ID: "r3", Command: api.SwitchCommandShowVersion})
	if !errors.Is(ierr, ErrPending) || !strings.Contains(ierr.Error(), "has not reported starting it: kubectl sonic cancel leaf removes it") || strings.Contains(ierr.Error(), "never runs") {
		t.Fatalf("not started: %v", ierr)
	}
	// Abandon of a request the switch has not started is a plain cancel.
	out, err = plugin(t.Context(), c, time.Now(), true, "cancel", "leaf", "--abandon")
	if err != nil || !strings.Contains(out, "before the switch reported starting it; the switch does not start it now") {
		t.Fatalf("abandon of a request not started: %q %v", out, err)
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

// --abandon counts from a time kube-apiserver set (the managedFields time of
// the status write that started the request), against kube-apiserver's
// clock, never from status.startTime, which is the switch's clock. A switch
// whose clock is hours behind (common right after a boot) does not make a
// request that started a second ago look overdue; one whose clock is ahead
// does not hold it up. A status without such a time is not abandoned.
//
// Before, status.startTime was compared with the plugin's own clock.
func TestAbandonDoesNotUseSwitchClock(t *testing.T) {
	realStart := time.Now().Truncate(time.Second)
	owner := []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: ptr(true)}}
	req := &api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowBGPSummary, TimeoutSeconds: 300}
	due := switchcommand.ReportDue(req, realStart)
	for _, skew := range []time.Duration{-6 * time.Hour, 6 * time.Hour} {
		switchClock := metav1.NewTime(realStart.Add(skew))
		cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", OwnerReferences: owner, ManagedFields: statusWrite(realStart)},
			Spec:   api.SwitchCommandSpec{Request: req.DeepCopy()},
			Status: api.SwitchCommandStatus{RequestID: "r1", Command: req.Command, Phase: api.SwitchCommandRunning, StartTime: &switchClock}}
		c := fakeClient(t, leaf(), cmd)
		res, err := Abandon(t.Context(), c, ns, "leaf", realStart.Add(time.Second))
		if !errors.Is(err, ErrNotOverdue) || res.Abandoned || pending(t, c) == nil {
			t.Fatalf("skew %s: a request started a second ago was abandoned: %+v %v", skew, res, err)
		}
		res, err = Abandon(t.Context(), c, ns, "leaf", due.Add(time.Second))
		if err != nil || !res.Abandoned || res.StartedAt == nil || !res.StartedAt.Equal(realStart) {
			t.Fatalf("skew %s: an overdue request was not abandoned: %+v %v", skew, res, err)
		}
	}
	// No time recorded by kube-apiserver: refused, whatever startTime says.
	old := metav1.NewTime(realStart.Add(-48 * time.Hour))
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf", OwnerReferences: owner},
		Spec:   api.SwitchCommandSpec{Request: req.DeepCopy()},
		Status: api.SwitchCommandStatus{RequestID: "r1", Command: req.Command, Phase: api.SwitchCommandRunning, StartTime: &old}}
	c := fakeClient(t, leaf(), cmd)
	if res, err := Abandon(t.Context(), c, ns, "leaf", realStart.Add(48*time.Hour)); !errors.Is(err, ErrNotOverdue) || res.Abandoned || !strings.Contains(err.Error(), "recorded no time") {
		t.Fatalf("without a time from kube-apiserver: %+v %v", res, err)
	}
}

// A request status does not show as started is not claimed to never run:
// the switch may have started it and dropped its late result because
// someone wrote another request's status in between.
func TestPendingHintDoesNotClaimNeverRun(t *testing.T) {
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "leaf",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: "uid-leaf", Controller: ptr(true)}}},
		Spec:   api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "ran-late", Command: api.SwitchCommandShowInterfaces}},
		Status: api.SwitchCommandStatus{RequestID: "other", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded}}
	c := fakeClient(t, leaf(), cmd)
	_, err := Issue(t.Context(), c, ns, "leaf", api.SwitchCommandRequest{ID: "next", Command: api.SwitchCommandShowVersion})
	if !errors.Is(err, ErrPending) || strings.Contains(err.Error(), "never") || strings.Contains(err.Error(), "has not started it") {
		t.Fatalf("issue: %v", err)
	}
	out, err := plugin(t.Context(), c, time.Now(), true, "status", "leaf")
	if err != nil || strings.Contains(out, "not started by the switch") || !strings.Contains(out, "not reported as started by the switch") {
		t.Fatalf("status: %q %v", out, err)
	}
}
