// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// The record of executed requests: the switch's own memory of the
// destructive SwitchCommand requests it started. status.requestID and the
// CRD's rules compare a request only with the request the status describes
// now, and status can be reset (by deleting and creating the SwitchCommand
// again, or by writing another request in between); the record does not
// depend on either and survives a restart of the switchlet and a reboot.
//
// Nothing that keeps an id in the record depends on the switch's wall
// clock, which is often hours off right after a boot until NTP corrects it:
//
//   - Reading the record (Lookup, Since, Usable) never changes it. No entry
//     expires.
//   - The record holds at most maxExecutedRecords entries. An entry is
//     dropped only to make room for a new one, and only when dropping it
//     cannot let a request run twice (see droppable and evictable): the
//     oldest entry of a request the switch never started, and if there is
//     none, the oldest of these: one that kube-apiserver's
//     clock, read by this process just before (see
//     Switchlet.checkServerClock), is more than executedRecordMargin past
//     the entry's notAfter, while the switch admits a destructive request
//     only while kube-apiserver's clock is not past its notAfter; and one
//     issued so far after that clock that the switch cannot have admitted
//     it. When the record is full and no entry may be dropped, no
//     destructive request runs.
//   - The record is trusted only from a time on kube-apiserver's clock
//     (since) on. A destructive request issued before since plus
//     freshRecordMargin is refused: it may have run against an earlier
//     state of the record. since is set when the record is created (it did
//     not exist: a new disk, a container without the host directory, a
//     removed directory), when it is found to have gone back (see seen:
//     a file restored from an older copy while this process runs), and for
//     a record of an earlier release, which has none. It only ever moves
//     forward.
//   - A destructive request issued before this switchlet process started
//     (on kube-apiserver's clock, estimated from its Date and a monotonic
//     clock; see observe) plus startMargin is refused as well. Within the
//     process, the record cannot go back unnoticed (seen), also not when a
//     second process writes it: every read-modify-write holds an flock on
//     the directory (see lock), a write over this process's write by one
//     that did not read it is told apart by its name (Write), and a rebase
//     by another process names the state it started from (Parents), so it
//     is not taken for one that went back. A process that handles a
//     destructive request holds a second lock (see claim) from before its
//     admission until its result is written, so that a second process that
//     shares the record neither records it as never started nor reports
//     the Running status of the first one as interrupted.
//     Across processes
//     it can: SONiC boots another image, whose overlay holds another
//     /var/lib; a disk or VM snapshot is restored; an older copy is put
//     back while the agent is stopped. Every request that ran in an earlier
//     process was issued before this one started, so none of them runs
//     again, whatever the record holds. The durable record still tells a
//     Reboot that completed from one that did not (its boot ID) after a
//     restart, and refuses an id it holds whatever its issuedAt.
const (
	// executedRecordFile is the record's file in Config.CommandRecordDir.
	executedRecordFile = "executed-requests.json"
	// executedRecordProbe is the file Usable writes and removes to check
	// that the directory can be written.
	executedRecordProbe = executedRecordFile + ".probe"
	// maxExecutedRecords bounds the record.
	maxExecutedRecords = 256
	// executedRecordMargin is how far kube-apiserver's clock must be past an
	// entry's notAfter before the entry may be dropped: it covers the
	// uncertainty of the clock check and steps of kube-apiserver's clock
	// back by up to that much.
	executedRecordMargin = api.SwitchCommandMaxValidity
	// freshRecordMargin is how long after since a destructive request must
	// have been issued to run: the issuer's clock may be ClockSkew ahead of
	// kube-apiserver's, and the kube-apiserver replica whose Date set since
	// may have been up to executedRecordMargin behind the one that admitted
	// a request against the earlier record, the same tolerance as for
	// dropping entries.
	freshRecordMargin = switchcommand.ClockSkew + executedRecordMargin
	// startMargin is how long after this process started a destructive
	// request must have been issued to run: the issuer's clock may be
	// ClockSkew ahead, and kube-apiserver's clock may have stepped back by
	// up to 5 minutes since an earlier process admitted the request. It is
	// shorter than freshRecordMargin, so that a switch can be rebooted
	// again soon after it is back; the start is estimated from the latest
	// of all readings in this process (see observe), so one lagging
	// replica does not lower it, and only readings checked against the
	// switch's clock count.
	startMargin = switchcommand.ClockSkew + 5*time.Minute
	// impossibleIssueMargin is how far an entry's issuedAt may lie after
	// kube-apiserver's clock for a request the switch admitted: issuedAt
	// was at most ClockSkew (plus half a round trip) after kube-apiserver's
	// clock then, and that clock does not step back by more than
	// executedRecordMargin. An entry issued later than that was never
	// admitted (an earlier release recorded requests found Running without
	// checking them), and may be dropped.
	impossibleIssueMargin = executedRecordMargin + switchcommand.ClockSkew + 5*time.Minute
	// executedRecordVersion is the record file's format. Version 1 files of
	// earlier releases are read; their keepUntil is ignored.
	executedRecordVersion = 1
)

// ErrRecordUnavailable marks a record of executed requests that cannot be
// read or written, does not exist, or is full: a destructive request does not
// run then.
var ErrRecordUnavailable = errors.New("the switch's record of executed requests is unavailable")

// errRecordMissing marks a record whose file does not exist (yet).
var errRecordMissing = fmt.Errorf("%w: it does not exist", ErrRecordUnavailable)

// errRecordFull marks a full record none of whose entries may be dropped.
var errRecordFull = fmt.Errorf("%w: it is full", ErrRecordUnavailable)

// errRecordBehind marks a record that went back while this process used
// it: another file (another epoch) or an older state of it (a lower seq)
// is in its place, so ids it held may be missing. The next destructive
// request moves its since forward (see admits).
var errRecordBehind = fmt.Errorf("%w: it went back to an older or another copy while the switchlet ran, so ids of Reboots that ran may be missing from it", ErrRecordUnavailable)

// executedEntry is a destructive request the switch started.
type executedEntry struct {
	ID       string                `json:"id"`
	Command  api.SwitchCommandName `json:"command"`
	IssuedAt time.Time             `json:"issuedAt"`
	NotAfter time.Time             `json:"notAfter"`
	// StartedAt is when the request started, on the switch's clock (for
	// people only), or for a request that never started, kube-apiserver's
	// clock when it was recorded.
	StartedAt time.Time `json:"startedAt"`
	// BootID is the switch's boot ID when the request started.
	BootID string    `json:"bootID,omitempty"`
	UID    types.UID `json:"uid,omitempty"`
	// NeverStarted marks a request the switch did not start: it was found
	// Running without an entry (see Switchlet.recordNeverStarted). It is
	// recorded so that the final status ("not run again") holds, and is
	// the first to be dropped: dropping it cannot make a request run twice.
	NeverStarted bool `json:"neverStarted,omitempty"`
}

type executedFile struct {
	Version int `json:"version"`
	// Since is when the record started to be complete, on kube-apiserver's
	// clock: when it was created, or later (see executedRecord.rebase); nil
	// for a record an earlier release created.
	Since *time.Time `json:"since,omitempty"`
	// Epoch names this record: a new one is chosen when it is created or
	// rebased. Seq counts its writes. Both only detect a record that goes
	// back while this process runs (see executedRecord.seen).
	Epoch string `json:"epoch,omitempty"`
	Seq   uint64 `json:"seq,omitempty"`
	// Write names this write: a random value chosen by every write. Another
	// writer that wrote the same seq over this process's write (it read
	// the record before that write) is told apart by it.
	Write string `json:"write,omitempty"`
	// Parents are the states (epoch, seq, write) the latest rebases started
	// from, the latest last: a process that last saw one of them, or an
	// earlier write of its epoch, sees a record that moved forward, not one
	// that went back (see executedRecord.loadIn).
	Parents []executedState `json:"parents,omitempty"`
	Entries []executedEntry `json:"entries"`
}

// executedState names one written state of the record.
type executedState struct {
	Epoch string `json:"epoch"`
	Seq   uint64 `json:"seq"`
	Write string `json:"write"`
}

// maxRecordParents bounds executedFile.Parents.
const maxRecordParents = 8

// executedRecord is the record in a private (0700) directory, as one 0600
// file that is replaced atomically and fsynced on every change. Every
// access walks the directory's path from / with openat and O_NOFOLLOW,
// checks each component, and then works through the directory's file
// descriptor, so that the path cannot be swapped between check and use.
type executedRecord struct {
	dir string
	mu  sync.Mutex
	// writeFault, when set (by tests), is called before every write; an
	// error fails the write.
	writeFault func() error
	// seen is the epoch, seq and write of the record as this process last
	// read or wrote it. A record read with another epoch, a lower seq, or
	// the same seq written by another write went back (errRecordBehind).
	seen struct {
		epoch string
		seq   uint64
		write string
		ok    bool
	}
	// elapsed returns the time since this process started, on a monotonic
	// clock that does not follow steps of the wall clock. nil disables the
	// start rule (see observe); the switchlet always sets it.
	elapsed func() time.Duration
	// started is the latest estimate of when this process started, on
	// kube-apiserver's clock (see observe).
	started time.Time
	// lockWait, when set (by tests), replaces recordLockWait.
	lockWait time.Duration
}

func newExecutedRecord(dir string) *executedRecord {
	if dir == "" {
		return nil
	}
	return &executedRecord{dir: filepath.Clean(dir)}
}

func (r *executedRecord) path() string { return filepath.Join(r.dir, executedRecordFile) }

// openDir opens the record directory (see openRecordDir).
func (r *executedRecord) openDir(create bool) (*os.File, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: no directory is configured (--switchlet-command-record-dir)", ErrRecordUnavailable)
	}
	if !filepath.IsAbs(r.dir) {
		return nil, fmt.Errorf("%w: %s is not an absolute path", ErrRecordUnavailable, r.dir)
	}
	d, err := openRecordDir(r.dir, create)
	if errors.Is(err, unix.ENOENT) {
		return nil, fmt.Errorf("%w (%s)", errRecordMissing, r.dir)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	return d, nil
}

// openRecordDir opens dir, an absolute clean path, component by component
// from /, each with openat and O_NOFOLLOW relative to the one before, and
// returns the directory's file descriptor. With create, missing components
// are created with mode 0700, and their parent is fsynced. No component may
// be a symbolic link; / and every parent must be a directory owned by root
// or by the process's user that neither its group nor everyone else can
// write to (unless its sticky bit is set, like /tmp), so that no other user
// can rename or replace a component. dir itself must be a directory owned
// by the process's user with mode 0700. A missing component without create
// is unix.ENOENT.
func openRecordDir(dir string, create bool) (*os.File, error) {
	euid := processUID()
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /: %w", err)
	}
	p := "/"
	var parts []string
	for _, part := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if err := checkRecordDirFD(fd, p, len(parts) == 0, euid); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	for i, part := range parts {
		next := filepath.Join(p, part)
		child, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) && create {
			if err := unix.Mkdirat(fd, part, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = unix.Close(fd)
				return nil, fmt.Errorf("create %s: %w", next, err)
			}
			// The new directory entry is durable before anything is
			// written below it.
			if err := unix.Fsync(fd); err != nil {
				_ = unix.Close(fd)
				return nil, fmt.Errorf("fsync %s: %w", p, err)
			}
			child, err = unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		symlink := false
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			var st unix.Stat_t
			symlink = unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
		}
		_ = unix.Close(fd)
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil, err
		case symlink:
			return nil, fmt.Errorf("%s is a symbolic link; the record directory's path must not contain one", next)
		case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
			return nil, fmt.Errorf("%s is not a directory", next)
		case err != nil:
			return nil, fmt.Errorf("open %s: %w", next, err)
		}
		fd, p = child, next
		if err := checkRecordDirFD(fd, p, i == len(parts)-1, euid); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
	}
	return os.NewFile(uintptr(fd), p), nil
}

// checkRecordDirFD checks one opened component of the record directory's
// path (see openRecordDir).
func checkRecordDirFD(fd int, p string, last bool, euid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", p, err)
	}
	perm := st.Mode & 0o7777
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return fmt.Errorf("%s is not a directory", p)
	case last && (st.Uid != euid || perm&0o077 != 0):
		return fmt.Errorf("%s must be a directory with mode 0700 owned by the agent's user (uid %d); it has mode %04o and uid %d", p, euid, perm&0o777, st.Uid)
	case !last && st.Uid != 0 && st.Uid != euid:
		return fmt.Errorf("%s is owned by uid %d, neither root nor the agent's user (uid %d)", p, st.Uid, euid)
	case !last && perm&0o022 != 0 && perm&unix.S_ISVTX == 0:
		return fmt.Errorf("%s can be written by its group or by everyone (mode %04o) without the sticky bit, so another user could rename the record directory away", p, perm)
	}
	return nil
}

// processUID is the effective user ID the record must belong to; a variable
// for tests.
var processUID = func() uint32 { return uint32(os.Geteuid()) }

// readRecordFile reads the record file in d: a regular file with mode 0600
// owned by the process's user, opened without following a symbolic link.
func readRecordFile(d *os.File) ([]byte, error) {
	fd, err := unix.Openat(int(d.Fd()), executedRecordFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(d.Name(), executedRecordFile))
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o077 != 0 || st.Uid != processUID() {
		return nil, fmt.Errorf("%s must be a regular file with mode 0600 owned by the agent's user (uid %d)", f.Name(), processUID())
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// load reads the record, as it is: nothing is dropped. A missing file is
// errRecordMissing; a file that cannot be read or parsed is
// ErrRecordUnavailable.
func (r *executedRecord) load() (executedFile, error) {
	d, err := r.openDir(false)
	if err != nil {
		return executedFile{}, err
	}
	defer func() { _ = d.Close() }()
	return r.loadIn(d)
}

// loadIn reads the record in d (see readIn) and checks that it did not go
// back since this process last read or wrote it (errRecordBehind).
func (r *executedRecord) loadIn(d *os.File) (executedFile, error) {
	f, err := r.readIn(d)
	if err != nil {
		return executedFile{}, err
	}
	if r.seen.ok && !r.descends(f) {
		return executedFile{}, fmt.Errorf("%w (%s: epoch %q seq %d write %q, this process last saw epoch %q seq %d write %q)",
			errRecordBehind, r.path(), f.Epoch, f.Seq, f.Write, r.seen.epoch, r.seen.seq, r.seen.write)
	}
	r.saw(f)
	return f, nil
}

// descends reports whether f is the state this process last saw or a later
// one: a later write of the same epoch, or a rebase (of any process) that
// started from such a state.
func (r *executedRecord) descends(f executedFile) bool {
	follows := func(epoch string, seq uint64, write string) bool {
		return epoch == r.seen.epoch && (seq > r.seen.seq || seq == r.seen.seq && write == r.seen.write)
	}
	if follows(f.Epoch, f.Seq, f.Write) {
		return true
	}
	return slices.ContainsFunc(f.Parents, func(p executedState) bool { return follows(p.Epoch, p.Seq, p.Write) })
}

func (r *executedRecord) saw(f executedFile) {
	r.seen.epoch, r.seen.seq, r.seen.write, r.seen.ok = f.Epoch, f.Seq, f.Write, true
}

// readIn reads and parses the record file in d.
func (r *executedRecord) readIn(d *os.File) (executedFile, error) {
	data, err := readRecordFile(d)
	if errors.Is(err, unix.ENOENT) {
		return executedFile{}, fmt.Errorf("%w (%s)", errRecordMissing, r.path())
	}
	if err != nil {
		return executedFile{}, fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	var f executedFile
	if err := json.Unmarshal(data, &f); err != nil || f.Version != executedRecordVersion {
		return executedFile{}, fmt.Errorf("%w: %s is not a record of executed requests (version %d, %v)", ErrRecordUnavailable, r.path(), f.Version, err)
	}
	return f, nil
}

// Lookup returns the entry of id, or nil. It never changes the record.
func (r *executedRecord) Lookup(id string) (*executedEntry, error) {
	if r == nil {
		_, err := r.openDir(false)
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.load()
	if err != nil {
		return nil, err
	}
	for i := range f.Entries {
		if f.Entries[i].ID == id {
			return &f.Entries[i], nil
		}
	}
	return nil, nil
}

// Since returns when the record was created, on kube-apiserver's clock; the
// zero time for a record an earlier release created.
func (r *executedRecord) Since() (time.Time, error) {
	if r == nil {
		_, err := r.openDir(false)
		return time.Time{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.load()
	if err != nil || f.Since == nil {
		return time.Time{}, err
	}
	return *f.Since, nil
}

// Create creates the record, empty, if it does not exist; since is now on
// kube-apiserver's clock. created reports whether it did.
func (r *executedRecord) Create(since time.Time) (created bool, err error) {
	if r == nil {
		_, err := r.openDir(true)
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.openDir(true)
	if err != nil {
		return false, err
	}
	defer func() { _ = d.Close() }()
	if err := r.lock(d); err != nil {
		return false, err
	}
	_, err = r.loadIn(d)
	if !errors.Is(err, errRecordMissing) {
		return false, err
	}
	since = since.UTC()
	if err := r.store(d, executedFile{Version: executedRecordVersion, Since: &since, Epoch: newEpoch()}); err != nil {
		return false, err
	}
	return true, nil
}

// rebase moves the record's since forward to at least since, under a new
// epoch, keeping its entries: for a record that went back
// (errRecordBehind) and for a record of an earlier release, which has no
// since. since is a time on kube-apiserver's clock this process read.
func (r *executedRecord) rebase(since time.Time) error {
	if r == nil {
		_, err := r.openDir(false)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.openDir(false)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := r.lock(d); err != nil {
		return err
	}
	f, err := r.readIn(d)
	if err != nil {
		return err
	}
	since = since.UTC()
	if f.Since == nil || f.Since.Before(since) {
		f.Since = &since
	}
	f.Parents = append(f.Parents, executedState{Epoch: f.Epoch, Seq: f.Seq, Write: f.Write})
	if n := len(f.Parents); n > maxRecordParents {
		f.Parents = slices.Clone(f.Parents[n-maxRecordParents:])
	}
	f.Epoch = newEpoch()
	return r.store(d, f)
}

// recordLockWait bounds the wait for the record's lock (see lock).
// recordAddLockWait bounds it in Add, which runs once status shows the
// request Running: giving up there refuses a request that was admitted, so
// it waits longer. Every holder of the lock holds it only for one
// read-modify-write.
const (
	recordLockWait    = 2 * time.Second
	recordAddLockWait = 30 * time.Second
)

// errRecordLocked marks a record whose lock another process held for longer
// than the switchlet waits.
var errRecordLocked = fmt.Errorf("%w: another process held its lock (an flock on the record directory) for longer than the switchlet waits", ErrRecordUnavailable)

// lock takes an exclusive flock on the record directory d, for a
// read-modify-write of the record: a second switchlet process that shares
// the directory cannot write over an entry this one recorded between its
// read and its write. The lock belongs to d's open file description and is
// released when d is closed, or by the kernel when the process ends, so a
// process that died leaves no lock behind. It waits at most recordLockWait
// and then fails closed: the destructive request is refused, not run and
// not blocked for good.
func (r *executedRecord) lock(d *os.File) error {
	return r.lockFor(d, recordLockWait)
}

// lockFor is lock with another wait.
func (r *executedRecord) lockFor(d *os.File, wait time.Duration) error {
	if r.lockWait > 0 {
		wait = r.lockWait
	}
	deadline := time.Now().Add(wait)
	for {
		err := unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK):
			return fmt.Errorf("%w: locking %s: %v", ErrRecordUnavailable, r.dir, err)
		case time.Now().After(deadline):
			return fmt.Errorf("%w (%s, waited %s)", errRecordLocked, r.dir, wait)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// executedRecordClaim is the file in the record directory whose flock a
// process holds while it handles a destructive request (see claim).
const executedRecordClaim = executedRecordFile + ".claim"

// errClaimed marks a destructive request that another process that shares
// the record is handling (see claim).
var errClaimed = errors.New("another switchlet process that shares the record of executed requests is handling a Reboot")

// claim takes the exclusive flock on the claim file in the record directory
// without waiting, and returns its release. A process holds it while it
// handles a destructive request: from before its admission (before status
// shows it Running) until its result is written or given up, and while it
// judges one that status shows Running. Another process that shares the
// record is refused with errClaimed then, and leaves the request and its
// status alone: it neither records a request the first one admitted as
// never started, nor reports its Running status as interrupted
// (kubermatic-labs/sonic-operator#128). The kernel releases the lock of a
// process that ends, so a Running status left by one that died is judged
// as before.
//
// A record directory that does not exist yet has no claim: release does
// nothing then. A record that does not exist refuses every request anyway
// (see vouches). Any other error is returned; the caller goes on without the
// claim, and the record's own checks fail closed.
func (r *executedRecord) claim() (release func(), err error) {
	if r == nil {
		return func() {}, nil
	}
	d, err := r.openDir(false)
	if errors.Is(err, errRecordMissing) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	fd, err := unix.Openat(int(d.Fd()), executedRecordClaim, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: opening %s: %v", ErrRecordUnavailable, filepath.Join(r.dir, executedRecordClaim), err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(r.dir, executedRecordClaim))
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != processUID() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s must be a regular file owned by the agent's user (uid %d)", ErrRecordUnavailable, f.Name(), processUID())
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		_ = f.Close()
		return nil, fmt.Errorf("%w (it holds the lock on %s)", errClaimed, f.Name())
	case err != nil:
		_ = f.Close()
		return nil, fmt.Errorf("%w: locking %s: %v", ErrRecordUnavailable, f.Name(), err)
	}
	var once sync.Once
	return func() { once.Do(func() { _ = f.Close() }) }, nil
}

// newEpoch returns a random name for a record.
func newEpoch() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// droppable reports whether dropping e from a full record cannot let a
// request run twice, at verified, a time on kube-apiserver's clock that
// this process read (zero when there is none):
//
//   - e is of a request the switch never started (NeverStarted);
//   - its notAfter lies more than executedRecordMargin before verified, and
//     its issue and start times do not lie after verified: the request is
//     refused as Expired, unless kube-apiserver's clock steps back by more
//     than executedRecordMargin;
//   - its issuedAt lies more than impossibleIssueMargin after verified: the
//     switch never admitted it (see impossibleIssueMargin), unless
//     kube-apiserver's clock stepped back by more than executedRecordMargin.
func droppable(e executedEntry, verified time.Time) bool {
	switch {
	case e.NeverStarted:
		return true
	case verified.IsZero():
		return false
	case !e.IssuedAt.IsZero() && e.IssuedAt.After(verified.Add(impossibleIssueMargin)):
		return true
	}
	return !e.NotAfter.IsZero() && verified.After(e.NotAfter.Add(executedRecordMargin)) &&
		!e.IssuedAt.After(verified) && !e.StartedAt.After(verified)
}

// evictable returns the index of the entry to drop at verified, or -1: the
// oldest entry of a request the switch never started, whose issuedAt and
// notAfter are only what status showed, and else the oldest entry that may
// be dropped at verified (see droppable).
func evictable(entries []executedEntry, verified time.Time) int {
	if i := slices.IndexFunc(entries, func(e executedEntry) bool { return e.NeverStarted }); i >= 0 {
		return i
	}
	return slices.IndexFunc(entries, func(e executedEntry) bool { return droppable(e, verified) })
}

// Usable checks, before anything about a destructive request is written,
// that Add can succeed: the record can be read, has room or an entry that
// may be dropped at verified (see evictable), and its directory can be
// written (a probe file is written, fsynced and removed). The record itself
// is not written.
func (r *executedRecord) Usable(verified time.Time) error {
	if r == nil {
		_, err := r.openDir(false)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.openDir(false)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := r.lock(d); err != nil {
		return err
	}
	f, err := r.loadIn(d)
	if err != nil {
		return err
	}
	if len(f.Entries) >= maxExecutedRecords && evictable(f.Entries, verified) < 0 {
		return fullError(len(f.Entries))
	}
	return r.probe(d)
}

func fullError(n int) error {
	return fmt.Errorf("%w: it holds %d requests, the most it keeps, and none of them may be dropped: none is of a request the switch never started, lies more than %s past its notAfter on kube-apiserver's clock, or was issued too far after it to have been admitted",
		errRecordFull, n, executedRecordMargin)
}

// probe writes, fsyncs and removes a file in d.
func (r *executedRecord) probe(d *os.File) error {
	if r.writeFault != nil {
		if err := r.writeFault(); err != nil {
			return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
		}
	}
	dfd := int(d.Fd())
	_ = unix.Unlinkat(dfd, executedRecordProbe, 0)
	fd, err := unix.Openat(dfd, executedRecordProbe, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %s cannot be written: %v", ErrRecordUnavailable, r.dir, err)
	}
	_, werr := unix.Write(fd, []byte("probe\n"))
	if werr == nil {
		werr = unix.Fsync(fd)
	}
	_ = unix.Close(fd)
	uerr := unix.Unlinkat(dfd, executedRecordProbe, 0)
	if err := errors.Join(werr, uerr); err != nil {
		return fmt.Errorf("%w: %s cannot be written: %v", ErrRecordUnavailable, r.dir, err)
	}
	return nil
}

// store replaces the record file in d atomically and durably, with its seq
// counted up (and an epoch, if it has none).
func (r *executedRecord) store(d *os.File, f executedFile) error {
	if f.Entries == nil {
		f.Entries = []executedEntry{}
	}
	if f.Epoch == "" {
		f.Epoch = newEpoch()
	}
	f.Seq = max(f.Seq, r.seen.seq) + 1
	f.Write = newEpoch()
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if r.writeFault != nil {
		if err := r.writeFault(); err != nil {
			return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
		}
	}
	if err := writeAt(d, executedRecordFile, data); err != nil {
		return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	r.saw(f)
	return nil
}

// writeAt replaces name in d atomically and durably with a 0600 file: a
// temporary file is written and fsynced, renamed over name, and d is
// fsynced.
func writeAt(d *os.File, name string, data []byte) error {
	dfd := int(d.Fd())
	tmp := name + ".tmp"
	_ = unix.Unlinkat(dfd, tmp, 0)
	fd, err := unix.Openat(dfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Join(d.Name(), tmp), err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(d.Name(), tmp))
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	if err := f.Close(); err != nil {
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	if err := unix.Renameat(dfd, tmp, dfd, name); err != nil {
		_ = unix.Unlinkat(dfd, tmp, 0)
		return err
	}
	return unix.Fsync(dfd)
}

// errAlreadyRecorded is returned by Add for an id the record holds.
var errAlreadyRecorded = errors.New("already recorded as executed")

// Add records e durably before the request runs. It refuses an id that is
// already recorded (errAlreadyRecorded). When the record is full, it drops
// one entry that cannot be replayed at verified, the oldest entry of a
// request the switch never started first (see evictable), or refuses with
// errRecordFull. verified is a time on kube-apiserver's clock
// that this process read, or zero.
func (r *executedRecord) Add(e executedEntry, verified time.Time) error {
	if r == nil {
		_, err := r.openDir(false)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d, err := r.openDir(false)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := r.lockFor(d, recordAddLockWait); err != nil {
		return err
	}
	f, err := r.loadIn(d)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(f.Entries, func(x executedEntry) bool { return x.ID == e.ID }) {
		return fmt.Errorf("request %s is %w", e.ID, errAlreadyRecorded)
	}
	if len(f.Entries) >= maxExecutedRecords {
		i := evictable(f.Entries, verified)
		if i < 0 {
			return fullError(len(f.Entries))
		}
		f.Entries = slices.Delete(f.Entries, i, i+1)
	}
	f.Entries = append(f.Entries, e)
	return r.store(d, f)
}

// admits checks, for a destructive request that the record does not hold,
// that the record can take it at verified, kube-apiserver's clock as this
// process just read it. A record that does not exist is created; one that
// went back (errRecordBehind), or of an earlier release (no since), is
// rebased to verified; changed says which, for the log. The request is
// refused if the record cannot vouch for it (see vouches) or if Add could
// not succeed (see Usable). Nothing is written but the record's creation or
// rebase.
func (r *executedRecord) admits(req *api.SwitchCommandRequest, verified time.Time) (changed string, err error) {
	_, err = r.Lookup(req.ID)
	switch {
	case errors.Is(err, errRecordMissing):
		created, err := r.Create(verified)
		if err != nil {
			return "", fmt.Errorf("%w, since the switch could not create its record of executed requests", err)
		}
		if created {
			changed = "created a new, empty record"
		}
	case errors.Is(err, errRecordBehind):
		if err := r.rebase(verified); err != nil {
			return "", fmt.Errorf("%w, since the switch's record of executed requests went back and could not be rebased", err)
		}
		changed = "the record went back to an older or another copy; it is trusted only from now on"
	case err == nil:
		if since, err := r.Since(); err == nil && since.IsZero() {
			if err := r.rebase(verified); err != nil {
				return "", fmt.Errorf("%w, since the switch could not set the creation time of its record of executed requests", err)
			}
			changed = "the record, of an earlier release, had no creation time; it is trusted only from now on"
		}
	}
	if err := r.vouches(req, verified); err != nil {
		return changed, err
	}
	if err := r.Usable(verified); err != nil {
		return changed, fmt.Errorf("%w, so the switch could not record the request before it runs", err)
	}
	return changed, nil
}

// vouches checks that the record would hold req had this switch started it:
// that it did not go back while this process ran, and that req was issued
// after since plus freshRecordMargin and after this process started plus
// startMargin (see executedRecord). verified is kube-apiserver's clock as
// this process just read it. It never writes.
func (r *executedRecord) vouches(req *api.SwitchCommandRequest, verified time.Time) error {
	if r == nil {
		_, err := r.openDir(false)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.load()
	if err != nil {
		return fmt.Errorf("%w, so the switch cannot tell whether it already ran this id", err)
	}
	if f.Since == nil {
		return fmt.Errorf("%w: it was written by an earlier release and has no creation time yet, so the switch cannot tell whether it already ran this id", ErrRecordUnavailable)
	}
	since := *f.Since
	if req.IssuedAt == nil || req.IssuedAt.Time.Before(since.Add(freshRecordMargin)) {
		return fmt.Errorf("%w: it is trusted from %s on (kube-apiserver's clock: it was created then, or an earlier copy may have been lost or replaced), and the request was issued before %s, so it may have run against an earlier record that was lost. Issue it again with a new id (kubectl sonic does)",
			ErrRecordUnavailable, since.UTC().Format(time.RFC3339), since.Add(freshRecordMargin).UTC().Format(time.RFC3339))
	}
	if r.elapsed == nil {
		return nil
	}
	if started := r.observe(verified); req.IssuedAt.Time.Before(started.Add(startMargin)) {
		return fmt.Errorf("%w: the switchlet started at about %s (kube-apiserver's clock: the latest of its readings in this process minus the time the switchlet had run then; a reading from a kube-apiserver whose clock is ahead moves it later), and the request was issued before %s; an earlier switchlet may have run it against a copy of the record that is gone (another SONiC image, a restored snapshot or backup), so it may have run before. Issue it again with a new id (kubectl sonic does)",
			ErrRecordUnavailable, started.UTC().Format(time.RFC3339), started.Add(startMargin).UTC().Format(time.RFC3339))
	}
	return nil
}

// observe takes verified, kube-apiserver's clock as this process read it,
// into the estimate of when this process started on that clock: verified
// minus the time elapsed since the start, read after it; the latest of
// all estimates. Reading the elapsed time after kube-apiserver's clock
// keeps each estimate no later than the start as long as that reading was
// not ahead; a reading that lags lowers no estimate, because the latest
// one counts. Every caller passes a reading checked against the switch's
// clock (see Switchlet.checkServerClock).
//
// No estimate lies after a reading: the process started before any time
// read in it. An estimate that a later reading shows to lie in its future
// (it came from a reading that was ahead, or kube-apiserver's clock stepped
// back since) is lowered to that reading, so that a reading that was ahead
// refuses Reboots for at most startMargin after the clock is right again,
// not for as long as it was ahead. With r.mu held.
func (r *executedRecord) observe(verified time.Time) time.Time {
	if r.elapsed == nil || verified.IsZero() {
		return r.started
	}
	if b := verified.Add(-r.elapsed()); b.After(r.started) {
		r.started = b
	}
	if r.started.After(verified) {
		r.started = verified
	}
	return r.started
}

// Observe is observe with the lock.
func (r *executedRecord) Observe(verified time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observe(verified)
}

// entryFor returns the record entry of a request the switch starts at now,
// on its own clock.
func entryFor(req *api.SwitchCommandRequest, uid types.UID, bootID string, now time.Time) executedEntry {
	e := executedEntry{ID: req.ID, Command: req.Command, StartedAt: now, BootID: bootID, UID: uid}
	if req.IssuedAt != nil && req.NotAfter != nil {
		e.IssuedAt, e.NotAfter = req.IssuedAt.Time, req.NotAfter.Time
	}
	return e
}

// neverStartedEntry returns the record entry of a request found Running
// that the switch never started, recorded at verified, kube-apiserver's
// clock (zero when it could not be read). It may be dropped at any time
// (see droppable), so its unchecked issuedAt and notAfter cannot fill the
// record.
func neverStartedEntry(req *api.SwitchCommandRequest, uid types.UID, verified time.Time) executedEntry {
	e := entryFor(req, uid, "", verified)
	e.NeverStarted = true
	return e
}
