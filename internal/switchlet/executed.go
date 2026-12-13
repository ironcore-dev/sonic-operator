// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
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

// open checks the directory, creating it with mode 0700 if it is missing.
func (r *executedRecord) open() error {
	if r == nil {
		return fmt.Errorf("%w: no directory is configured (--switchlet-command-record-dir)", ErrRecordUnavailable)
	}
	if !filepath.IsAbs(r.dir) {
		return fmt.Errorf("%w: %s is not an absolute path", ErrRecordUnavailable, r.dir)
	}
	info, err := os.Lstat(r.dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(r.dir, 0o700); err != nil {
			return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
		}
		info, err = os.Lstat(r.dir)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s must be a directory with mode 0700", ErrRecordUnavailable, r.dir)
	}
	return nil
}

func (r *executedRecord) path() string { return filepath.Join(r.dir, executedRecordFile) }

// load reads the record without the entries that expired at now. A missing
// file is an empty record; a file that cannot be read or parsed is an error.
func (r *executedRecord) load(now time.Time) ([]executedEntry, error) {
	if err := r.open(); err != nil {
		return nil, err
	}
	data, err := readPrivate(r.path())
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

// Add records e durably before the request runs. It refuses an id that is
// already recorded and a full record.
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
		return fmt.Errorf("request %s is already recorded as executed", e.ID)
	}
	if len(entries) >= maxExecutedRecords {
		return fmt.Errorf("%w: it holds %d unexpired requests, the most it keeps", ErrRecordUnavailable, len(entries))
	}
	entries = append(entries, e)
	data, err := json.Marshal(executedFile{Version: 1, Entries: entries})
	if err != nil {
		return err
	}
	if err := writePrivate(r.path(), data); err != nil {
		return fmt.Errorf("%w: %v", ErrRecordUnavailable, err)
	}
	return nil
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
