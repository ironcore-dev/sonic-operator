// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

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
const (
	// executedRecordFile is the record's file in Config.CommandRecordDir.
	executedRecordFile = "executed-requests.json"
	// maxExecutedRecords bounds the record. Every entry expires
	// executedRecordMargin after its notAfter, at most
	// api.SwitchCommandMaxValidity after issuedAt, and every destructive
	// command is a Reboot: far fewer than this run within two hours.
	maxExecutedRecords = 256
	// executedRecordMargin is how long after its notAfter an entry is
	// kept: a request is refused as expired after notAfter anyway, and the
	// margin covers a step back of the switch's clock up to that size.
	executedRecordMargin = api.SwitchCommandMaxValidity
)

// ErrRecordUnavailable marks a record of executed requests that cannot be
// read or written, or is full: a destructive request does not run then.
var ErrRecordUnavailable = errors.New("the switch's record of executed requests is unavailable")

// executedEntry is a destructive request the switch started.
type executedEntry struct {
	ID       string                `json:"id"`
	Command  api.SwitchCommandName `json:"command"`
	IssuedAt time.Time             `json:"issuedAt"`
	NotAfter time.Time             `json:"notAfter"`
	// KeepUntil is when the entry may be dropped, on the switch's clock.
	KeepUntil time.Time `json:"keepUntil"`
	StartedAt time.Time `json:"startedAt"`
	// BootID is the switch's boot ID when the request started.
	BootID string    `json:"bootID,omitempty"`
	UID    types.UID `json:"uid,omitempty"`
}

type executedFile struct {
	Version int             `json:"version"`
	Entries []executedEntry `json:"entries"`
}

// executedRecord is the record in a private (0700) directory, as one 0600
// file that is replaced atomically and fsynced on every change.
type executedRecord struct {
	dir string
	mu  sync.Mutex
}

func newExecutedRecord(dir string) *executedRecord {
	if dir == "" {
		return nil
	}
	return &executedRecord{dir: filepath.Clean(dir)}
}

// open checks the directory, creating it and its missing parents with mode
// 0700 (see ensureRecordDir).
func (r *executedRecord) open() error {
	if r == nil {
		return fmt.Errorf("%w: no directory is configured (--switchlet-command-record-dir)", ErrRecordUnavailable)
	}
	if !filepath.IsAbs(r.dir) {
		return fmt.Errorf("%w: %s is not an absolute path", ErrRecordUnavailable, r.dir)
	}
	if err := ensureRecordDir(r.dir); err != nil {
		return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	return nil
}

// ensureRecordDir checks dir, an absolute clean path, component by
// component, and creates the missing ones with mode 0700. No component may
// be a symbolic link; every existing parent must be a directory owned by
// root or by the process's user that not everyone can write to (unless its
// sticky bit is set, like /tmp), so that no other user can swap a
// component.
// dir itself must be a directory owned by the process's user with mode
// 0700.
func ensureRecordDir(dir string) error {
	euid := processUID()
	parts := strings.Split(strings.TrimPrefix(dir, "/"), "/")
	p := "/"
	for i, part := range parts {
		if part == "" {
			continue
		}
		p = filepath.Join(p, part)
		last := i == len(parts)-1
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			info, err = os.Lstat(p)
		}
		if err != nil {
			return err
		}
		uid, ok := ownerOf(info)
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symbolic link; the record directory's path must not contain one", p)
		case !info.IsDir():
			return fmt.Errorf("%s is not a directory", p)
		case !ok:
			return fmt.Errorf("the owner of %s cannot be read", p)
		case last && (uid != euid || info.Mode().Perm()&0o077 != 0):
			return fmt.Errorf("%s must be a directory with mode 0700 owned by the agent's user (uid %d); it has mode %04o and uid %d", p, euid, info.Mode().Perm(), uid)
		case !last && uid != 0 && uid != euid:
			return fmt.Errorf("%s is owned by uid %d, neither root nor the agent's user (uid %d)", p, uid, euid)
		case !last && info.Mode().Perm()&0o002 != 0 && info.Mode()&fs.ModeSticky == 0:
			return fmt.Errorf("%s can be written by everyone (mode %04o)", p, info.Mode().Perm())
		}
	}
	return nil
}

// processUID is the effective user ID the record must belong to; a variable
// for tests.
var processUID = func() uint32 { return uint32(os.Geteuid()) }

func ownerOf(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// readRecordFile reads the record file: a regular file with mode 0600 owned
// by the process's user, opened without following a symbolic link.
func readRecordFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	uid, ok := ownerOf(info)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ok || uid != processUID() {
		return nil, fmt.Errorf("%s must be a regular file with mode 0600 owned by the agent's user (uid %d)", path, processUID())
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

func (r *executedRecord) path() string { return filepath.Join(r.dir, executedRecordFile) }

// load reads the record without the entries that expired at now. A missing
// file is an empty record; a file that cannot be read or parsed is an error.
func (r *executedRecord) load(now time.Time) ([]executedEntry, error) {
	if err := r.open(); err != nil {
		return nil, err
	}
	data, err := readRecordFile(r.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	var f executedFile
	if err := json.Unmarshal(data, &f); err != nil || f.Version != 1 {
		return nil, fmt.Errorf("%w: %s is not a record of executed requests (version %d, %v)", ErrRecordUnavailable, r.path(), f.Version, err)
	}
	return slices.DeleteFunc(f.Entries, func(e executedEntry) bool { return now.After(e.KeepUntil) }), nil
}

// Lookup returns the entry of id, or nil.
func (r *executedRecord) Lookup(id string, now time.Time) (*executedEntry, error) {
	if r == nil {
		return nil, r.open()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.load(now)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].ID == id {
			return &entries[i], nil
		}
	}
	return nil, nil
}

// errAlreadyRecorded is returned by Add for an id the record holds.
var errAlreadyRecorded = errors.New("already recorded as executed")

// Usable checks, before anything about a destructive request is written,
// that Add can succeed: the record can be read, is not full, and can be
// written (it is written again unchanged, without the expired entries).
func (r *executedRecord) Usable(now time.Time) error {
	if r == nil {
		return r.open()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.load(now)
	if err != nil {
		return err
	}
	if len(entries) >= maxExecutedRecords {
		return fmt.Errorf("%w: it holds %d unexpired requests, the most it keeps", ErrRecordUnavailable, len(entries))
	}
	return r.store(entries)
}

func (r *executedRecord) store(entries []executedEntry) error {
	if entries == nil {
		entries = []executedEntry{}
	}
	data, err := json.Marshal(executedFile{Version: 1, Entries: entries})
	if err != nil {
		return err
	}
	if err := writePrivate(r.path(), data); err != nil {
		return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	return nil
}

// Add records e durably before the request runs. It refuses an id that is
// already recorded (errAlreadyRecorded) and a full record.
func (r *executedRecord) Add(e executedEntry, now time.Time) error {
	if r == nil {
		return r.open()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.load(now)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(entries, func(x executedEntry) bool { return x.ID == e.ID }) {
		return fmt.Errorf("request %s is %w", e.ID, errAlreadyRecorded)
	}
	if len(entries) >= maxExecutedRecords {
		return fmt.Errorf("%w: it holds %d unexpired requests, the most it keeps", ErrRecordUnavailable, len(entries))
	}
	return r.store(append(entries, e))
}

// entryFor returns the record entry of a request the switch starts at now.
func entryFor(req *api.SwitchCommandRequest, uid types.UID, bootID string, now time.Time) executedEntry {
	e := executedEntry{ID: req.ID, Command: req.Command, StartedAt: now, BootID: bootID, UID: uid}
	keep := now.Add(switchcommand.ClockSkew)
	if req.IssuedAt != nil && req.NotAfter != nil {
		e.IssuedAt, e.NotAfter = req.IssuedAt.Time, req.NotAfter.Time
		keep = later(keep, req.NotAfter.Time)
	} else {
		// Without a validity, which a destructive request never lacks (see
		// switchcommand.CheckValidity), the entry is kept for the longest
		// validity.
		keep = now.Add(api.SwitchCommandMaxValidity)
	}
	e.KeepUntil = keep.Add(executedRecordMargin)
	return e
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
