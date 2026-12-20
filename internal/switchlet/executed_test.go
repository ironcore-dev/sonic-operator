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
// it is: nothing is dropped. It has no since, and it may have dropped
// entries early on the switch's clock (keepUntil): it gets a since at the
// first destructive request (or the switchlet's start), and refuses the
// requests issued before it plus freshRecordMargin, like a new record.
//
// Before, such a record refused no request, and a Reboot whose entry the
// earlier release had dropped could run again after an upgrade.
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
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if changed, err := r.admits(rebootRequest(now), now); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(changed, "earlier release") {
		t.Fatalf("a record of an earlier release admits a request issued before it was given a since: %q %v", changed, err)
	}
	if since, err := r.Since(); err != nil || !since.Equal(now) {
		t.Fatalf("since: %v %v", since, err)
	}
	if e, err := r.Lookup("old-1"); err != nil || e == nil {
		t.Fatalf("entry of an earlier release after the since was set: %+v %v", e, err)
	}
	later := now.Add(freshRecordMargin + time.Minute)
	if _, err := r.admits(rebootRequest(later), later); err != nil {
		t.Fatalf("a request issued after the since: %v", err)
	}
}

func rebootRequest(now time.Time) *api.SwitchCommandRequest {
	return &api.SwitchCommandRequest{ID: "boot-1", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: now.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: now.Add(4 * time.Minute)}}
}

// The record directory is created with its missing parents, as the flag
// help and the docs say: on a switch without the record's parent a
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
	if changed, err := r.admits(req, now); changed == "" || !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "may have run against an earlier record") {
		t.Fatalf("a request issued before the new record: %q %v", changed, err)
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
			// Issued "after" every clock below, but not so far that the
			// switch cannot have admitted it (see impossibleIssueMargin).
			e.IssuedAt, e.NotAfter = now.Add(61*time.Minute), now.Add(65*time.Minute)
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

// An entry that cannot make a request run twice may be dropped from a full
// record at any time: the entry of a request the switch never started, and
// one issued so far after kube-apiserver's clock that the switch cannot
// have admitted it (an earlier release recorded requests found Running
// without checking them). An entry issued in the future by less than that
// is kept.
//
// Before, an entry with issuedAt and notAfter in 2100, which status written
// Running by anyone with switchcommands/status made the switch record, was
// never dropped, and 256 of them refused every Reboot for good.
func TestNeverStartedEntryIsDroppable(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	forged := &api.SwitchCommandRequest{ID: "forged", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: far}, NotAfter: &metav1.Time{Time: far.Add(time.Hour)}}
	// As an earlier release recorded it (entryFor, the switch's clock).
	if i := evictable([]executedEntry{entryFor(forged, "uid", "", now)}, now.Add(48*time.Hour)); i != 0 {
		t.Fatalf("an entry issued in %s, which the switch cannot have admitted, cannot be dropped: %d", far, i)
	}
	// As this release records it: droppable without any clock.
	if i := evictable([]executedEntry{neverStartedEntry(forged, "uid", time.Time{})}, time.Time{}); i != 0 {
		t.Fatalf("a never-started entry cannot be dropped: %d", i)
	}
	near := entryFor(rebootRequest(now.Add(impossibleIssueMargin-time.Minute)), "uid", "", now)
	if i := evictable([]executedEntry{near}, now); i != -1 {
		t.Fatalf("an entry the switch may have admitted before kube-apiserver's clock stepped back was dropped: %d", i)
	}
}

// A record that comes back older while the switchlet runs (a backup or an
// older copy restored over it) has lost the entries written since: it is
// not trusted as complete. The switch refuses the Reboot that ran, and the
// record is trusted again only from kube-apiserver's clock on.
//
// Before, the older copy was read like the current one, and a Reboot that
// ran was admitted again within its validity.
func TestRolledBackRecordRefusesReplay(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec := newExecutedRecord(dir)
	if _, err := rec.Create(S.Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	snapshot := readRecord(t, dir) // the other image's copy
	req := &api.SwitchCommandRequest{ID: "boot-y", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: S.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: S.Add(59 * time.Minute)}}
	runs := 0
	attempt := func(server time.Time) {
		if e, err := rec.Lookup(req.ID); e != nil || (err != nil && !errors.Is(err, errRecordMissing)) {
			return
		}
		if switchcommand.CheckValidity(req, server) != nil || switchcommand.CheckServerClock(req, server, server, time.Second) != nil {
			return
		}
		if _, err := rec.admits(req, server); err != nil {
			return
		}
		if err := rec.Add(entryFor(req, "uid", "boot-1", server), server); err != nil {
			return
		}
		runs++
	}
	attempt(S)
	// The record comes back as the older copy.
	if err := os.WriteFile(filepath.Join(dir, executedRecordFile), snapshot, 0o600); err != nil {
		t.Fatal(err)
	}
	attempt(S.Add(10 * time.Minute))
	if runs != 1 {
		t.Fatalf("Reboot %s ran %d times: a record that came back older is trusted as complete", req.ID, runs)
	}
	// The switchlet's own path (admitCommand) rebases the record and
	// refuses the request; a request issued later runs.
	if _, err := rec.Lookup(req.ID); !errors.Is(err, errRecordBehind) {
		t.Fatalf("a record that went back: %v", err)
	}
	if changed, err := rec.admits(req, S.Add(10*time.Minute)); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(changed, "went back") {
		t.Fatalf("a record that went back admits the Reboot that ran: %q %v", changed, err)
	}
	later := S.Add(10*time.Minute + freshRecordMargin + time.Minute)
	if _, err := rec.admits(rebootRequest(later), later); err != nil {
		t.Fatalf("a request issued after the rebase: %v", err)
	}
}

// A record lost and created again from the Date of a kube-apiserver
// replica whose clock is behind (here 11 minutes, within the hour the
// record tolerates) still refuses a Reboot that ran against the lost one.
//
// Before, the margin after a new record's creation was 7 minutes, and that
// Reboot ran twice.
func TestNewRecordRefusesReplayWhenServerClockLaggedAtCreation(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC) // true kube-apiserver time
	rec := newExecutedRecord(dir)
	if _, err := rec.Create(S.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	req := &api.SwitchCommandRequest{ID: "boot-x", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: S.Add(-time.Minute)}, NotAfter: &metav1.Time{Time: S.Add(59 * time.Minute)}}
	runs := 0
	attempt := func(server, switchNow time.Time) {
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
		runs++
	}
	attempt(S, S)
	if runs != 1 {
		t.Fatalf("setup: the Reboot did not run (%d)", runs)
	}
	// S+3min: the record is lost and created again from the Date of a
	// replica 11 minutes behind.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	rec = newExecutedRecord(dir)
	if _, err := rec.Create(S.Add(3*time.Minute - 11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// S+5min: the same request is replayed; a correct replica answers.
	attempt(S.Add(5*time.Minute), S.Add(5*time.Minute))
	if runs > 1 {
		t.Fatalf("Reboot %s ran %d times: a new record created from a kube-apiserver Date 11m behind admitted a replay", req.ID, runs)
	}
}

// A Reboot issued before this switchlet process started is refused,
// whatever the record holds: across processes, the record may have come
// back as an older copy (another SONiC image, a restored snapshot or
// backup) and lack it. The start is estimated on kube-apiserver's clock
// from the latest of the readings and a monotonic clock; a reading that
// lags does not lower it.
func TestRebootIssuedBeforeTheSwitchletStartedIsRefused(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec := newExecutedRecord(dir)
	if _, err := rec.Create(S.Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The switchlet started at S-3m (true time); the times passed to
	// admits are kube-apiserver's clock.
	start := S.Add(-3 * time.Minute)
	trueNow := S
	rec.elapsed = func() time.Duration { return trueNow.Sub(start) }
	// The record came back without boot-z, which ran at S-4m in the
	// switchlet before.
	ran := &api.SwitchCommandRequest{ID: "boot-z", Command: api.SwitchCommandReboot,
		IssuedAt: &metav1.Time{Time: S.Add(-5 * time.Minute)}, NotAfter: &metav1.Time{Time: S.Add(50 * time.Minute)}}
	if _, err := rec.admits(ran, S); !errors.Is(err, ErrRecordUnavailable) || !strings.Contains(err.Error(), "switchlet started") {
		t.Fatalf("a Reboot issued before the switchlet started was admitted: %v", err)
	}
	// A lagging reading later does not lower the estimate (a reading the
	// switch checked lags by at most about ClockSkew; one that lags by more
	// than the process's uptime bounds it, see TestStartEstimateIsBounded).
	trueNow = S.Add(time.Minute)
	if _, err := rec.admits(ran, S.Add(-2*time.Minute)); !errors.Is(err, ErrRecordUnavailable) {
		t.Fatalf("a lagging reading lowered the switchlet's start: %v", err)
	}
	// Issued after the start plus startMargin: it runs.
	trueNow = start.Add(startMargin + 2*time.Minute)
	fresh := rebootRequest(trueNow)
	fresh.ID = "after-start"
	if _, err := rec.admits(fresh, trueNow); err != nil {
		t.Fatalf("a Reboot issued after the switchlet started: %v", err)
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
// NTP, steps of kube-apiserver's clock, a full record and the edge of
// eviction, failing writes, and a lost record. Every attempt to run a
// Reboot goes through the switchlet's checks in its order (the record, the
// validity on the switch's clock, kube-apiserver's clock, the record's
// admits, Add before the run). Asserted after every step: no id runs
// twice, and an id the record holds is never reported absent while
// kube-apiserver's clock would still admit it.
//
// Two variants, one per tolerance the record claims:
//
//   - kube-apiserver's clock steps back and forth by up to 59 minutes
//     against the latest reading, within executedRecordMargin (eviction,
//     a new record);
//   - the record goes back to an older copy, while the switchlet runs and
//     across restarts, and kube-apiserver's clock steps by up to 4m30s,
//     within startMargin.
//
// Before, the model never stepped kube-apiserver's clock back, so dropping
// entries without executedRecordMargin went unnoticed, and the record
// never went back.
func TestRecordModel(t *testing.T) {
	seeds := 16
	if testing.Short() {
		seeds = 4
	}
	for _, rollbacks := range []bool{false, true} {
		ran, replays := 0, 0
		for seed := range seeds {
			t.Run(fmt.Sprintf("rollbacks=%v/%d", rollbacks, seed), func(t *testing.T) {
				r, p := runRecordModel(t, uint64(seed), 300, rollbacks)
				ran, replays = ran+r, replays+p
			})
		}
		// Not vacuous: requests ran, and ids that ran were replayed.
		if ran < seeds || replays < seeds {
			t.Fatalf("rollbacks=%v: the model ran %d requests and replayed %d: it tests too little", rollbacks, ran, replays)
		}
	}
}

type modelRequest struct {
	req api.SwitchCommandRequest
	// recordedIn is the generation of the record the id was added to, or
	// -1.
	recordedIn int
	runs       int
}

func runRecordModel(t *testing.T, seed uint64, steps int, rollbacks bool) (ran, replays int) {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	dir := filepath.Join(privateTempDir(t), "commands")
	// trueNow only moves forward; kube-apiserver's clock is trueNow plus
	// serverOff, which steps within [-maxBack, 0].
	trueNow := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	serverOff, maxBack := time.Duration(0), 59*time.Minute
	if rollbacks {
		maxBack = 4*time.Minute + 30*time.Second
	}
	server := func() time.Time { return trueNow.Add(serverOff) }
	offset := time.Duration(0) // the switch's clock minus kube-apiserver's
	// A switchlet starts with a new record object, at started.
	started := trueNow.Add(-24 * time.Hour)
	newRecord := func() *executedRecord {
		r := newExecutedRecord(dir)
		r.elapsed = func() time.Duration { return trueNow.Sub(started) }
		return r
	}
	rec := newRecord()
	generation := 0 // of the record: a lost record starts a new one
	if _, err := rec.Create(server().Add(-24 * time.Hour)); err != nil {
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
	var snapshot []byte // an older copy of the record
	var reqs []*modelRequest
	issue := func() *modelRequest {
		issuer := server().Add(time.Duration(rng.IntN(61)-30) * time.Second).Truncate(time.Second)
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
		switchNow := server().Add(offset)
		if e, err := rec.Lookup(req.ID); e != nil || (err != nil && !errors.Is(err, errRecordMissing) && !errors.Is(err, errRecordBehind)) {
			return
		}
		if switchcommand.CheckValidity(req, switchNow) != nil || switchcommand.CheckServerClock(req, switchNow, server(), time.Second) != nil {
			return
		}
		if _, err := rec.admits(req, server()); err != nil {
			return
		}
		if err := rec.Add(entryFor(req, "uid", "boot", switchNow), server()); err != nil {
			return
		}
		m.recordedIn = generation
		m.runs++
		ran++
		if m.runs > 1 {
			t.Fatalf("seed %d: Reboot %s ran twice (server %s, offset %s, switch clock offset %s)", seed, req.ID, server(), serverOff, offset)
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
			n := server().Add(time.Duration(rng.IntN(7200)-3600) * time.Second)
			f.Entries = append(f.Entries, executedEntry{ID: fmt.Sprintf("fill-%d-%d", generation, len(f.Entries)), Command: api.SwitchCommandReboot,
				IssuedAt: n.Add(-time.Minute), NotAfter: n, StartedAt: n.Add(offset)})
		}
		saved := rec.writeFault
		rec.writeFault = nil
		_ = rec.store(d, f)
		rec.writeFault = saved
	}
	rollBack := func() {
		if snapshot == nil {
			return
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, executedRecordFile), snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		generation++
	}
	for step := range steps {
		switch op := rng.IntN(100); {
		case op < 28:
			attempt(issue())
		case op < 46 && len(reqs) > 0:
			if m := reqs[rng.IntN(len(reqs))]; m.runs > 0 {
				replays++
				attempt(m) // a replay
			}
		case op < 52:
			_, _ = rec.Lookup(fmt.Sprintf("r%d", rng.IntN(len(reqs)+1)))
			_ = rec.Usable(server().Add(offset)) // must not write, whatever the time
		case op < 62:
			// The switchlet restarts (also with a reboot); with rollbacks,
			// half of the time its record comes back as an older copy.
			started = trueNow
			if rollbacks && rng.IntN(2) == 0 {
				rollBack()
			}
			rec = newRecord()
			rec.writeFault = fault
		case op < 68:
			offset += time.Duration(rng.IntN(13)-6) * time.Hour
		case op < 73:
			offset = time.Duration(rng.IntN(5)-2) * time.Second // NTP
		case op < 76:
			fill()
		case op < 80:
			faults = 1 + rng.IntN(3)
		case op < 81:
			// The record is lost; the next admission creates a new one.
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			generation++
		case op < 84:
			if b, err := os.ReadFile(filepath.Join(dir, executedRecordFile)); err == nil {
				snapshot = b
			}
		case op < 86:
			// An older copy is restored while the switchlet runs.
			if rollbacks {
				rollBack()
			}
		case op < 90:
			// kube-apiserver's clock steps, back or forth, within the
			// tolerance.
			serverOff = -time.Duration(rng.Int64N(int64(maxBack)))
		case op < 93:
			// The edge of eviction: the record is full, kube-apiserver's
			// clock passes the notAfter of an id that ran (by less than
			// the tolerance), new requests make room, and the clock steps
			// back before that notAfter: the id is replayed.
			var m *modelRequest
			for _, r := range reqs {
				if r.runs > 0 && r.recordedIn == generation && r.req.NotAfter.After(server()) {
					m = r
					break
				}
			}
			if m == nil {
				break
			}
			fill()
			serverOff = 0
			gap := time.Duration(1+rng.Int64N(int64(maxBack/time.Second)-30)) * time.Second
			if t := m.req.NotAfter.Add(gap); t.After(trueNow) {
				trueNow = t
			}
			for range 8 {
				attempt(issue())
			}
			if back := trueNow.Sub(m.req.NotAfter.Time) + 10*time.Second; back <= maxBack {
				serverOff = -back
				replays++
				attempt(m)
			}
		default:
			trueNow = trueNow.Add(time.Duration(rng.IntN(7200)) * time.Second)
		}
		for _, m := range reqs {
			if m.recordedIn != generation || server().After(m.req.NotAfter.Add(time.Second)) {
				continue
			}
			if e, err := rec.Lookup(m.req.ID); e == nil && err == nil {
				t.Fatalf("seed %d step %d: Reboot %s, recorded and still within its validity on kube-apiserver's clock, is absent from the record", seed, step, m.req.ID)
			}
		}
	}
	return ran, replays
}
