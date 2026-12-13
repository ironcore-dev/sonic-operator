// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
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
//     dropped only to make room for a new one, oldest first, and only when
//     it provably cannot be replayed: kube-apiserver's clock, read by this
//     process just before (see Switchlet.checkServerClock), is more than
//     executedRecordMargin past the entry's notAfter, and the switch admits
//     a destructive request only while kube-apiserver's clock is not past
//     its notAfter. An entry without a notAfter, or whose start or issue
//     time lies after that clock, is never dropped. When the record is full
//     and no entry may be dropped, no destructive request runs.
//   - A record that does not exist is created with the time it was created
//     on kube-apiserver's clock (since). A destructive request issued before
//     that, or within freshRecordMargin after it, is refused: it may have
//     run against a record that was lost (a new disk, a container without
//     the host directory, a removed directory).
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
	// freshRecordMargin is how long after a new record was created a
	// destructive request must have been issued to run: the issuer's clock
	// may be ClockSkew ahead of kube-apiserver's, and the time of creation
	// is known to within a round trip.
	freshRecordMargin = switchcommand.ClockSkew + 5*time.Minute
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

// executedEntry is a destructive request the switch started.
type executedEntry struct {
	ID       string                `json:"id"`
	Command  api.SwitchCommandName `json:"command"`
	IssuedAt time.Time             `json:"issuedAt"`
	NotAfter time.Time             `json:"notAfter"`
	// StartedAt is when the request started, on the switch's clock: for
	// people only.
	StartedAt time.Time `json:"startedAt"`
	// BootID is the switch's boot ID when the request started.
	BootID string    `json:"bootID,omitempty"`
	UID    types.UID `json:"uid,omitempty"`
}

type executedFile struct {
	Version int `json:"version"`
	// Since is when the record was created, on kube-apiserver's clock;
	// nil for a record an earlier release created.
	Since   *time.Time      `json:"since,omitempty"`
	Entries []executedEntry `json:"entries"`
}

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

func (r *executedRecord) loadIn(d *os.File) (executedFile, error) {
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
	_, err = r.loadIn(d)
	if !errors.Is(err, errRecordMissing) {
		return false, err
	}
	since = since.UTC()
	if err := r.store(d, executedFile{Version: executedRecordVersion, Since: &since}); err != nil {
		return false, err
	}
	return true, nil
}

// evictable returns the index of the oldest entry that provably cannot be
// replayed at verified, a time on kube-apiserver's clock that this process
// read: one whose notAfter lies more than executedRecordMargin before
// verified, and whose issue and start times do not lie after it. It
// returns -1 when there is none or verified is zero.
func evictable(entries []executedEntry, verified time.Time) int {
	if verified.IsZero() {
		return -1
	}
	return slices.IndexFunc(entries, func(e executedEntry) bool {
		return !e.NotAfter.IsZero() && verified.After(e.NotAfter.Add(executedRecordMargin)) &&
			!e.IssuedAt.After(verified) && !e.StartedAt.After(verified)
	})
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
	return fmt.Errorf("%w: it holds %d requests, the most it keeps, and none of them lies more than %s past its notAfter on kube-apiserver's clock, so none may be dropped",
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

// store replaces the record file in d atomically and durably.
func (r *executedRecord) store(d *os.File, f executedFile) error {
	if f.Entries == nil {
		f.Entries = []executedEntry{}
	}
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
// the oldest entry that cannot be replayed at verified (see evictable), or
// refuses with errRecordFull. verified is a time on kube-apiserver's clock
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
// process just read it: a record that does not exist is created (created
// reports that), and the request is refused if it was issued before the
// record was created, or within freshRecordMargin after (it may have run
// against a record that was lost), or if Add could not succeed (see Usable).
// Nothing is written but a record that did not exist.
func (r *executedRecord) admits(req *api.SwitchCommandRequest, verified time.Time) (created bool, err error) {
	if _, err := r.Lookup(req.ID); errors.Is(err, errRecordMissing) {
		if created, err = r.Create(verified); err != nil {
			return false, fmt.Errorf("%w, since the switch could not create its record of executed requests", err)
		}
	}
	since, err := r.Since()
	if err != nil {
		return created, fmt.Errorf("%w, so the switch cannot tell whether it already ran this id", err)
	}
	if !since.IsZero() && (req.IssuedAt == nil || req.IssuedAt.Time.Before(since.Add(freshRecordMargin))) {
		return created, fmt.Errorf("%w: it was created at %s (kube-apiserver's clock), and the request was issued before %s, so it may have run against an earlier record that was lost. Issue it again with a new id (kubectl sonic does)",
			ErrRecordUnavailable, since.UTC().Format(time.RFC3339), since.Add(freshRecordMargin).UTC().Format(time.RFC3339))
	}
	if err := r.Usable(verified); err != nil {
		return created, fmt.Errorf("%w, so the switch could not record the request before it runs", err)
	}
	return created, nil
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
