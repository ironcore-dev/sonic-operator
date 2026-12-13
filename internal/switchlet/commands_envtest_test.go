// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// fakeCommander records what runs and how many requests run at once.
type fakeCommander struct {
	mu        sync.Mutex
	ran       []string
	active    int
	maxActive int
	output    map[api.SwitchCommandName]string
	block     map[api.SwitchCommandName]time.Duration
	denied    map[api.SwitchCommandName]bool
	// boot is the switch's boot ID; empty reads as an error.
	boot string
}

func (f *fakeCommander) BootID() (string, error) {
	if f.boot == "" {
		return "", errors.New("no boot ID")
	}
	return f.boot, nil
}

func (f *fakeCommander) Permits(d switchcommand.Definition) error {
	if f.denied[d.Name] {
		return fmt.Errorf("%w: %s", switchcommand.ErrOutsideWriteCeiling, d.Name)
	}
	return nil
}

func (f *fakeCommander) Run(ctx context.Context, req api.SwitchCommandRequest, out io.Writer) error {
	f.mu.Lock()
	f.ran = append(f.ran, req.ID)
	f.active++
	f.maxActive = max(f.maxActive, f.active)
	wait := f.block[req.Command]
	text := f.output[req.Command]
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.active--; f.mu.Unlock() }()
	if wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	_, err := io.WriteString(out, text)
	return err
}

func (f *fakeCommander) Observe(context.Context, agent.SwitchConfigEntry) (*agent.NetworkResult, error) {
	return &agent.NetworkResult{}, nil
}

func (f *fakeCommander) runs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ran...)
}

// commandEnv starts kube-apiserver and returns an admin client and a
// function that builds a switchlet for switch leaf of the Switch with UID
// switchUID. The switchlet's identity is a cluster admin: RBAC is tested
// with the real per-switch Role in the agent's tests.
type commandEnv struct {
	t     *testing.T
	env   *envtest.Environment
	cfg   *rest.Config
	admin client.Client
	ep    Endpoint
	creds *Credentials
	user  string
	// record is the switch's record directory: it outlives the switchlets
	// a test starts, as it outlives restarts and reboots on a switch.
	record string
}

const switchUID = types.UID("0b6c1d1e-0000-4000-8000-000000000001")

func newCommandEnv(t *testing.T) *commandEnv {
	t.Helper()
	assets := envtestAssets()
	if assets == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = api.AddToScheme(s)
	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}}); err != nil {
		t.Fatal(err)
	}
	username := api.SwitchIdentityUsername("leaf", switchUID, 1)
	user, err := env.AddUser(envtest.User{Name: username, Groups: []string{"system:masters"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	uc := user.Config()
	dir := filepath.Join(privateTempDir(t), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.pem"), append(append([]byte{}, uc.KeyData...), uc.CertData...), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(uc.CAData)
	// The switch's record exists, as it does from the switchlet's first
	// start on, since long enough: a new record refuses Reboots issued
	// before it plus freshRecordMargin.
	record := filepath.Join(privateTempDir(t), "commands")
	initRecordSince(t, record, time.Now().Add(-24*time.Hour))
	return &commandEnv{t: t, env: env, cfg: cfg, admin: admin, ep: Endpoint{Server: uc.Host, CA: pool}, creds: creds, user: username,
		record: record}
}

// credentialsOf returns the credentials of a new user without any
// permission.
func (e *commandEnv) credentialsOf(name string) *Credentials {
	e.t.Helper()
	user, err := e.env.AddUser(envtest.User{Name: name}, e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	uc := user.Config()
	dir := filepath.Join(e.t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.pem"), append(append([]byte{}, uc.KeyData...), uc.CertData...), 0o600); err != nil {
		e.t.Fatal(err)
	}
	creds, err := OpenCredentials(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return creds
}

// start runs the command loop of a new switchlet until the test ends or
// the returned stop is called.
func (e *commandEnv) start(c Commander) (stop func()) {
	e.t.Helper()
	_, stop = e.startWith(c, nopApplier{})
	return stop
}

// startWith is start with an Applier; it also returns the switchlet.
func (e *commandEnv) startWith(c Commander, a Applier) (sl *Switchlet, stop func()) {
	e.t.Helper()
	return e.startConfig(c, a, nil)
}

// startConfig is startWith with a change to the switchlet's Config.
func (e *commandEnv) startConfig(c Commander, a Applier, mod func(*Config)) (sl *Switchlet, stop func()) {
	e.t.Helper()
	return e.startPrepared(c, a, mod, nil)
}

// startPrepared is startConfig with a change to the switchlet before its
// command loop starts.
func (e *commandEnv) startPrepared(c Commander, a Applier, mod func(*Config), pre func(*Switchlet)) (sl *Switchlet, stop func()) {
	e.t.Helper()
	cfg := Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, Commander: c,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, MaxCommandOutput: 16, CommandRecordDir: e.record, Logf: e.t.Logf,
		Elapsed: aDayUp}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	if pre != nil {
		pre(s)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.runCommands(ctx) }()
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	e.t.Cleanup(stop)
	return s, stop
}

func owner(uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "leaf", UID: uid, Controller: ptrTo(true)}}
}

func ptrTo[T any](v T) *T { return &v }

func (e *commandEnv) get() *api.SwitchCommand {
	e.t.Helper()
	c := &api.SwitchCommand{}
	if err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// issue sets the pending request.
func (e *commandEnv) issue(r api.SwitchCommandRequest) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		c := e.get()
		c.Spec.Request = &r
		return e.admin.Update(e.t.Context(), c)
	})
}

func (e *commandEnv) waitFor(id string) api.SwitchCommandStatus {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		c := e.get()
		if c.Status.RequestID == id && api.SwitchCommandTerminal(c.Status.Phase) {
			return c.Status
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("request %s not finished: %+v", id, c.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The switchlet runs one request at a time, each at most once, cuts its
// output at the limit, enforces its timeout, and refuses requests outside
// the write ceiling or from a SwitchCommand of another Switch object. A
// request that was running when the switchlet stopped is not run again.
// kube-apiserver refuses a second request while one is pending, and any
// change to a request.
func TestSwitchCommandRequests(t *testing.T) {
	e := newCommandEnv(t)
	ctx := t.Context()
	fc := &fakeCommander{
		output: map[api.SwitchCommandName]string{api.SwitchCommandShowVersion: "SONiC 202511\n", api.SwitchCommandShowPorts: strings.Repeat("p", 100)},
		block:  map[api.SwitchCommandName]time.Duration{api.SwitchCommandShowInterfaces: time.Second, api.SwitchCommandShowBGPSummary: time.Hour},
		denied: map[api.SwitchCommandName]bool{api.SwitchCommandReboot: true},
	}
	stop := e.start(fc)
	cmd := &api.SwitchCommand{
		ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec:       api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowVersion}},
	}
	if err := e.admin.Create(ctx, cmd); err != nil {
		t.Fatal(err)
	}

	// 1. Runs and reports.
	st := e.waitFor("r1")
	if st.Phase != api.SwitchCommandSucceeded || st.Reason != api.SwitchCommandReasonCompleted || st.Output != "SONiC 202511\n" || st.OutputTruncated ||
		st.ExecutedBy != e.user || st.StartTime == nil || st.CompletionTime == nil || st.Command != api.SwitchCommandShowVersion {
		t.Fatalf("r1: %+v", st)
	}
	if c := e.get(); c.Spec.Request.TimeoutSeconds != 30 {
		t.Fatalf("default timeout: %+v", c.Spec.Request)
	}

	// 2. The output is cut at the limit and its full size reported.
	if err := e.issue(api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowPorts}); err != nil {
		t.Fatal(err)
	}
	st = e.waitFor("r2")
	if st.Phase != api.SwitchCommandSucceeded || len(st.Output) != 16 || !st.OutputTruncated || st.OutputBytes != 100 {
		t.Fatalf("r2: %+v", st)
	}

	// 3. While r3 runs, kube-apiserver refuses another request and any
	// change to r3.
	if err := e.issue(api.SwitchCommandRequest{ID: "r3", Command: api.SwitchCommandShowInterfaces}); err != nil {
		t.Fatal(err)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "r4", Command: api.SwitchCommandShowVersion}); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "has not finished") {
		t.Fatalf("second request while r3 is pending: %v", err)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "r3", Command: api.SwitchCommandReboot}); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("changed r3: %v", err)
	}
	if st = e.waitFor("r3"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("r3: %+v", st)
	}

	// 4. The timeout ends a command that does not finish.
	if err := e.issue(api.SwitchCommandRequest{ID: "r5", Command: api.SwitchCommandShowBGPSummary, TimeoutSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if st = e.waitFor("r5"); st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonTimeout {
		t.Fatalf("r5: %+v", st)
	}

	// 5. A reboot outside the write ceiling is refused and never runs.
	if err := e.issue(valid(api.SwitchCommandRequest{ID: "r6", Command: api.SwitchCommandReboot})); err != nil {
		t.Fatal(err)
	}
	if st = e.waitFor("r6"); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonOutsideWriteCeiling || st.StartTime == nil {
		t.Fatalf("r6: %+v", st)
	}

	// 6. Every request ran once, one at a time; r6 did not run.
	if got := fc.runs(); strings.Join(got, ",") != "r1,r2,r3,r5" {
		t.Fatalf("runs: %v", got)
	}
	if fc.maxActive != 1 {
		t.Fatalf("%d requests ran at once", fc.maxActive)
	}

	// 7. A request found running after a restart is not run again.
	stop()
	c := e.get()
	c.Spec.Request = &api.SwitchCommandRequest{ID: "r7", Command: api.SwitchCommandShowVersion}
	if err := e.admin.Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	c = e.get()
	now := metav1.Now()
	c.Status = api.SwitchCommandStatus{RequestID: "r7", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandRunning, StartTime: &now}
	if err := e.admin.Status().Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{}
	stop = e.start(fc2)
	if st = e.waitFor("r7"); st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted {
		t.Fatalf("r7: %+v", st)
	}

	// 8. A SwitchCommand of another Switch object of the same name, or of
	// none, is not served.
	for i, refs := range [][]metav1.OwnerReference{owner("an-earlier-switch-uid"), nil} {
		if err := e.admin.Delete(ctx, e.get()); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("r8-%d", i)
		if err := e.admin.Create(ctx, &api.SwitchCommand{
			ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: refs},
			Spec:       api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: id, Command: api.SwitchCommandShowVersion}},
		}); err != nil {
			t.Fatal(err)
		}
		if st = e.waitFor(id); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonNotForThisSwitch {
			t.Fatalf("%s: %+v", id, st)
		}
	}
	stop()
	if got := fc2.runs(); len(got) != 0 {
		t.Fatalf("ran after restart: %v", got)
	}
}

// setRunning makes request r look as if a switchlet started it at start in
// boot bootID and then stopped.
func (e *commandEnv) setRunning(r api.SwitchCommandRequest, start time.Time, bootID string) {
	e.t.Helper()
	if err := e.issue(r); err != nil {
		e.t.Fatal(err)
	}
	c := e.get()
	st := metav1.NewTime(start)
	c.Status = api.SwitchCommandStatus{RequestID: r.ID, Command: r.Command, Phase: api.SwitchCommandRunning, StartTime: &st, BootID: bootID}
	if err := e.admin.Status().Update(e.t.Context(), c); err != nil {
		e.t.Fatal(err)
	}
}

// valid gives r a validity around now.
func valid(r api.SwitchCommandRequest) api.SwitchCommandRequest {
	now := time.Now()
	r.IssuedAt, r.NotAfter = ptrTo(metav1.NewTime(now.Add(-time.Second))), ptrTo(metav1.NewTime(now.Add(5*time.Minute)))
	return r
}

// A Reboot found running after a restart of the switchlet is reported as
// succeeded when the switch runs in another boot than the one the switch's
// record holds for it, and as interrupted without that evidence, whatever
// the wall clock and status.bootID say. It is never run again.
//
// Before, case b1 had no record entry and relied on status.bootID; the
// record entry is written before every reboot, so a Reboot without one never
// ran (see TestRebootWithoutRecordEntryIsNotReportedRebooted).
func TestRebootFoundRunningAfterRestart(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	const bootA, bootB = "6f1c3c1e-0000-4000-8000-00000000000a", "6f1c3c1e-0000-4000-8000-00000000000b"
	for _, tc := range []struct {
		id  string
		cmd api.SwitchCommandName
		// recorded is the boot ID of the switch's record entry; noEntry
		// leaves the request out of the record.
		recorded string
		noEntry  bool
		boot     string
		phase    api.SwitchCommandPhase
		want     string
		message  string
	}{
		// The switch runs in another boot than the recorded one: the reboot
		// happened.
		{id: "b1", cmd: api.SwitchCommandReboot, recorded: bootA, boot: bootB, phase: api.SwitchCommandSucceeded, want: api.SwitchCommandReasonRebooted, message: "runs in boot " + bootB},
		// No record entry: the switch never started the reboot, whatever
		// status.bootID says.
		{id: "b1-unrecorded", cmd: api.SwitchCommandReboot, noEntry: true, boot: bootB, phase: api.SwitchCommandFailed, want: api.SwitchCommandReasonInterrupted, message: "never started it"},
		// The same boot: only the switchlet restarted, even if a step of
		// the wall clock moved the boot time after the start time.
		{id: "b2", cmd: api.SwitchCommandReboot, recorded: bootA, boot: bootA, phase: api.SwitchCommandFailed, want: api.SwitchCommandReasonInterrupted},
		// No boot ID was recorded: no evidence.
		{id: "b3", cmd: api.SwitchCommandReboot, recorded: "", boot: bootB, phase: api.SwitchCommandFailed, want: api.SwitchCommandReasonInterrupted},
		// The boot ID cannot be read: no evidence.
		{id: "b4", cmd: api.SwitchCommandReboot, recorded: bootA, boot: "", phase: api.SwitchCommandFailed, want: api.SwitchCommandReasonInterrupted},
		// Another command is interrupted whatever the boot.
		{id: "b5", cmd: api.SwitchCommandShowVersion, recorded: bootA, boot: bootB, phase: api.SwitchCommandFailed, want: api.SwitchCommandReasonInterrupted},
	} {
		r := valid(api.SwitchCommandRequest{ID: tc.id, Command: tc.cmd})
		if tc.cmd == api.SwitchCommandReboot && !tc.noEntry {
			if err := newExecutedRecord(e.record).Add(entryFor(&r, "", tc.recorded, start), start); err != nil {
				t.Fatal(err)
			}
		}
		// status.bootID always claims bootA: it is not evidence.
		e.setRunning(r, start, bootA)
		fc := &fakeCommander{boot: tc.boot}
		stop := e.start(fc)
		st := e.waitFor(tc.id)
		stop()
		if st.Phase != tc.phase || st.Reason != tc.want || st.StartTime == nil || !st.StartTime.Time.Equal(start) {
			t.Fatalf("%s: %+v", tc.id, st)
		}
		if !strings.Contains(st.Message, tc.message) {
			t.Fatalf("%s: message %q", tc.id, st.Message)
		}
		if got := fc.runs(); len(got) != 0 {
			t.Fatalf("%s ran again: %v", tc.id, got)
		}
	}
}

// A Reboot the switch never started (no entry in its record, the record
// usable) but whose status says Running with another boot ID -- a stop of
// the switchlet between the Running write and the record followed by any
// reboot, or a status written by someone else -- is not reported as
// Rebooted: the record proves it never ran. The id is recorded then, so it
// never runs later either. A record that cannot be read does not report a
// reboot either.
func TestRebootWithoutRecordEntryIsNotReportedRebooted(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	// A usable record without the request.
	now := time.Now()
	if err := newExecutedRecord(e.record).Add(executedEntry{ID: "other"}, now); err != nil {
		t.Fatal(err)
	}
	r := valid(api.SwitchCommandRequest{ID: "never-ran", Command: api.SwitchCommandReboot})
	e.setRunning(r, now.Add(-time.Minute), "boot-a")
	fc := &fakeCommander{boot: "boot-b"}
	stop := e.start(fc)
	st := e.waitFor("never-ran")
	stop()
	if st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted || !strings.Contains(st.Message, "never started it") || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot absent from the switch's record: runs %v, %s/%s: %s", fc.runs(), st.Phase, st.Reason, st.Message)
	}
	if ran, err := newExecutedRecord(e.record).Lookup("never-ran"); err != nil || ran == nil {
		t.Fatalf("the id was not recorded: %+v %v", ran, err)
	}

	// A record that cannot be read: no claim either way.
	corrupt := filepath.Join(privateTempDir(t), "corrupt")
	if err := os.Mkdir(corrupt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, executedRecordFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := valid(api.SwitchCommandRequest{ID: "unknown", Command: api.SwitchCommandReboot})
	e.setRunning(r2, now.Add(-time.Minute), "boot-a")
	fc2 := &fakeCommander{boot: "boot-b"}
	e.startConfig(fc2, nopApplier{}, func(c *Config) { c.CommandRecordDir = corrupt })
	st = e.waitFor("unknown")
	if st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted || !strings.Contains(st.Message, "could not be read") || len(fc2.runs()) != 0 {
		t.Fatalf("a Reboot with an unreadable record: runs %v, %s/%s: %s", fc2.runs(), st.Phase, st.Reason, st.Message)
	}
}

// inFlightApplier reports a transaction in flight, or a journal it cannot
// read.
type inFlightApplier struct {
	nopApplier
	entry *txn.Entry
	err   error
}

func (a inFlightApplier) EngineStatus(context.Context) (txn.Status, error) {
	return txn.Status{Entry: a.entry}, a.err
}

// A Reboot is refused while a SwitchConfig transaction or its commit-confirm
// window is in flight, or while the switchlet applies a generation, and runs
// once nothing is in flight; reads are not held back.
func TestRebootRefusedDuringATransaction(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	inFlight := &txn.Entry{ID: "t1", Generation: txn.Generation{UID: "uid-1", Number: 4}, Phase: txn.PhaseVerified}
	for _, tc := range []struct {
		id      string
		applier Applier
		applies bool
		want    string
	}{
		{"t1", inFlightApplier{entry: inFlight}, false, "is in flight"},
		{"t2", inFlightApplier{err: context.DeadlineExceeded}, false, "could not be read"},
		{"t3", nopApplier{}, true, "being applied"},
	} {
		fc := &fakeCommander{}
		s, stop := e.startWith(fc, tc.applier)
		if tc.applies {
			s.applying.Lock()
		}
		if err := e.issue(valid(api.SwitchCommandRequest{ID: tc.id, Command: api.SwitchCommandReboot})); err != nil {
			t.Fatal(err)
		}
		st := e.waitFor(tc.id)
		// A read runs while the transaction is in flight.
		if err := e.issue(api.SwitchCommandRequest{ID: tc.id + "-read", Command: api.SwitchCommandShowVersion}); err != nil {
			t.Fatal(err)
		}
		read := e.waitFor(tc.id + "-read")
		if tc.applies {
			s.applying.Unlock()
		}
		stop()
		if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonTransactionInFlight || !strings.Contains(st.Message, tc.want) {
			t.Fatalf("%s: %+v", tc.id, st)
		}
		if read.Phase != api.SwitchCommandSucceeded {
			t.Fatalf("%s read: %+v", tc.id, read)
		}
		if got := fc.runs(); strings.Join(got, ",") != tc.id+"-read" {
			t.Fatalf("%s: ran %v", tc.id, got)
		}
	}

	// Nothing in flight: the reboot runs, and the switchlet applies no
	// generation while it runs, nor while the switch shuts down after it
	// accepted the reboot.
	fc := &fakeCommander{block: map[api.SwitchCommandName]time.Duration{api.SwitchCommandReboot: 2 * time.Second}, boot: "6f1c3c1e-0000-4000-8000-00000000000a"}
	const hold = 3 * time.Second
	s, stop := e.startConfig(fc, nopApplier{}, func(c *Config) { c.RebootApplyHold = hold })
	if err := e.issue(valid(api.SwitchCommandRequest{ID: "t4", Command: api.SwitchCommandReboot})); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(fc.runs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the reboot did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s.applying.TryLock() {
		t.Fatal("a generation could be applied while the reboot runs")
	}
	if c := e.get(); c.Status.RequestID != "t4" || c.Status.Phase != api.SwitchCommandRunning || c.Status.BootID != fc.boot {
		t.Fatalf("t4 running: %+v", c.Status)
	}
	if st := e.waitFor("t4"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("t4: %+v", st)
	}
	accepted := time.Now()
	if s.applying.TryLock() {
		t.Fatal("a generation could be applied while the switch shuts down after the reboot")
	}
	// A second Reboot meanwhile is refused.
	if err := e.issue(valid(api.SwitchCommandRequest{ID: "t5", Command: api.SwitchCommandReboot})); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("t5"); st.Phase != api.SwitchCommandRefused || !strings.Contains(st.Message, "shutting down") {
		t.Fatalf("t5: %+v", st)
	}
	stop()
	for !s.applying.TryLock() {
		if time.Since(accepted) > hold+5*time.Second {
			t.Fatal("the reboot kept the switchlet from applying generations after the hold")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if time.Since(accepted) < hold-time.Second {
		t.Fatalf("the hold ended after %s", time.Since(accepted))
	}
}

// A request the switch comes to after its notAfter, for example because no
// switchlet ran when it was issued, is refused as Expired and never runs; one
// issued further in the future than the clock skew is refused as well.
// kube-apiserver refuses a Reboot without a validity, and a validity longer
// than SwitchCommandMaxValidity.
func TestStaleRequestsAreNotRun(t *testing.T) {
	e := newCommandEnv(t)
	ctx := t.Context()
	now := time.Now()
	window := func(r api.SwitchCommandRequest, issued, notAfter time.Time) api.SwitchCommandRequest {
		r.IssuedAt, r.NotAfter = ptrTo(metav1.NewTime(issued)), ptrTo(metav1.NewTime(notAfter))
		return r
	}
	// Issued while no switchlet runs, and expired by the time one starts.
	stale := window(api.SwitchCommandRequest{ID: "stale", Command: api.SwitchCommandReboot}, now.Add(-10*time.Minute), now.Add(-5*time.Minute))
	if err := e.admin.Create(ctx, &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &stale}}); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{output: map[api.SwitchCommandName]string{api.SwitchCommandShowVersion: "v\n"}}
	e.start(fc)
	if st := e.waitFor("stale"); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonExpired || !strings.Contains(st.Message, "notAfter") {
		t.Fatalf("stale: %+v", st)
	}
	future := window(api.SwitchCommandRequest{ID: "future", Command: api.SwitchCommandReboot}, now.Add(10*time.Minute), now.Add(15*time.Minute))
	if err := e.issue(future); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("future"); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonNotYetValid {
		t.Fatalf("future: %+v", st)
	}
	old := window(api.SwitchCommandRequest{ID: "old-read", Command: api.SwitchCommandShowVersion}, now.Add(-time.Hour), now.Add(-time.Minute))
	if err := e.issue(old); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("old-read"); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonExpired {
		t.Fatalf("old-read: %+v", st)
	}
	// A read without a validity is valid until it is removed.
	if err := e.issue(api.SwitchCommandRequest{ID: "read", Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("read"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("read: %+v", st)
	}
	if got := fc.runs(); strings.Join(got, ",") != "read" {
		t.Fatalf("runs: %v", got)
	}

	for _, tc := range []struct {
		r    api.SwitchCommandRequest
		want string
	}{
		{api.SwitchCommandRequest{ID: "x1", Command: api.SwitchCommandReboot}, "a Reboot needs issuedAt and notAfter"},
		{window(api.SwitchCommandRequest{ID: "x2", Command: api.SwitchCommandReboot}, now, now.Add(2*time.Hour)), "by at most 1h"},
		{window(api.SwitchCommandRequest{ID: "x3", Command: api.SwitchCommandShowVersion}, now, now.Add(-time.Second)), "must lie after issuedAt"},
		{api.SwitchCommandRequest{ID: "x4", Command: api.SwitchCommandShowVersion, IssuedAt: ptrTo(metav1.NewTime(now))}, "set together"},
	} {
		if err := e.issue(tc.r); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.r.ID, err)
		}
	}
}

// A result kube-apiserver cannot store does not hold up later requests: it
// is written without its output, with a message that says so, and the
// request is not run again.
func TestOversizedResultIsWrittenWithoutOutput(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "big", Command: api.SwitchCommandShowVersion}}}); err != nil {
		t.Fatal(err)
	}
	// JSON escapes < six-fold: 256 KiB of it encode to 1.5 MiB.
	fc := &fakeCommander{output: map[api.SwitchCommandName]string{api.SwitchCommandShowVersion: strings.Repeat("<", MaxCommandOutput), api.SwitchCommandShowPorts: "ports\n"}}
	e.startConfig(fc, nopApplier{}, func(c *Config) { c.MaxCommandOutput = MaxCommandOutput })
	st := e.waitFor("big")
	if st.Phase != api.SwitchCommandSucceeded || st.Output != "" || !st.OutputTruncated || st.OutputBytes != MaxCommandOutput || !strings.Contains(st.Message, "output (262144 bytes) was dropped") {
		t.Fatalf("big: %s %s %q truncated=%v bytes=%d", st.Phase, st.Reason, st.Message, st.OutputTruncated, st.OutputBytes)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "next", Command: api.SwitchCommandShowPorts}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("next"); st.Phase != api.SwitchCommandSucceeded || st.Output != "ports\n" {
		t.Fatalf("next: %+v", st)
	}
	if got := fc.runs(); strings.Join(got, ",") != "big,next" {
		t.Fatalf("runs: %v", got)
	}
}

// kube-apiserver refuses a new request whose id the switch already reported,
// for example after the request was removed: the switch would never run it,
// and its status would show the old result.
func TestReusedRequestIDIsRefused(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowVersion}}}); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{}
	e.start(fc)
	e.waitFor("r1")
	c := e.get()
	c.Spec.Request = nil
	if err := e.admin.Update(t.Context(), c); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandShowPorts}); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "already reported a request with this id") {
		t.Fatalf("reused id: %v", err)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandShowPorts}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("r2"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("r2: %+v", st)
	}
	// A metadata change of the finished request is not a new request.
	c = e.get()
	c.Labels = map[string]string{"example.com/note": "seen"}
	if err := e.admin.Update(t.Context(), c); err != nil {
		t.Fatalf("metadata change: %v", err)
	}
}

// A Running request of a SwitchCommand of an earlier Switch object of the
// same name is not reported by this switch after a restart.
func TestRunningRequestOfAnotherSwitchIsLeftAlone(t *testing.T) {
	e := newCommandEnv(t)
	r := valid(api.SwitchCommandRequest{ID: "theirs", Command: api.SwitchCommandReboot})
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner("an-earlier-switch-uid")},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	c := e.get()
	start := metav1.Now()
	c.Status = api.SwitchCommandStatus{RequestID: r.ID, Command: r.Command, Phase: api.SwitchCommandRunning, StartTime: &start, BootID: "6f1c3c1e-0000-4000-8000-00000000000a"}
	if err := e.admin.Status().Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{boot: "6f1c3c1e-0000-4000-8000-00000000000b"}
	seen := make(chan struct{})
	var once sync.Once
	_, stop := e.startConfig(fc, nopApplier{}, func(c *Config) {
		c.Logf = func(format string, args ...any) {
			t.Logf(format, args...)
			if strings.Contains(format, "not this switch's") {
				once.Do(func() { close(seen) })
			}
		}
	})
	select {
	case <-seen:
	case <-time.After(10 * time.Second):
		t.Fatal("the switchlet did not look at the request")
	}
	stop()
	if st := e.get().Status; st.Phase != api.SwitchCommandRunning || st.Reason != "" {
		t.Fatalf("status: %+v", st)
	}
	if got := fc.runs(); len(got) != 0 {
		t.Fatalf("ran: %v", got)
	}
}

// A refused watch of SwitchCommand, like one of SwitchConfig, makes rotation
// read the bootstrap's identity at once: the cluster may have replaced the
// switch's identity.
func TestRefusedCommandWatchChecksTheBootstrapIdentity(t *testing.T) {
	e := newCommandEnv(t)
	revoked := api.SwitchIdentityUsername("leaf", switchUID, 2)
	s, stop := e.startConfig(&fakeCommander{}, nopApplier{}, func(c *Config) {
		c.Credentials, c.Username = e.credentialsOf(revoked), revoked
	})
	defer stop()
	select {
	case <-s.identityWake:
	case <-time.After(20 * time.Second):
		t.Fatal("a refused SwitchCommand watch did not ask for an identity check")
	}
}

// The switch runs a Reboot id at most once, whatever status and the object
// say: not again after another request ran in between (A, B, A within the
// validity), which the CRD's rule cannot see, and not again from a deleted
// and re-created SwitchCommand. The switch's own record refuses it.
func TestRebootIDNotReplayedAfterOtherID(t *testing.T) {
	e := newCommandEnv(t)
	reboot := valid(api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot})
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &reboot}}); err != nil {
		t.Fatal(err)
	}
	// First boot: the reboot runs.
	fc1 := &fakeCommander{boot: "boot-a"}
	stop := e.start(fc1)
	if st := e.waitFor("boot-1"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("boot-1: %+v", st)
	}
	stop()
	// After the reboot: a new switchlet process.
	fc2 := &fakeCommander{boot: "boot-b"}
	e.start(fc2)
	if err := e.issue(api.SwitchCommandRequest{ID: "show-1", Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("show-1")
	// The very same Reboot request again. Whether kube-apiserver takes it or
	// not, it does not run again.
	if err := e.issue(reboot); err != nil {
		if !apierrors.IsInvalid(err) {
			t.Fatalf("the replay was refused for another reason than validation: %v", err)
		}
		if st := e.get().Status; st.RequestID != "show-1" || len(fc2.runs()) != 1 {
			t.Fatalf("after a refused replay: runs %v, status %+v", fc2.runs(), st)
		}
		return
	}
	st := e.waitFor("boot-1")
	if got := fc2.runs(); len(got) > 1 {
		t.Fatalf("Reboot id boot-1 ran twice (second process runs %v), status %s %s", got, st.Phase, st.Reason)
	}
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonAlreadyRun || !strings.Contains(st.Message, "at most once") {
		t.Fatalf("replayed boot-1: %+v", st)
	}
}

func TestRebootIDNotReplayedAfterRecreate(t *testing.T) {
	e := newCommandEnv(t)
	reboot := valid(api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot})
	mk := func() *api.SwitchCommand {
		r := reboot
		return &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
			Spec: api.SwitchCommandSpec{Request: &r}}
	}
	if err := e.admin.Create(t.Context(), mk()); err != nil {
		t.Fatal(err)
	}
	fc1 := &fakeCommander{boot: "boot-a"}
	stop := e.start(fc1)
	e.waitFor("boot-1")
	stop()
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{boot: "boot-b"}
	e.start(fc2)
	if err := e.admin.Create(t.Context(), mk()); err != nil {
		// kube-apiserver refused the re-created request: it cannot run.
		if !apierrors.IsInvalid(err) {
			t.Fatalf("the re-create was refused for another reason than validation: %v", err)
		}
		if got := fc2.runs(); len(got) > 0 {
			t.Fatalf("runs: %v", got)
		}
		return
	}
	st := e.waitFor("boot-1")
	if got := fc2.runs(); len(got) > 0 {
		t.Fatalf("Reboot id boot-1 ran again after delete and re-create: runs %v, status %s %s", got, st.Phase, st.Reason)
	}
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonAlreadyRun {
		t.Fatalf("re-created boot-1: %+v", st)
	}
}

// A Reboot the switch accepted and that took the switch down before its
// result was written is reported after the reboot from the boot ID the
// switch recorded durably, not from status, which others may write: a
// forged status.bootID does not turn a restart of the switchlet into a
// completed reboot. The request does not run again, also not once its
// SwitchCommand is re-created.
func TestRebootRecordSurvivesRestartAndReboot(t *testing.T) {
	e := newCommandEnv(t)
	for _, tc := range []struct {
		id, bootAfter string
		reason        string
	}{
		// Only the switchlet restarted, and status claims another boot.
		{"down-1", "boot-a", api.SwitchCommandReasonInterrupted},
		// The switch rebooted.
		{"down-2", "boot-b", api.SwitchCommandReasonRebooted},
	} {
		r := valid(api.SwitchCommandRequest{ID: tc.id, Command: api.SwitchCommandReboot, TimeoutSeconds: 300})
		if tc.id == "down-1" {
			if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
				Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
				t.Fatal(err)
			}
		} else if err := e.issue(r); err != nil {
			t.Fatal(err)
		}
		// The switch goes down while the reboot runs: the process ends
		// before it writes a result.
		fc1 := &fakeCommander{boot: "boot-a", block: map[api.SwitchCommandName]time.Duration{api.SwitchCommandReboot: time.Hour}}
		stop := e.start(fc1)
		deadline := time.Now().Add(20 * time.Second)
		for len(fc1.runs()) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not start", tc.id)
			}
			time.Sleep(20 * time.Millisecond)
		}
		stop()
		c := e.get()
		if c.Status.Phase != api.SwitchCommandRunning || c.Status.BootID != "boot-a" {
			t.Fatalf("%s: status after the switch went down: %+v", tc.id, c.Status)
		}
		c.Status.BootID = "forged"
		if err := e.admin.Status().Update(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		fc2 := &fakeCommander{boot: tc.bootAfter}
		stop = e.start(fc2)
		st := e.waitFor(tc.id)
		if st.Reason != tc.reason || len(fc2.runs()) != 0 {
			t.Fatalf("%s after the restart: runs %v, %+v", tc.id, fc2.runs(), st)
		}
		stop()
	}
	// Re-created with the same request: refused from the record.
	r := valid(api.SwitchCommandRequest{ID: "down-2", Command: api.SwitchCommandReboot})
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	fc3 := &fakeCommander{boot: "boot-c"}
	e.start(fc3)
	if st := e.waitFor("down-2"); st.Reason != api.SwitchCommandReasonAlreadyRun || len(fc3.runs()) != 0 {
		t.Fatalf("re-created down-2: runs %v, %+v", fc3.runs(), st)
	}
}

// Without a usable record a Reboot does not run (fail closed): no directory
// configured, a directory others can read, a record that cannot be parsed,
// and a full record. A read still runs.
func TestRebootRefusedWithoutUsableRecord(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	private := func(t *testing.T) string {
		d := filepath.Join(privateTempDir(t), "commands")
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		return d
	}
	full := private(t)
	var entries []executedEntry
	for i := range maxExecutedRecords {
		entries = append(entries, executedEntry{ID: fmt.Sprintf("old-%d", i)})
	}
	data, _ := json.Marshal(executedFile{Version: 1, Entries: entries})
	if err := os.WriteFile(filepath.Join(full, executedRecordFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt := private(t)
	if err := os.WriteFile(filepath.Join(corrupt, executedRecordFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(privateTempDir(t), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := []string{"", open, corrupt, full}
	if os.Geteuid() != 0 {
		// A record that can be read but not written.
		readOnly := private(t)
		if err := os.Chmod(readOnly, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })
		dirs = append(dirs, readOnly)
	}
	for i, dir := range dirs {
		fc := &fakeCommander{boot: "boot-a"}
		_, stop := e.startConfig(fc, nopApplier{}, func(c *Config) { c.CommandRecordDir = dir })
		id := fmt.Sprintf("rec-%d", i)
		if err := e.issue(valid(api.SwitchCommandRequest{ID: id, Command: api.SwitchCommandReboot})); err != nil {
			t.Fatal(err)
		}
		// Refused before it was written as Running: the boot ID is
		// written with Running only.
		if st := e.waitFor(id); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonRecordUnavailable || st.BootID != "" {
			t.Fatalf("%q: %+v", dir, st)
		}
		read := fmt.Sprintf("read-%d", i)
		if err := e.issue(api.SwitchCommandRequest{ID: read, Command: api.SwitchCommandShowVersion}); err != nil {
			t.Fatal(err)
		}
		if st := e.waitFor(read); st.Phase != api.SwitchCommandSucceeded {
			t.Fatalf("read with record %q: %+v", dir, st)
		}
		stop()
		if got := fc.runs(); strings.Join(got, ",") != read {
			t.Fatalf("%q: runs %v", dir, got)
		}
	}
}

// A switch whose clock is behind does not start a Reboot that really
// expired: the switch checks its clock against kube-apiserver's Date header
// and refuses a destructive request when they disagree.
func TestRebootRefusedWhenSwitchClockDisagrees(t *testing.T) {
	e := newCommandEnv(t)
	real := time.Now()
	r := api.SwitchCommandRequest{ID: "late", Command: api.SwitchCommandReboot,
		IssuedAt: ptrTo(metav1.NewTime(real.Add(-61 * time.Minute).Truncate(time.Second))), NotAfter: ptrTo(metav1.NewTime(real.Add(-time.Minute).Truncate(time.Second)))}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	// The switch's clock is 30 minutes behind: on it, the request is valid.
	fc := &fakeCommander{boot: "boot-a"}
	e.startConfig(fc, nopApplier{}, func(c *Config) { c.Now = func() time.Time { return time.Now().Add(-30 * time.Minute) } })
	st := e.waitFor("late")
	if len(fc.runs()) != 0 {
		t.Fatalf("a really expired Reboot ran on a switch whose clock is behind: %+v", st)
	}
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonClockMismatch || !strings.Contains(st.Message, "kube-apiserver") {
		t.Fatalf("late: %+v", st)
	}
}

// A request this switchlet handled but whose result it gave up (see
// flushPendingResult) stays Running in status. Long after it was due
// (switchcommand.ReportDue) the switchlet finishes it as interrupted, so
// that it does not block the switch's SwitchCommand for good; before that it
// is left alone. It is never run again.
func TestStuckRunningRequestIsFinishedBySwitchlet(t *testing.T) {
	e := newCommandEnv(t)
	r := api.SwitchCommandRequest{ID: "stuck", Command: api.SwitchCommandShowVersion, TimeoutSeconds: 1}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	e.setRunning(r, start, "boot-a")
	due := switchcommand.ReportDue(&r, start)
	clock := newFakeClock(due.Add(-time.Second))
	fc := &fakeCommander{boot: "boot-a"}
	s := e.syncedSwitchlet(fc, func(c *Config) { c.Now = clock.Now })
	s.commands.handled.uid, s.commands.handled.id = e.get().UID, "stuck"
	// Not due yet: left Running.
	if again := s.SyncCommand(t.Context()); again != 0 {
		t.Fatalf("retry %v", again)
	}
	if st := e.get().Status; st.Phase != api.SwitchCommandRunning {
		t.Fatalf("finished before it was due: %+v", st)
	}
	// Overdue: finished as interrupted.
	clock.Step(2 * time.Second)
	s.SyncCommand(t.Context())
	st := e.get().Status
	if st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted || !strings.Contains(st.Message, "gave it up") || !st.StartTime.Time.Equal(start) {
		t.Fatalf("stuck: %+v", st)
	}
	if got := fc.runs(); len(got) != 0 {
		t.Fatalf("ran: %v", got)
	}
}

// syncedSwitchlet returns a switchlet whose SwitchCommand watch has synced,
// without its command loop: the test calls SyncCommand.
func (e *commandEnv) syncedSwitchlet(c Commander, mod func(*Config)) *Switchlet {
	e.t.Helper()
	cfg := Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: nopApplier{}, Commander: c,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, MaxCommandOutput: 16, CommandRecordDir: e.record, Logf: e.t.Logf,
		Elapsed: aDayUp}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.commands.informer.Run(ctx.Done()) }()
	e.t.Cleanup(func() { cancel(); <-done })
	if !cache.WaitForCacheSync(ctx.Done(), s.commands.informer.HasSynced) {
		e.t.Fatal("the SwitchCommand watch did not sync")
	}
	return s
}

// The result of a started request is written only over a status of that
// request: if someone wrote the status of another request in between, the
// late result is dropped rather than written over it.
func TestLateResultDoesNotReplaceAnotherRequestsStatus(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "slow", Command: api.SwitchCommandShowInterfaces}}}); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{block: map[api.SwitchCommandName]time.Duration{api.SwitchCommandShowInterfaces: 2 * time.Second}}
	dropped := make(chan string, 1)
	e.startConfig(fc, nopApplier{}, func(c *Config) {
		c.Logf = func(format string, args ...any) {
			t.Logf(format, args...)
			if strings.Contains(format, "dropping the result") {
				select {
				case dropped <- fmt.Sprintf(format, args...):
				default:
				}
			}
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for len(fc.runs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("slow did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	c := e.get()
	now := metav1.Now()
	c.Status = api.SwitchCommandStatus{RequestID: "other", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded, Reason: api.SwitchCommandReasonCompleted, StartTime: &now, CompletionTime: &now}
	if err := e.admin.Status().Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-dropped:
		// It names what happened, not a replaced SwitchConfig.
		if strings.Contains(msg, "SwitchConfig") || !strings.Contains(msg, "status no longer describes this request") {
			t.Fatalf("drop logged as: %s", msg)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the late result was not dropped")
	}
	if st := e.get().Status; st.RequestID != "other" || st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("the late result of slow replaced the status of another request: %+v", st)
	}
}

// A request removed from spec while it runs (kubectl sonic cancel
// --abandon) runs to its end once; its result names its own id, and the
// next request runs after it.
func TestRequestRemovedWhileRunning(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "slow", Command: api.SwitchCommandShowInterfaces}}}); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{block: map[api.SwitchCommandName]time.Duration{api.SwitchCommandShowInterfaces: 2 * time.Second}}
	e.start(fc)
	deadline := time.Now().Add(20 * time.Second)
	for e.get().Status.Phase != api.SwitchCommandRunning {
		if time.Now().After(deadline) {
			t.Fatal("slow did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	c := e.get()
	c.Spec.Request = nil
	c.Annotations = map[string]string{"sonic.k8c.io/abandoned-request": "slow"}
	if err := e.admin.Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := e.issue(api.SwitchCommandRequest{ID: "next", Command: api.SwitchCommandShowVersion}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("next"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("next: %+v", st)
	}
	if got := fc.runs(); strings.Join(got, ",") != "slow,next" {
		t.Fatalf("runs: %v", got)
	}
}

// A Reboot found Running without an entry in the switch's record is
// reported "not run again" only once its id is recorded. While the record
// cannot be written, status stays Running and says so, and the switchlet
// tries again; once the id is recorded the final status is written, and the
// same request, re-created within its validity, does not run.
//
// Before, a failed Add was only logged, the final status was written all
// the same, and the re-created request ran.
func TestNeverStartedRebootIsFinalOnlyOnceRecorded(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	r := valid(api.SwitchCommandRequest{ID: "ghost", Command: api.SwitchCommandReboot})
	e.setRunning(r, time.Now().Add(-time.Minute), "boot-a")
	// The record can be read but not written right now.
	var failing sync.Mutex
	fail := true
	fc := &fakeCommander{boot: "boot-a"}
	_, stop := e.startPrepared(fc, nopApplier{}, nil, func(s *Switchlet) {
		s.commands.record.writeFault = func() error {
			failing.Lock()
			defer failing.Unlock()
			if fail {
				return errors.New("no space left on device")
			}
			return nil
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(e.get().Status.Message, "could not record its id yet") {
		if time.Now().After(deadline) {
			t.Fatalf("the pending record is not reported: %+v", e.get().Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := e.get().Status; st.Phase != api.SwitchCommandRunning || strings.Contains(st.Message, "not run again") {
		t.Fatalf("a final status before the id was recorded: %+v", st)
	}
	if ran, err := newExecutedRecord(e.record).Lookup("ghost"); err != nil || ran != nil {
		t.Fatalf("record: %+v %v", ran, err)
	}
	// The record can be written again: the id is recorded, then reported.
	failing.Lock()
	fail = false
	failing.Unlock()
	st := e.waitFor("ghost")
	stop()
	if st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted || !strings.Contains(st.Message, "not run again") {
		t.Fatalf("ghost: %+v", st)
	}
	if ran, err := newExecutedRecord(e.record).Lookup("ghost"); err != nil || ran == nil {
		t.Fatalf("reported before it was recorded: %+v %v", ran, err)
	}
	// The SwitchCommand is re-created with the same request (GitOps
	// re-apply, or a replay), within its validity.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{boot: "boot-a"}
	e.start(fc2)
	st = e.waitFor("ghost")
	if got := fc2.runs(); len(got) != 0 || st.Reason != api.SwitchCommandReasonAlreadyRun {
		t.Fatalf("Reboot %s was reported as not run again but ran later: runs %v, %s/%s", r.ID, got, st.Phase, st.Reason)
	}
}

// End to end: a Reboot runs; the switch comes back with its clock hours
// ahead and the switchlet starts; NTP corrects the clock; the same request
// is re-created within its validity (GitOps re-apply, or a replay by anyone
// who may create SwitchCommands). It does not run a second time.
//
// Before, the switchlet's start (logCommandRecord, Usable) rewrote the
// record without the entries that looked expired at the wrong time.
func TestRebootRecordSurvivesForwardClockStep(t *testing.T) {
	e := newCommandEnv(t)
	now := time.Now()
	reboot := api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot,
		IssuedAt: ptrTo(metav1.NewTime(now.Add(-time.Second).Truncate(time.Second))), NotAfter: ptrTo(metav1.NewTime(now.Add(30 * time.Minute).Truncate(time.Second)))}
	mk := func() *api.SwitchCommand {
		r := reboot
		return &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
			Spec: api.SwitchCommandSpec{Request: &r}}
	}
	if err := e.admin.Create(t.Context(), mk()); err != nil {
		t.Fatal(err)
	}
	fc1 := &fakeCommander{boot: "boot-a"}
	stop := e.start(fc1)
	if st := e.waitFor("boot-1"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("boot-1: %+v", st)
	}
	stop()
	before := readRecord(t, e.record)
	// After the reboot the switch's clock reads 3 hours ahead for a while;
	// the switchlet starts and serves its SwitchCommand.
	fc2 := &fakeCommander{boot: "boot-b"}
	ahead := newFakeClock(time.Now().Add(3 * time.Hour))
	s := e.syncedSwitchlet(fc2, func(c *Config) { c.Now = ahead.Now })
	s.logCommandRecord()
	if !s.ensureCommandRecord(t.Context()) {
		t.Fatal("the record is not ready")
	}
	s.SyncCommand(t.Context())
	if !bytes.Equal(before, readRecord(t, e.record)) {
		t.Fatal("the switchlet's start with its clock ahead changed the record")
	}
	// NTP corrected the clock. The request is re-created.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), mk()); err != nil {
		t.Fatal(err)
	}
	fc3 := &fakeCommander{boot: "boot-b"}
	e.start(fc3)
	st := e.waitFor("boot-1")
	if got := fc3.runs(); len(got) != 0 || st.Reason != api.SwitchCommandReasonAlreadyRun {
		t.Fatalf("Reboot id boot-1 ran a second time after a forward clock step: runs %v, status %s %s", got, st.Phase, st.Reason)
	}
}

// A Reboot that ran (record entry from boot-a, the switch now in boot-b) is
// reported Rebooted when the switchlet comes back with its clock hours
// ahead, not as never started.
//
// Before, Lookup dropped the entry as expired on the switch's clock, and
// the reboot was reported as "this switch never started it".
func TestRebootFoundRunningWithClockAheadIsReportedRebooted(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	r := valid(api.SwitchCommandRequest{ID: "did-run", Command: api.SwitchCommandReboot})
	if err := newExecutedRecord(e.record).Add(entryFor(&r, "", "boot-a", start), start); err != nil {
		t.Fatal(err)
	}
	e.setRunning(r, start, "boot-a")
	fc := &fakeCommander{boot: "boot-b"}
	ahead := newFakeClock(time.Now().Add(3 * time.Hour))
	e.startConfig(fc, nopApplier{}, func(c *Config) { c.Now = ahead.Now })
	st := e.waitFor("did-run")
	if strings.Contains(st.Message, "never started it") || st.Reason != api.SwitchCommandReasonRebooted || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot the switch ran (record entry, new boot) is not reported as rebooted: runs %v, %s/%s: %s", fc.runs(), st.Phase, st.Reason, st.Message)
	}
}

// A switch without a record (a new disk, an agent container without the
// host directory mounted, a removed directory) creates one, with
// kube-apiserver's clock as its creation time, and refuses every Reboot
// issued before it: such a Reboot may have run against the lost record. A
// Reboot issued after it runs. A Reboot found Running while the record is
// missing is not claimed to be never started.
func TestNewRecordRefusesEarlierReboots(t *testing.T) {
	e := newCommandEnv(t)
	if err := os.RemoveAll(e.record); err != nil {
		t.Fatal(err)
	}
	// Ran on the lost record; status still shows it Running.
	r := valid(api.SwitchCommandRequest{ID: "ran-before", Command: api.SwitchCommandReboot})
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	e.setRunning(r, time.Now().Add(-time.Minute), "boot-a")
	fc := &fakeCommander{boot: "boot-b"}
	stop := e.start(fc)
	st := e.waitFor("ran-before")
	stop()
	if st.Reason != api.SwitchCommandReasonInterrupted || strings.Contains(st.Message, "never started") || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot found Running without a record: runs %v, %+v", fc.runs(), st)
	}
	since, err := newExecutedRecord(e.record).Since()
	if err != nil || since.IsZero() {
		t.Fatalf("the switchlet did not create its record: %v %v", since, err)
	}
	// Re-created within its validity: refused, it may have run.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{boot: "boot-b"}
	stop = e.start(fc2)
	st = e.waitFor("ran-before")
	stop()
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonRecordUnavailable || !strings.Contains(st.Message, "lost") || len(fc2.runs()) != 0 {
		t.Fatalf("a Reboot issued before the record: runs %v, %+v", fc2.runs(), st)
	}
	// A record created long enough before the request: it runs.
	initRecordSince(t, e.record, time.Now().Add(-freshRecordMargin-time.Minute))
	if err := e.issue(valid(api.SwitchCommandRequest{ID: "after", Command: api.SwitchCommandReboot})); err != nil {
		t.Fatal(err)
	}
	fc3 := &fakeCommander{boot: "boot-b"}
	e.start(fc3)
	if st := e.waitFor("after"); st.Phase != api.SwitchCommandSucceeded || strings.Join(fc3.runs(), ",") != "after" {
		t.Fatalf("a Reboot issued after the record: runs %v, %+v", fc3.runs(), st)
	}
}

// aDayUp makes a switchlet look as if it started a day ago: a Reboot
// issued before it started plus startMargin is refused, and the tests
// issue theirs right after they start it.
func aDayUp() time.Duration { return 24 * time.Hour }

// initRecordSince replaces the record in dir by an empty one created at
// since.
func initRecordSince(t *testing.T, dir string, since time.Time) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := newExecutedRecord(dir).Create(since); err != nil {
		t.Fatal(err)
	}
}

// kube-apiserver records, on its own clock, the time of the switchlet's
// status write in a managedFields entry of the status subresource: kubectl
// sonic cancel --abandon counts from it (see kubectlsonic.statusWrittenAt),
// never from status.startTime, which is the switch's clock.
func TestStatusWriteTimeIsRecordedByKubeAPIServer(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &api.SwitchCommandRequest{ID: "v", Command: api.SwitchCommandShowVersion}}}); err != nil {
		t.Fatal(err)
	}
	behind := newFakeClock(time.Now().Add(-6 * time.Hour))
	e.startConfig(&fakeCommander{}, nopApplier{}, func(c *Config) { c.Now = behind.Now })
	st := e.waitFor("v")
	c := e.get()
	var written time.Time
	for _, f := range c.ManagedFields {
		if f.Subresource == "status" && f.Time != nil && f.Time.After(written) {
			written = f.Time.Time
		}
	}
	if d := time.Since(written); d < 0 || d > time.Minute || st.StartTime.After(time.Now().Add(-time.Hour)) {
		t.Fatalf("status write recorded at %v (startTime %v): %+v", written, st.StartTime, c.ManagedFields)
	}
}

// A Reboot request found Running without an entry in the switch's record
// (status written by anyone who may write switchcommands/status: the
// switch's own identity, a cluster admin) is recorded as never started,
// with issuedAt and notAfter unchecked. Such entries, and entries issued
// so far ahead that the switch cannot have admitted them (an earlier
// release recorded them like started ones), are dropped first from a full
// record: a legitimate Reboot still runs. Its forged times cannot fill the
// record for good.
//
// Before, with issuedAt in 2100 (the CRD only bounds notAfter - issuedAt),
// such entries were never dropped, and once 256 were recorded every Reboot
// was refused "full" until someone edited the file on the switch.
func TestForgedRunningRebootsDoNotFillRecord(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	forged := func(i int) api.SwitchCommandRequest {
		return api.SwitchCommandRequest{ID: fmt.Sprintf("forged-%d", i), Command: api.SwitchCommandReboot,
			IssuedAt: ptrTo(metav1.NewTime(far)), NotAfter: ptrTo(metav1.NewTime(far.Add(time.Hour)))}
	}
	// 255 entries as an earlier release recorded them (entryFor, the
	// switch's clock).
	rec := newExecutedRecord(e.record)
	for i := range maxExecutedRecords - 1 {
		r := forged(i)
		if err := rec.Add(entryFor(&r, "", "", time.Now()), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// The 256th through the switchlet: status written Running by someone
	// other than the switchlet.
	r := forged(maxExecutedRecords - 1)
	e.setRunning(r, time.Now(), "boot-a")
	fc := &fakeCommander{boot: "boot-a"}
	stop := e.start(fc)
	st := e.waitFor(r.ID)
	stop()
	got, err := rec.Lookup(r.ID)
	if err != nil || got == nil || !got.NeverStarted {
		t.Fatalf("the forged request was not recorded as never started: %+v %v (%+v)", got, err, st)
	}
	if len(fc.runs()) != 0 || st.Reason != api.SwitchCommandReasonInterrupted {
		t.Fatalf("the forged request: runs %v, %+v", fc.runs(), st)
	}

	// A legitimate Reboot, any time before 2100.
	ok := valid(api.SwitchCommandRequest{ID: "legit", Command: api.SwitchCommandReboot})
	if err := e.issue(ok); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{boot: "boot-a"}
	e.start(fc2)
	st = e.waitFor("legit")
	if st.Phase != api.SwitchCommandSucceeded || strings.Join(fc2.runs(), ",") != "legit" {
		t.Fatalf("a legitimate Reboot is refused because forged, never-validated entries can never be dropped: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if e, err := newExecutedRecord(e.record).Lookup("legit"); err != nil || e == nil {
		t.Fatalf("the legitimate Reboot was not recorded: %+v %v", e, err)
	}
}

// A Reboot issued before the switchlet started is refused, and one found
// Running without an entry is then not claimed to be never started: across
// processes, a record that came back older may lack it.
func TestRebootIssuedBeforeSwitchletStartIsRefused(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	// The switchlet started a minute ago; the request was issued before.
	upAMinute := func() time.Duration { return time.Minute }
	r := valid(api.SwitchCommandRequest{ID: "before-start", Command: api.SwitchCommandReboot})
	r.IssuedAt = ptrTo(metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second)))
	e.setRunning(r, time.Now().Add(-2*time.Minute), "boot-a")
	fc := &fakeCommander{boot: "boot-b"}
	_, stop := e.startConfig(fc, nopApplier{}, func(c *Config) { c.Elapsed = upAMinute })
	st := e.waitFor(r.ID)
	stop()
	if st.Reason != api.SwitchCommandReasonInterrupted || strings.Contains(st.Message, "never started") || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot found Running, issued before the switchlet started: runs %v, %+v", fc.runs(), st)
	}
	if got, err := newExecutedRecord(e.record).Lookup(r.ID); err != nil || got != nil {
		t.Fatalf("a Reboot the record cannot vouch for was recorded: %+v %v", got, err)
	}
	// Re-created within its validity: refused.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r}}); err != nil {
		t.Fatal(err)
	}
	fc2 := &fakeCommander{boot: "boot-b"}
	e.startConfig(fc2, nopApplier{}, func(c *Config) { c.Elapsed = upAMinute })
	st = e.waitFor(r.ID)
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonRecordUnavailable || !strings.Contains(st.Message, "switchlet started") || len(fc2.runs()) != 0 {
		t.Fatalf("a Reboot issued before the switchlet started: runs %v, %+v", fc2.runs(), st)
	}
}
