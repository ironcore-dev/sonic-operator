// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/x509"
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
	// boot is the switch's boot time; zero reads as an error.
	boot time.Time
}

func (f *fakeCommander) BootTime() (time.Time, error) {
	if f.boot.IsZero() {
		return time.Time{}, errors.New("no boot time")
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
	admin client.Client
	ep    Endpoint
	creds *Credentials
	user  string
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
	dir := filepath.Join(t.TempDir(), "credentials")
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
	return &commandEnv{t: t, admin: admin, ep: Endpoint{Server: uc.Host, CA: pool}, creds: creds, user: username}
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
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a, Commander: c,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, MaxCommandOutput: 16, Logf: e.t.Logf})
	if err != nil {
		e.t.Fatal(err)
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
	if err := e.issue(api.SwitchCommandRequest{ID: "r6", Command: api.SwitchCommandReboot}); err != nil {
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

// setRunning makes request r look as if a switchlet started it at start and
// then stopped.
func (e *commandEnv) setRunning(r api.SwitchCommandRequest, start time.Time) {
	e.t.Helper()
	if err := e.issue(r); err != nil {
		e.t.Fatal(err)
	}
	c := e.get()
	st := metav1.NewTime(start)
	c.Status = api.SwitchCommandStatus{RequestID: r.ID, Command: r.Command, Phase: api.SwitchCommandRunning, StartTime: &st}
	if err := e.admin.Status().Update(e.t.Context(), c); err != nil {
		e.t.Fatal(err)
	}
}

// A Reboot found running after a restart of the switchlet is reported as
// succeeded when the switch booted after the request started, and as
// interrupted without that evidence. It is never run again.
func TestRebootFoundRunningAfterRestart(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Minute).Truncate(time.Second)
	for _, tc := range []struct {
		id    string
		cmd   api.SwitchCommandName
		boot  time.Time
		phase api.SwitchCommandPhase
		want  string
	}{
		// The switch booted after the request started: the reboot happened.
		{"b1", api.SwitchCommandReboot, start.Add(20 * time.Second), api.SwitchCommandSucceeded, api.SwitchCommandReasonRebooted},
		// The switch has been up since before the request: only the
		// switchlet restarted.
		{"b2", api.SwitchCommandReboot, start.Add(-time.Hour), api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted},
		// Booted in the same second as the start: no evidence.
		{"b3", api.SwitchCommandReboot, start, api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted},
		// The boot time cannot be read: no evidence.
		{"b4", api.SwitchCommandReboot, time.Time{}, api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted},
		// Another command is interrupted whenever the switch booted.
		{"b5", api.SwitchCommandShowVersion, start.Add(20 * time.Second), api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted},
	} {
		e.setRunning(api.SwitchCommandRequest{ID: tc.id, Command: tc.cmd}, start)
		fc := &fakeCommander{boot: tc.boot}
		stop := e.start(fc)
		st := e.waitFor(tc.id)
		stop()
		if st.Phase != tc.phase || st.Reason != tc.want || st.StartTime == nil || !st.StartTime.Time.Equal(start) {
			t.Fatalf("%s: %+v", tc.id, st)
		}
		if tc.want == api.SwitchCommandReasonRebooted && !strings.Contains(st.Message, "booted at") {
			t.Fatalf("%s: message %q", tc.id, st.Message)
		}
		if got := fc.runs(); len(got) != 0 {
			t.Fatalf("%s ran again: %v", tc.id, got)
		}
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
		if err := e.issue(api.SwitchCommandRequest{ID: tc.id, Command: api.SwitchCommandReboot}); err != nil {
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
	// generation while it runs.
	fc := &fakeCommander{block: map[api.SwitchCommandName]time.Duration{api.SwitchCommandReboot: 2 * time.Second}}
	s, stop := e.startWith(fc, nopApplier{})
	if err := e.issue(api.SwitchCommandRequest{ID: "t4", Command: api.SwitchCommandReboot}); err != nil {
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
	if st := e.waitFor("t4"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("t4: %+v", st)
	}
	stop()
	if !s.applying.TryLock() {
		t.Fatal("the reboot kept the switchlet from applying generations")
	}
}
