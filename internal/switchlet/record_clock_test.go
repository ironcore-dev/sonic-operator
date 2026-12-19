// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Two switchlet processes for the same switch that share the record
// directory (two executedRecord objects on one directory): B reads the
// record without the lock, A records and runs Reboot X, B writes its own
// change on top of its read. X's entry is gone, but A notices: B's write
// carries the same epoch and seq as A's, and another write name (see
// executedFile.Write), so the record went back for A, and A does not admit
// X again (it rebases the record).
//
// Before, A's check (epoch and seq) did not notice, and A admitted X again
// within its validity.
func TestConcurrentWritersDoNotLoseExecutedEntry(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	up := func() time.Duration { return 24 * time.Hour }
	a, b := newExecutedRecord(dir), newExecutedRecord(dir)
	a.elapsed, b.elapsed = up, up
	if _, err := a.Create(S.Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	x := rebootRequest(S)
	x.ID = "boot-x"
	// B starts an Add of another id: it reads the record.
	d, err := b.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	fb, err := b.loadIn(d)
	if err != nil {
		t.Fatal(err)
	}
	// A admits, records and runs X.
	if _, err := a.admits(x, S); err != nil {
		t.Fatal(err)
	}
	if err := a.Add(entryFor(x, "uid", "boot-1", S), S); err != nil {
		t.Fatal(err)
	}
	// B writes its change on top of what it read.
	fb.Entries = append(fb.Entries, executedEntry{ID: "other", Command: api.SwitchCommandReboot, IssuedAt: S, NotAfter: S.Add(time.Minute), StartedAt: S})
	if err := b.store(d, fb); err != nil {
		t.Fatal(err)
	}
	e, err := a.Lookup(x.ID)
	if e == nil && err == nil {
		_, aerr := a.admits(x, S.Add(time.Minute))
		t.Fatalf("Reboot %s, recorded and run by this process, is gone from the record without the record being taken as gone back; admits again: %v", x.ID, aerr)
	}
}

// dateProxy puts a TLS reverse proxy in front of envtest's
// kube-apiserver that authenticates upstream as the switch and answers
// with a Date header shift (in nanoseconds) off while shift is not 0: a
// kube-apiserver replica (or a front end) whose clock is off.
func (e *commandEnv) dateProxy() (Endpoint, *atomic.Int64) {
	e.t.Helper()
	user, err := e.env.AddUser(envtest.User{Name: e.user, Groups: []string{"system:masters"}}, e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	uc := user.Config()
	cert, err := tls.X509KeyPair(uc.CertData, uc.KeyData)
	if err != nil {
		e.t.Fatal(err)
	}
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(uc.CAData)
	up, err := url.Parse(uc.Host)
	if err != nil {
		e.t.Fatal(err)
	}
	var shift atomic.Int64
	p := httputil.NewSingleHostReverseProxy(up)
	p.FlushInterval = -1
	p.Transport = &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: ca}}
	p.ModifyResponse = func(r *http.Response) error {
		if d := time.Duration(shift.Load()); d != 0 {
			r.Header.Set("Date", time.Now().Add(d).UTC().Format(http.TimeFormat))
		}
		return nil
	}
	srv := httptest.NewUnstartedServer(p)
	srv.StartTLS()
	e.t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return Endpoint{Server: srv.URL, CA: pool}, &shift
}

// fresh starts a scenario of TestRecordAndClockOnTheCommandPath: the
// SwitchCommand is created again, empty, and the record again, since a day.
func (e *commandEnv) fresh() {
	e.t.Helper()
	if c := (&api.SwitchCommand{}); e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, c) == nil {
		if err := e.admin.Delete(e.t.Context(), c); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := e.admin.Create(e.t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		e.t.Fatal(err)
	}
	initRecordSince(e.t, e.record, time.Now().Add(-24*time.Hour))
}

func firstLine(s string) string {
	if len(s) > 400 {
		s = s[:400]
	}
	return strings.SplitN(s, "\n", 2)[0]
}

// Readings of kube-apiserver's clock, and the record, on the switchlet's
// command path. The scenarios share one envtest kube-apiserver.
//
// Date right: a Reboot issued before the switchlet started is refused, and
// one found Running without an entry is then not claimed to be never
// started: across processes, a record that came back older may lack it.
//
// Date ahead: one Date header 3 hours ahead, read while the switchlet
// reports a Reboot found Running, is checked against the switch's clock as
// on the admission path, and changes nothing: once kube-apiserver's clock
// is right again, a Reboot issued an hour after the switchlet started runs.
// Before, reportFoundRunning read kube-apiserver's clock without checking
// it, and that one reading moved the switchlet's estimated start 3 hours
// forward for the rest of the process: every later Reboot was refused for
// 3h7m.
//
// Date behind: a Reboot issued before this switchlet started (it ran in an
// earlier process whose record entry is gone: the record came back older
// across the restart) is found Running. With kube-apiserver's clock read
// right, the switch says it cannot tell whether it ran (Date right). With
// a Date 3 hours
// behind, which fails the check against the switch's clock, it says so too.
// Before, the unchecked reading let the record vouch for the request, and
// the switch claimed in status that it never started the Reboot and that it
// did not run.
//
// Record gone back: a record that goes back to an older copy while the
// switchlet runs is rebased on the command path (admitCommand): the Reboot
// that ran against the newer copy is refused when it comes again, the
// record is trusted only from kube-apiserver's clock on, and it is usable
// again, not refused for good as a record that went back.
func TestRecordAndClockOnTheCommandPath(t *testing.T) {
	e := newCommandEnv(t)
	ep, shift := e.dateProxy()

	// Date right.
	e.fresh()
	// The switchlet started a minute ago; the request was issued before.
	upAMinute := func() time.Duration { return time.Minute }
	r0 := valid(api.SwitchCommandRequest{ID: "before-start", Command: api.SwitchCommandReboot})
	r0.IssuedAt = ptrTo(metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second)))
	e.setRunning(r0, time.Now().Add(-2*time.Minute), "boot-a")
	fc0 := &fakeCommander{boot: "boot-b"}
	_, stop := e.startConfig(fc0, nopApplier{}, func(c *Config) { c.Elapsed = upAMinute })
	st := e.waitFor(r0.ID)
	stop()
	if st.Reason != api.SwitchCommandReasonInterrupted || strings.Contains(st.Message, "never started") || len(fc0.runs()) != 0 {
		t.Fatalf("a Reboot found Running, issued before the switchlet started: runs %v, %+v", fc0.runs(), st)
	}
	if got, err := newExecutedRecord(e.record).Lookup(r0.ID); err != nil || got != nil {
		t.Fatalf("a Reboot the record cannot vouch for was recorded: %+v %v", got, err)
	}
	// Re-created within its validity: refused.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &r0}}); err != nil {
		t.Fatal(err)
	}
	fc0 = &fakeCommander{boot: "boot-b"}
	_, stop = e.startConfig(fc0, nopApplier{}, func(c *Config) { c.Elapsed = upAMinute })
	st = e.waitFor(r0.ID)
	stop()
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonRecordUnavailable || !strings.Contains(st.Message, "switchlet started") || len(fc0.runs()) != 0 {
		t.Fatalf("a Reboot issued before the switchlet started: runs %v, %+v", fc0.runs(), st)
	}

	// Date ahead.
	e.fresh()
	r1 := valid(api.SwitchCommandRequest{ID: "found-running", Command: api.SwitchCommandReboot})
	e.setRunning(r1, time.Now(), "boot-a")
	start := time.Now().Add(-time.Hour) // the switchlet has been up an hour
	shift.Store(int64(3 * time.Hour))
	fc := &fakeCommander{boot: "boot-a"}
	_, stop = e.startConfig(fc, nopApplier{}, func(c *Config) {
		c.Endpoint = ep
		c.Elapsed = func() time.Duration { return time.Since(start) }
	})
	if st := e.waitFor(r1.ID); st.Phase != api.SwitchCommandFailed || strings.Contains(st.Message, "never started") {
		t.Fatalf("found running with a Date ahead: %s %s: %s", st.Phase, st.Reason, firstLine(st.Message))
	}
	shift.Store(0) // kube-apiserver's clock is right again
	r2 := valid(api.SwitchCommandRequest{ID: "later", Command: api.SwitchCommandReboot})
	if err := e.issue(r2); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor(r2.ID); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("a Reboot issued an hour after the switchlet started, with kube-apiserver's clock right, was not run: %s %s: %s", st.Phase, st.Reason, firstLine(st.Message))
	}
	stop()

	// Date behind.
	e.fresh()
	r := valid(api.SwitchCommandRequest{ID: "ran-before", Command: api.SwitchCommandReboot})
	r.IssuedAt = ptrTo(metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second)))
	e.setRunning(r, time.Now().Add(-2*time.Minute), "boot-a")
	shift.Store(int64(-3 * time.Hour))
	fc = &fakeCommander{boot: "boot-b"}
	_, stop = e.startConfig(fc, nopApplier{}, func(c *Config) {
		c.Endpoint = ep
		c.Elapsed = func() time.Duration { return time.Minute }
	})
	st = e.waitFor(r.ID)
	stop()
	shift.Store(0)
	if strings.Contains(st.Message, "never started") || st.Reason != api.SwitchCommandReasonInterrupted || !strings.Contains(st.Message, "cannot tell") || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot issued before the switchlet started, found Running with a Date 3h behind: runs %v, %s %s: %s", fc.runs(), st.Phase, st.Reason, firstLine(st.Message))
	}
	if got, err := newExecutedRecord(e.record).Lookup(r.ID); err != nil || got != nil {
		t.Fatalf("a Reboot the switch could not judge was recorded: %+v %v", got, err)
	}

	// Record gone back.
	e.fresh()
	before := time.Now()
	old := readRecord(t, e.record)
	reboot := valid(api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot})
	if err := e.issue(reboot); err != nil {
		t.Fatal(err)
	}
	fc = &fakeCommander{boot: "boot-a"}
	e.start(fc)
	if st := e.waitFor("boot-1"); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("boot-1: %+v", st)
	}
	// The older copy comes back while the same switchlet runs.
	tmp := filepath.Join(e.record, "restore.tmp")
	if err := os.WriteFile(tmp, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(e.record, executedRecordFile)); err != nil {
		t.Fatal(err)
	}
	// The same request again, on a SwitchCommand created again.
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)},
		Spec: api.SwitchCommandSpec{Request: &reboot}}); err != nil {
		t.Fatal(err)
	}
	st = e.waitFor("boot-1")
	if st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonRecordUnavailable || !strings.Contains(st.Message, "trusted from") || len(fc.runs()) != 1 {
		t.Fatalf("the Reboot that ran, after the record went back: runs %v, %s %s: %s", fc.runs(), st.Phase, st.Reason, firstLine(st.Message))
	}
	since, err := newExecutedRecord(e.record).Since()
	if err != nil || since.Before(before.Add(-time.Minute)) {
		t.Fatalf("the record was not rebased: since %v %v", since, err)
	}
	// The record is usable: the next Reboot is judged by its since, not
	// refused as a record that went back.
	if err := e.issue(valid(api.SwitchCommandRequest{ID: "boot-2", Command: api.SwitchCommandReboot})); err != nil {
		t.Fatal(err)
	}
	if st := e.waitFor("boot-2"); st.Reason != api.SwitchCommandReasonRecordUnavailable || !strings.Contains(st.Message, "trusted from") || strings.Contains(st.Message, "went back") {
		t.Fatalf("a Reboot after the rebase: %s %s: %s", st.Phase, st.Reason, firstLine(st.Message))
	}
}

// The estimated start of the switchlet never lies after a reading: a
// reading that was ahead (here 3 hours) refuses Reboots for at most
// startMargin once kube-apiserver's clock is right again.
//
// Before, the latest estimate counted for the rest of the process, and a
// Reboot was refused for 3h7m.
func TestStartEstimateIsBounded(t *testing.T) {
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec := newExecutedRecord(filepath.Join(privateTempDir(t), "commands"))
	rec.elapsed = func() time.Duration { return time.Hour }
	if got := rec.observe(S.Add(3 * time.Hour)); !got.Equal(S.Add(2 * time.Hour)) {
		t.Fatalf("estimate from a reading 3h ahead: %v", got)
	}
	if got := rec.observe(S); got.After(S) {
		t.Fatalf("the estimated start %v lies after a later reading %v", got, S)
	}
	if got := rec.observe(S.Add(-30 * time.Minute)); !got.Equal(S.Add(-30 * time.Minute)) {
		t.Fatalf("estimate after a reading 30m behind it: %v", got)
	}
	// A reading that lags by less than the uptime lowers nothing.
	if got := rec.observe(S.Add(-29 * time.Minute)); !got.Equal(S.Add(-30 * time.Minute)) {
		t.Fatalf("a lagging reading changed the estimate: %v", got)
	}
}

// rebase moves since only forward; Create keeps an existing record.
func TestRebaseMovesSinceOnlyForward(t *testing.T) {
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec := newExecutedRecord(filepath.Join(privateTempDir(t), "commands"))
	if _, err := rec.Create(S); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ rebase, want time.Time }{{S.Add(-time.Hour), S}, {S.Add(time.Hour), S.Add(time.Hour)}, {S, S.Add(time.Hour)}} {
		if err := rec.rebase(tc.rebase); err != nil {
			t.Fatal(err)
		}
		if since, err := rec.Since(); err != nil || !since.Equal(tc.want) {
			t.Fatalf("rebase(%v): since %v %v, want %v", tc.rebase, since, err, tc.want)
		}
	}
	if created, err := rec.Create(S.Add(2 * time.Hour)); created || err != nil {
		t.Fatalf("Create over an existing record: %v %v", created, err)
	}
}

// A record's since is the latest of the readings, not the first, and every
// reading is taken into the start estimate; the first error ends it.
func TestLatestReading(t *testing.T) {
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	readings := []time.Time{S, S.Add(2 * time.Second), S.Add(time.Second)}
	var observed []time.Time
	i := 0
	got, err := latestReading(3, func() (time.Time, error) { i++; return readings[i-1], nil }, func(t time.Time) { observed = append(observed, t) })
	if err != nil || !got.Equal(S.Add(2*time.Second)) || len(observed) != 3 {
		t.Fatalf("latest of %v: %v %v, observed %v", readings, got, err, observed)
	}
	i = 0
	fail := errors.New("no clock")
	if _, err := latestReading(3, func() (time.Time, error) {
		i++
		if i == 2 {
			return time.Time{}, fail
		}
		return S, nil
	}, func(time.Time) {}); !errors.Is(err, fail) || i != 2 {
		t.Fatalf("error at the second reading: %v after %d", err, i)
	}
}

// A full record drops the entry of a request the switch never started
// first, as documented, before an older entry that is droppable too.
func TestEvictableDropsNeverStartedFirst(t *testing.T) {
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	expired := entryFor(rebootRequest(S.Add(-3*time.Hour)), "uid", "boot", S.Add(-3*time.Hour))
	never := neverStartedEntry(rebootRequest(S), "uid", S)
	if i := evictable([]executedEntry{expired, never}, S); i != 1 {
		t.Fatalf("dropped entry %d, want the never-started one", i)
	}
	if i := evictable([]executedEntry{expired}, S); i != 0 {
		t.Fatalf("dropped entry %d, want the expired one", i)
	}
}

// While another process holds the record's lock (a second switchlet that
// shares the directory), a Reboot is refused with a reason instead of
// waiting for good; once the lock is released, as the kernel does when the
// process holding it ends, the record is usable again.
func TestLockedRecordFailsClosed(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	a, b := newExecutedRecord(dir), newExecutedRecord(dir)
	a.lockWait = 50 * time.Millisecond
	if _, err := a.Create(S.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	d, err := b.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.lock(d); err != nil {
		t.Fatal(err)
	}
	x := rebootRequest(S)
	if _, err := a.admits(x, S); !errors.Is(err, errRecordLocked) {
		t.Fatalf("admits with the lock held elsewhere: %v", err)
	}
	if err := a.Add(entryFor(x, "uid", "boot", S), S); !errors.Is(err, errRecordLocked) {
		t.Fatalf("Add with the lock held elsewhere: %v", err)
	}
	_ = d.Close()
	if _, err := a.admits(x, S); err != nil {
		t.Fatal(err)
	}
	if err := a.Add(entryFor(x, "uid", "boot", S), S); err != nil {
		t.Fatal(err)
	}
}

// At startup without a record, the switchlet warns when the record
// directory had to be created (a container without the host directory
// mounted) or when the default directory of earlier releases holds a
// record, which is not migrated.
func TestRecordLocationWarning(t *testing.T) {
	base := privateTempDir(t)
	dir, legacy := filepath.Join(base, "commands"), filepath.Join(base, "legacy")
	if w := recordLocationWarning(dir, legacy); !strings.Contains(w, "does not exist") || !strings.Contains(w, "mount it from the host") || strings.Contains(w, "earlier releases") {
		t.Fatalf("missing directory: %q", w)
	}
	if _, err := newExecutedRecord(legacy).Create(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if w := recordLocationWarning(dir, legacy); !strings.Contains(w, "earlier releases") || !strings.Contains(w, legacy) || strings.Contains(w, "does not exist") {
		t.Fatalf("record at the old default: %q", w)
	}
	// kubermatic-labs/sonic-operator#129: an upgraded switch starts with a
	// new record, which refuses Reboots for a while; the warning says so.
	if w := recordLocationWarning(dir, legacy); !strings.Contains(w, "refuses every Reboot issued before") || !strings.Contains(w, freshRecordMargin.String()) {
		t.Fatalf("the warning about the old default does not say that Reboots are refused for %s: %q", freshRecordMargin, w)
	}
	if w := recordLocationWarning(legacy, legacy); w != "" {
		t.Fatalf("record directory that exists: %q", w)
	}
}

// kubermatic-labs/sonic-operator#128: two processes that share the record
// and rebase it in turn do not take each other's rebase for a record that
// went back, so they do not move its since forward, and refuse Reboots, over
// and over. A rebase names the state it started from (Parents); a record
// that really went back is still noticed.
func TestRebaseByAnotherProcessIsNotARecordThatWentBack(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	a, b := newExecutedRecord(dir), newExecutedRecord(dir)
	if _, err := a.Create(S.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	x := rebootRequest(S)
	if err := a.Add(entryFor(x, "uid", "boot", S), S); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lookup(x.ID); err != nil {
		t.Fatal(err)
	}
	// Both have seen the record; A rebases it (as for a record of an
	// earlier release), B reads it next, and so on.
	for i := range maxRecordParents + 3 {
		if err := a.rebase(S.Add(time.Duration(i) * time.Minute)); err != nil {
			t.Fatal(err)
		}
		if e, err := b.Lookup(x.ID); err != nil || e == nil {
			t.Fatalf("round %d: B takes A's rebase for a record that went back: %v", i, err)
		}
		if err := b.rebase(S.Add(time.Duration(i) * time.Minute)); err != nil {
			t.Fatal(err)
		}
		if e, err := a.Lookup(x.ID); err != nil || e == nil {
			t.Fatalf("round %d: A takes B's rebase for a record that went back: %v", i, err)
		}
	}
	f, err := a.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Parents) != maxRecordParents {
		t.Fatalf("parents: %d", len(f.Parents))
	}

	// A record that went back to an older copy is noticed, also when a
	// rebase of that older copy follows.
	d, err := a.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	older := f
	older.Entries = nil
	older.Seq = f.Seq - 1
	older.Parents = nil
	data, _ := json.Marshal(older)
	if err := writeAt(d, executedRecordFile, data); err != nil {
		t.Fatal(err)
	}
	c := newExecutedRecord(dir)
	if err := c.rebase(S); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Lookup(x.ID); !errors.Is(err, errRecordBehind) {
		t.Fatalf("a record rebased from an older copy is not taken for one that went back: %v", err)
	}
}
