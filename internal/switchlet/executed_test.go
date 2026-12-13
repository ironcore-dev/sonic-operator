// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// fakeClock is a clock tests set and step.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// privateTempDir is t.TempDir with mode 0700: with a umask of 002 it is
// group-writable, and the record refuses a parent like that.
func privateTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// initRecord creates the record in dir as an earlier release did: without a
// creation time, so that it refuses no request for being new.
func initRecord(t *testing.T, dir string, entries ...executedEntry) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := newExecutedRecord(dir).openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if err := (&executedRecord{dir: dir}).store(d, executedFile{Version: executedRecordVersion, Entries: entries}); err != nil {
		t.Fatal(err)
	}
}

func readRecord(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, executedRecordFile))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The record is created private, survives a new process (a new
// executedRecord on the same directory), refuses a recorded id, keeps an
// entry whatever the clock says, and fails closed on a file others can read
// and on a record that does not exist.
func TestExecutedRecord(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	req := rebootRequest(now)
	r := newExecutedRecord(dir)
	if e, err := r.Lookup("boot-1"); !errors.Is(err, errRecordMissing) || e != nil {
		t.Fatalf("no record: %+v %v", e, err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("a read created the directory: %v", err)
	}
	if created, err := r.Create(now); err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	if created, err := r.Create(now.Add(time.Hour)); err != nil || created {
		t.Fatalf("create again: %v %v", created, err)
	}
	if since, err := r.Since(); err != nil || !since.Equal(now) {
		t.Fatalf("since: %v %v", since, err)
	}
	if err := r.Add(entryFor(req, "uid-1", "boot-a", now), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory: %v %v", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Join(dir, executedRecordFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", info.Mode(), err)
	}
	for _, leftover := range []string{executedRecordFile + ".tmp", executedRecordProbe} {
		if _, err := os.Stat(filepath.Join(dir, leftover)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind: %v", leftover, err)
		}
	}

	// A new process, also after a reboot.
	r = newExecutedRecord(dir)
	e, err := r.Lookup("boot-1")
	if err != nil || e == nil || e.BootID != "boot-a" || e.UID != "uid-1" || !e.NotAfter.Equal(req.NotAfter.Time) {
		t.Fatalf("after a restart: %+v %v", e, err)
	}
	if err := r.Add(entryFor(req, "uid-2", "boot-b", now), now); err == nil || !strings.Contains(err.Error(), "already recorded") {
		t.Fatalf("second add of boot-1: %v", err)
	}

	// Fail closed: a record others can read, and no record at all.
	if err := os.Chmod(filepath.Join(dir, executedRecordFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Lookup("boot-1"); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("0644 record: %v", err)
	}
	var none *executedRecord
	if _, err := none.Lookup("boot-1"); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("no record: %v", err)
	}
	if err := none.Add(entryFor(req, "", "", now), now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("no record: %v", err)
	}
	if err := none.Usable(now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("no record: %v", err)
	}
}

// A version 1 record of an earlier release, with its keepUntil, is read as
// it is: nothing is dropped, and it refuses no request for being new.
func TestExecutedRecordOfAnEarlierRelease(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"version":1,"entries":[{"id":"old-1","command":"Reboot","issuedAt":"2020-01-01T00:00:00Z","notAfter":"2020-01-01T00:05:00Z","keepUntil":"2020-01-01T01:05:00Z","startedAt":"2020-01-01T00:00:01Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, executedRecordFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newExecutedRecord(dir)
	if e, err := r.Lookup("old-1"); err != nil || e == nil {
		t.Fatalf("entry of an earlier release: %+v %v", e, err)
	}
	if since, err := r.Since(); err != nil || !since.IsZero() {
		t.Fatalf("since: %v %v", since, err)
	}
	now := time.Now()
	if _, err := r.admits(rebootRequest(now), now); err != nil {
		t.Fatalf("a record of an earlier release refuses a request: %v", err)
	}
}

func rebootRequest(now time.Time) *api.SwitchCommandRequest {
	return &api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: now.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: now.Add(4 * time.Minute)}}
}

// The record directory is created with its missing parents, as the flag
// help and the docs say: on a switch without /var/lib/sonic-operator a
// Reboot is not refused for it. Every created component is private.
func TestExecutedRecordCreatesMissingParents(t *testing.T) {
	base := privateTempDir(t)
	dir := filepath.Join(base, "sonic-operator", "switchlet-commands")
	now := time.Now()
	r := newExecutedRecord(dir)
	if _, err := r.Create(now.Add(-time.Hour)); err != nil {
		t.Fatalf("record with a missing parent directory is unusable: %v", err)
	}
	if err := r.Usable(now); err != nil {
		t.Fatalf("record with a missing parent directory is unusable: %v", err)
	}
	if err := r.Add(entryFor(rebootRequest(now), "uid", "boot-a", now), now); err != nil {
		t.Fatalf("record with a missing parent directory is unusable: %v", err)
	}
	for _, p := range []string{filepath.Join(base, "sonic-operator"), dir} {
		if info, err := os.Lstat(p); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", p, info, err)
		}
	}
}

// The path to the record is refused when a component is a symbolic link,
// a parent its group or everyone can write to (without the sticky bit),
// or a component owned by another user; the directory itself must be 0700
// and the agent's, and so must the record file. / is checked like any
// other component.
func TestExecutedRecordPathIsChecked(t *testing.T) {
	now := time.Now()
	base := privateTempDir(t)

	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	mkdir := func(name string, mode os.FileMode) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	open := mkdir("open", 0o777)
	group := mkdir("group", 0o770)
	groupRead := mkdir("group-read", 0o750)
	sticky := mkdir("sticky", 0o777|os.ModeSticky)
	for _, tc := range []struct {
		dir  string
		want string
	}{
		{filepath.Join(link, "commands"), "symbolic link"},
		{link, "symbolic link"},
		{filepath.Join(open, "commands"), "can be written by its group or by everyone"},
		{filepath.Join(group, "commands"), "can be written by its group or by everyone"},
		{"/", "must be a directory with mode 0700"},
	} {
		if _, err := newExecutedRecord(tc.dir).Create(now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.dir, err)
		}
		if err := newExecutedRecord(tc.dir).Usable(now); !errors.Is(err, ErrRecordUnavailable) {
			t.Errorf("%s: %v", tc.dir, err)
		}
	}
	for _, ok := range []string{filepath.Join(sticky, "commands"), filepath.Join(groupRead, "commands")} {
		if _, err := newExecutedRecord(ok).Create(now); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}

	// Owned by another user: the directory, then the record file.
	dir := filepath.Join(base, "mine")
	r := newExecutedRecord(dir)
	if _, err := r.Create(now); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(entryFor(rebootRequest(now), "uid", "boot-a", now), now); err != nil {
		t.Fatal(err)
	}
	orig := processUID
	t.Cleanup(func() { processUID = orig })
	other := orig() + 1
	processUID = func() uint32 { return other }
	if _, err := r.Lookup("boot-1"); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), fmt.Sprintf("(uid %d)", other)) {
		t.Fatalf("a directory of another user: %v", err)
	}
	processUID = orig
	// A record file of another user in the agent's directory.
	if os.Geteuid() == 0 {
		if err := os.Chown(filepath.Join(dir, executedRecordFile), 65534, 65534); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Lookup("boot-1"); !errors.Is(err, ErrRecordUnavailable) {
			t.Fatalf("a record file of another user: %v", err)
		}
		return
	}
	d, err := r.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := readRecordFile(d); err != nil {
		t.Fatal(err)
	}
	processUID = func() uint32 { return other }
	if _, err := readRecordFile(d); err == nil || !strings.Contains(err.Error(), "owned by the agent's user") {
		t.Fatalf("a record file of another user: %v", err)
	}
}

// A parent of the record directory that its group can write to is refused:
// a member of the group (not the agent) could rename the record directory
// away. And a record directory that was renamed away anyway (by root or
// the agent's user) is a missing record, never an empty one.
//
// Before, only a parent everyone could write to was refused, and the
// switchlet then created a new, empty record in place of the renamed one.
func TestRecordGroupWritableParentIsRefused(t *testing.T) {
	parent := filepath.Join(privateTempDir(t), "state")
	if err := os.Mkdir(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "commands")
	r := newExecutedRecord(dir)
	now := time.Now()
	if _, err := r.Create(now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "group") {
		t.Fatalf("a group-writable parent was accepted: %v", err)
	}
	if err := r.Usable(now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("a group-writable parent was accepted: %v", err)
	}

	// A private parent: the record works; once its directory is renamed
	// away, it is missing, not empty.
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Create(now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	req := rebootRequest(now)
	if err := r.Add(entryFor(req, "uid", "boot-a", now), now); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	if e, err := r.Lookup(req.ID); e != nil || !errors.Is(err, errRecordMissing) {
		t.Fatalf("a record renamed away reads as %+v %v", e, err)
	}
	// A new record is created only with kube-apiserver's clock, and refuses
	// every request issued before it (see admits).
	if created, err := r.admits(req, now); !created || !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "may have run against an earlier record") {
		t.Fatalf("a request issued before the new record: %v %v", created, err)
	}
	later := rebootRequest(now.Add(freshRecordMargin + 2*time.Minute))
	if _, err := r.admits(later, now.Add(freshRecordMargin+2*time.Minute)); err != nil {
		t.Fatalf("a request issued after the new record: %v", err)
	}
}

// Reading the record never changes it, whatever the clock: a step of the
// switch's clock forward (an RTC that is hours off after a boot, until NTP
// corrects it) does not erase an entry, and the id stays refused once the
// clock is correct again.
//
// Before, Usable, which ran at every start of the switchlet, wrote back
// the record without the entries that looked expired on the switch's clock.
func TestRecordEntrySurvivesForwardClockStep(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	r := newExecutedRecord(dir)
	real := time.Now()
	if _, err := r.Create(real.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	req := rebootRequest(real)
	if err := r.Add(entryFor(req, "uid", "boot-a", real), real); err != nil {
		t.Fatal(err)
	}
	before := readRecord(t, dir)
	// The switch's clock is 3h ahead, and even a time taken for
	// kube-apiserver's: reads and checks do not write.
	for _, at := range []time.Time{real.Add(3 * time.Hour), real.Add(-3 * time.Hour), {}} {
		if err := r.Usable(at); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Lookup(req.ID); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(before, readRecord(t, dir)) {
		t.Fatal("a read of the record changed it")
	}
	// NTP corrected the clock: the request is still within its validity.
	if e, err := r.Lookup(req.ID); err != nil || e == nil {
		t.Fatalf("the record entry of Reboot %s was erased by a forward clock step: %+v %v", req.ID, e, err)
	}
}

// A full record refuses a new id unless one of its entries provably cannot
// be replayed: kube-apiserver's clock, as this process read it, is more than
// executedRecordMargin past its notAfter. That entry, the oldest such, is
// dropped then. Entries without a notAfter, and entries that started or were
// issued "after" that clock, are never dropped. Without such a clock nothing
// is dropped.
func TestExecutedRecordEviction(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(privateTempDir(t), "commands")
	var entries []executedEntry
	for i := range maxExecutedRecords {
		e := executedEntry{ID: fmt.Sprintf("old-%d", i), Command: api.SwitchCommandReboot, IssuedAt: now.Add(-time.Minute), NotAfter: now.Add(4 * time.Minute), StartedAt: now}
		switch i {
		case 0:
			e.NotAfter, e.IssuedAt = time.Time{}, time.Time{} // no validity
		case 1:
			e.StartedAt = now.Add(48 * time.Hour) // started "in the future"
		case 2:
			e.IssuedAt = now.Add(48 * time.Hour)
		}
		entries = append(entries, e)
	}
	initRecord(t, dir, entries...)
	r := newExecutedRecord(dir)
	next := entryFor(rebootRequest(now), "", "", now)
	next.ID = "new"
	past := now.Add(4*time.Minute + executedRecordMargin)
	for _, verified := range []time.Time{{}, now, past} {
		if err := r.Usable(verified); !errors.Is(err, errRecordFull) {
			t.Fatalf("full record at %v: %v", verified, err)
		}
		if err := r.Add(next, verified); !errors.Is(err, errRecordFull) {
			t.Fatalf("full record at %v: %v", verified, err)
		}
	}
	if !bytes.Contains(readRecord(t, dir), []byte(`"old-3"`)) {
		t.Fatal("an entry was dropped")
	}
	later := past.Add(time.Second)
	if err := r.Usable(later); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(next, later); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"old-0": true, "old-1": true, "old-2": true, "old-3": false, "old-4": true, "new": true} {
		if e, err := r.Lookup(id); err != nil || (e != nil) != want {
			t.Errorf("%s: %+v %v, want present %v", id, e, err, want)
		}
	}
}

// A record that cannot be written is found unusable before the request is
// written as Running; Usable does not write the record itself.
func TestExecutedRecordUsable(t *testing.T) {
	now := time.Now()
	dir := filepath.Join(privateTempDir(t), "commands")
	r := newExecutedRecord(dir)
	if _, err := r.Create(now); err != nil {
		t.Fatal(err)
	}
	if err := r.Usable(now); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := r.Usable(now); !errors.Is(err, ErrRecordUnavailable) {
			t.Fatalf("read-only directory: %v", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.writeFault = func() error { return errors.New("disk full") }
	if err := r.Usable(now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("failing writes: %v", err)
	}
	if err := r.Add(entryFor(rebootRequest(now), "", "", now), now); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("failing writes: %v", err)
	}
	r.writeFault = nil
	if err := r.Add(entryFor(rebootRequest(now), "", "", now), now); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(entryFor(rebootRequest(now), "", "", now), now); !errors.Is(err, errAlreadyRecorded) {
		t.Fatalf("recorded id: %v", err)
	}
}

// What the switchlet writes to status fits the CRD's bounds.
func TestFitCommandStatus(t *testing.T) {
	st := fitCommandStatus(api.SwitchCommandStatus{Message: strings.Repeat("m", 5000), BootID: "boot\n", ExecutedBy: "switch:leaf:t:1\x1b" + strings.Repeat("x", 400)})
	if len(st.Message) != commandMessageLimit || !strings.HasSuffix(st.Message, "...") {
		t.Fatalf("message: %d", len(st.Message))
	}
	if st.BootID != "" {
		t.Fatalf("boot ID: %q", st.BootID)
	}
	if len(st.ExecutedBy) != maxExecutedBy || strings.ContainsRune(st.ExecutedBy, 0x1b) || !strings.HasSuffix(st.ExecutedBy, "...") {
		t.Fatalf("executedBy: %q", st.ExecutedBy)
	}
	ok := api.SwitchCommandStatus{Message: "fine", BootID: "6f1c3c1e-0000-4000-8000-00000000000a", ExecutedBy: "switch:leaf:t:1"}
	if got := fitCommandStatus(ok); got != ok {
		t.Fatalf("changed a status that fits: %+v", got)
	}
}

// A model of the switch's use of its record, driven by seeded random
// sequences of: requests issued and replayed, restarts of the switchlet,
// steps of the switch's clock by hours either way and their correction by
// NTP, a full record, failing writes, and a lost record. Every attempt to
// run a Reboot goes through the switchlet's checks in its order (the
// record, the validity on the switch's clock, kube-apiserver's clock, the
// record's admits, Add before the run). Asserted after every step: no id
// runs twice, and an id the record holds is never reported absent while
// kube-apiserver's clock would still admit it.
func TestRecordModel(t *testing.T) {
	seeds := 16
	if testing.Short() {
		seeds = 4
	}
	ran, replays := 0, 0
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r, p := runRecordModel(t, uint64(seed), 200)
			ran, replays = ran+r, replays+p
		})
	}
	// Not vacuous: requests ran, and ids that ran were replayed.
	if ran < seeds || replays < seeds {
		t.Fatalf("the model ran %d requests and replayed %d: it tests too little", ran, replays)
	}
}

type modelRequest struct {
	req api.SwitchCommandRequest
	// recordedIn is the generation of the record the id was added to, or
	// -1.
	recordedIn int
	runs       int
}

func runRecordModel(t *testing.T, seed uint64, steps int) (ran, replays int) {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	dir := filepath.Join(privateTempDir(t), "commands")
	server := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	offset := time.Duration(0) // the switch's clock minus kube-apiserver's
	rec := newExecutedRecord(dir)
	generation := 0 // of the record: a lost record starts a new one
	if _, err := rec.Create(server.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	faults := 0
	fault := func() error {
		if faults > 0 {
			faults--
			return errors.New("injected write failure")
		}
		return nil
	}
	rec.writeFault = fault
	var reqs []*modelRequest
	issue := func() *modelRequest {
		issuer := server.Add(time.Duration(rng.IntN(61)-30) * time.Second).Truncate(time.Second)
		validity := time.Duration(1+rng.IntN(3600)) * time.Second
		m := &modelRequest{recordedIn: -1, req: api.SwitchCommandRequest{ID: fmt.Sprintf("r%d", len(reqs)), Command: api.SwitchCommandReboot,
			IssuedAt: &metav1.Time{Time: issuer}, NotAfter: &metav1.Time{Time: issuer.Add(validity)}}}
		reqs = append(reqs, m)
		return m
	}
	// attempt is the switchlet's admission of a Reboot (see admitCommand
	// and SyncCommand), with kube-apiserver's clock read without delay.
	attempt := func(m *modelRequest) {
		req := &m.req
		switchNow := server.Add(offset)
		if e, err := rec.Lookup(req.ID); e != nil || (err != nil && !errors.Is(err, errRecordMissing)) {
			return
		}
		if switchcommand.CheckValidity(req, switchNow) != nil || switchcommand.CheckServerClock(req, switchNow, server, time.Second) != nil {
			return
		}
		if _, err := rec.admits(req, server); err != nil {
			return
		}
		if err := rec.Add(entryFor(req, "uid", "boot", switchNow), server); err != nil {
			return
		}
		m.recordedIn = generation
		m.runs++
		ran++
		if m.runs > 1 {
			t.Fatalf("seed %d: Reboot %s ran twice (server %s, switch clock offset %s)", seed, req.ID, server, offset)
		}
	}
	fill := func() {
		d, err := rec.openDir(false)
		if err != nil {
			return
		}
		defer func() { _ = d.Close() }()
		f, err := rec.loadIn(d)
		if err != nil {
			return
		}
		for i := 0; len(f.Entries) < maxExecutedRecords; i++ {
			n := server.Add(time.Duration(rng.IntN(7200)-3600) * time.Second)
			f.Entries = append(f.Entries, executedEntry{ID: fmt.Sprintf("fill-%d-%d", generation, len(f.Entries)), Command: api.SwitchCommandReboot,
				IssuedAt: n.Add(-time.Minute), NotAfter: n, StartedAt: n.Add(offset)})
		}
		saved := rec.writeFault
		rec.writeFault = nil
		_ = rec.store(d, f)
		rec.writeFault = saved
	}
	for step := range steps {
		switch op := rng.IntN(100); {
		case op < 30:
			attempt(issue())
		case op < 50 && len(reqs) > 0:
			if m := reqs[rng.IntN(len(reqs))]; m.runs > 0 {
				replays++
				attempt(m) // a replay
			}
		case op < 58:
			_, _ = rec.Lookup(fmt.Sprintf("r%d", rng.IntN(len(reqs)+1)))
			_ = rec.Usable(server.Add(offset)) // must not write, whatever the time
		case op < 64:
			// The switchlet restarts.
			rec = newExecutedRecord(dir)
			rec.writeFault = fault
		case op < 72:
			offset += time.Duration(rng.IntN(13)-6) * time.Hour
		case op < 78:
			offset = time.Duration(rng.IntN(5)-2) * time.Second // NTP
		case op < 81:
			fill()
		case op < 86:
			faults = 1 + rng.IntN(3)
		case op < 87:
			// The record is lost; the next admission creates a new one.
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			generation++
		default:
			server = server.Add(time.Duration(rng.IntN(7200)) * time.Second)
		}
		for _, m := range reqs {
			if m.recordedIn != generation || server.After(m.req.NotAfter.Add(time.Second)) {
				continue
			}
			if e, err := rec.Lookup(m.req.ID); e == nil && err == nil {
				t.Fatalf("seed %d step %d: Reboot %s, recorded and still within its validity on kube-apiserver's clock, is absent from the record", seed, step, m.req.ID)
			}
		}
	}
	return ran, replays
}
