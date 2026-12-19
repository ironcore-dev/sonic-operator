// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

// journalVersion is the only journal format this package reads or writes.
const journalVersion = 1

const (
	journalFile = "journal.json"
	lockFile    = ".lock"
	// maxJournalBytes bounds the journal itself. Snapshots are separate files.
	maxJournalBytes = 1 << 20
	// maxSnapshotBytes bounds one table group snapshot.
	maxSnapshotBytes = 64 << 20
)

var snapshotName = regexp.MustCompile(`^snapshot-[0-9a-f]{32}-[a-z0-9][a-z0-9-]{0,62}\.json$`)

// Phase is the step a journaled transaction has durably reached.
type Phase string

const (
	// PhaseApplying: snapshot taken, entry journaled, watchdog armed; the
	// apply may have written any part of the change.
	PhaseApplying Phase = "Applying"
	// PhaseVerified: apply and verify succeeded; the change waits for
	// confirmation before the deadline.
	PhaseVerified Phase = "Verified"
	// PhaseConfirmed: confirmation succeeded; persist is in progress.
	PhaseConfirmed Phase = "Confirmed"
	// PhaseRollingBack: the deadline passed, or apply, verify or persist
	// failed, or the agent restarted. Restore runs until it succeeds.
	PhaseRollingBack Phase = "RollingBack"
)

// Generation identifies one generation of desired configuration: UID and
// Number name the generation, Digest binds the exact content that was
// journaled. All three are the identity of a transaction and of the crash
// counter: a caller may send one generation number with different entry sets
// (the controller sends only the entries that are not in sync yet, and an
// entry carries its owner), and a confirmation can only confirm what was
// applied. The failed-generation latch matches UID and Number only (see
// SameNumber), so that no entry set of a rolled-back generation starts a new
// transaction.
type Generation struct {
	UID    string `json:"uid"`
	Number int64  `json:"number"`
	Digest string `json:"digest"`
}

// Same reports whether g and o are the same generation of the same object
// with the same content.
func (g Generation) Same(o Generation) bool {
	return g.UID == o.UID && g.Number == o.Number && g.Digest == o.Digest
}

// SameNumber reports whether g and o are the same generation of the same
// object, whatever their content.
func (g Generation) SameNumber(o Generation) bool {
	return g.UID == o.UID && g.Number == o.Number
}

func (g Generation) String() string { return fmt.Sprintf("%s/%d", g.UID, g.Number) }

func (g Generation) validate() error {
	if g.UID == "" || len(g.UID) > 256 || g.Number <= 0 || len(g.Digest) != 64 {
		return fmt.Errorf("invalid generation %q", g.String())
	}
	if _, err := hex.DecodeString(g.Digest); err != nil {
		return fmt.Errorf("invalid generation digest")
	}
	return nil
}

// SnapshotRef references one table group's snapshot file.
type SnapshotRef struct {
	Group  string `json:"group"`
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Entry is the journaled intent of the one in-flight transaction.
type Entry struct {
	ID         string        `json:"id"`
	Generation Generation    `json:"generation"`
	Groups     []string      `json:"groups"`
	Snapshots  []SnapshotRef `json:"snapshots"`
	Phase      Phase         `json:"phase"`
	// Reason is set with PhaseRollingBack.
	Reason string `json:"reason,omitempty"`
	// Latch records whether the rollback latches the generation as failed.
	Latch bool `json:"latch,omitempty"`
	// Connection is the transport that carried the apply. A confirmation
	// must arrive on a different one.
	Connection string    `json:"connection,omitempty"`
	Created    time.Time `json:"created"`
	// The deadline is on the boot-relative clock. Wall time is not used,
	// so NTP steps cannot extend or shorten it.
	BootID         string  `json:"bootID"`
	DeadlineUptime float64 `json:"deadlineUptime"`
	// VerifiedUptime is when apply and verify finished, on the same clock.
	// A confirmation is accepted only from ConfirmSettle after it.
	VerifiedUptime float64 `json:"verifiedUptime,omitempty"`
}

// Failure is the failed-generation latch.
type Failure struct {
	Generation Generation `json:"generation"`
	Reason     string     `json:"reason"`
}

// Crashes counts restarts that interrupted one generation.
type Crashes struct {
	Generation Generation `json:"generation"`
	Count      int        `json:"count"`
}

// state is the whole journal file.
type state struct {
	Version  int         `json:"version"`
	Checksum string      `json:"checksum"`
	Applied  *Generation `json:"applied,omitempty"`
	Failed   *Failure    `json:"failed,omitempty"`
	Crashes  *Crashes    `json:"crashes,omitempty"`
	Entry    *Entry      `json:"entry,omitempty"`
}

func checksum(s state) (string, error) {
	s.Checksum = ""
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (s *state) validate() error {
	if s.Version != journalVersion {
		return fmt.Errorf("unsupported transaction journal version %d", s.Version)
	}
	if s.Applied != nil {
		if err := s.Applied.validate(); err != nil {
			return err
		}
	}
	if s.Failed != nil {
		if err := s.Failed.Generation.validate(); err != nil {
			return err
		}
	}
	if s.Crashes != nil {
		if err := s.Crashes.Generation.validate(); err != nil || s.Crashes.Count < 1 {
			return fmt.Errorf("invalid crash record")
		}
	}
	if e := s.Entry; e != nil {
		if err := e.Generation.validate(); err != nil {
			return err
		}
		if len(e.ID) != 32 || len(e.Groups) == 0 || len(e.Groups) != len(e.Snapshots) {
			return fmt.Errorf("invalid transaction entry")
		}
		switch e.Phase {
		case PhaseApplying, PhaseVerified, PhaseConfirmed, PhaseRollingBack:
		default:
			return fmt.Errorf("invalid transaction phase %q", e.Phase)
		}
		for i, ref := range e.Snapshots {
			if ref.Group != e.Groups[i] || !snapshotName.MatchString(ref.File) || ref.File != snapshotFile(e.ID, ref.Group) || len(ref.SHA256) != 64 || ref.Size < 0 || ref.Size > maxSnapshotBytes {
				return fmt.Errorf("invalid snapshot reference for group %q", ref.Group)
			}
		}
	}
	return nil
}

func snapshotFile(id, group string) string { return "snapshot-" + id + "-" + group + ".json" }

// store is the journal directory. Every write is a fsynced temporary file,
// an atomic rename and a fsync of the directory.
type store struct {
	dir string
	// syncDir is replaced in tests that count directory syncs.
	syncDir func(*os.File) error
}

func secureDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("transaction journal directory must be absolute")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("transaction journal directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("transaction journal directory must be a private (0700) directory")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("transaction journal directory must be owned by the agent user")
	}
	return nil
}

func (s *store) load() (*state, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, journalFile), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return &state{Version: journalVersion}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open transaction journal: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("transaction journal must be a private regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxJournalBytes {
		return nil, fmt.Errorf("transaction journal too large")
	}
	var st state
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&st); err != nil {
		return nil, fmt.Errorf("invalid transaction journal: %w", err)
	}
	if d.More() {
		return nil, fmt.Errorf("trailing data in transaction journal")
	}
	sum, err := checksum(st)
	if err != nil || sum != st.Checksum {
		return nil, fmt.Errorf("transaction journal checksum mismatch")
	}
	if err := st.validate(); err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *store) save(st *state) error {
	st.Version = journalVersion
	if err := st.validate(); err != nil {
		return err
	}
	sum, err := checksum(*st)
	if err != nil {
		return err
	}
	st.Checksum = sum
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.writeFile(journalFile, data)
}

func (s *store) writeFile(name string, data []byte) error {
	f, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("transaction journal write: %w", err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("transaction journal write: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, name)); err != nil {
		return fmt.Errorf("transaction journal rename: %w", err)
	}
	return s.sync()
}

func (s *store) sync() error {
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if s.syncDir != nil {
		return s.syncDir(d)
	}
	return d.Sync()
}

func (s *store) writeSnapshot(id, group string, data []byte) (SnapshotRef, error) {
	if len(data) > maxSnapshotBytes {
		return SnapshotRef{}, fmt.Errorf("snapshot of table group %q is too large", group)
	}
	name := snapshotFile(id, group)
	if err := s.writeFile(name, data); err != nil {
		return SnapshotRef{}, err
	}
	sum := sha256.Sum256(data)
	return SnapshotRef{Group: group, File: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}, nil
}

func (s *store) readSnapshot(ref SnapshotRef) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, ref.File), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("snapshot of table group %q: %w", ref.Group, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxSnapshotBytes+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != ref.Size || hex.EncodeToString(sum[:]) != ref.SHA256 {
		return nil, fmt.Errorf("snapshot of table group %q does not match the journal; restore refused", ref.Group)
	}
	return data, nil
}

// removeSnapshots deletes every snapshot file not referenced by keep.
func (s *store) removeSnapshots(keep *Entry) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	referenced := map[string]bool{}
	if keep != nil {
		for _, ref := range keep.Snapshots {
			referenced[ref.File] = true
		}
	}
	removed := false
	for _, e := range entries {
		if snapshotName.MatchString(e.Name()) && !referenced[e.Name()] {
			if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			removed = true
		}
	}
	if removed {
		return s.sync()
	}
	return nil
}

// InFlight returns the transaction in flight in the journal directory dir,
// or nil. It reads the journal without taking its lock: the journal is only
// ever replaced by an atomic rename, and the engine holds the lock for the
// whole apply, so waiting for it would wait for the transaction. It is for
// writers outside the agent that must not start while a transaction runs,
// such as the artifact supervisor: a change made meanwhile would refuse the
// transaction's next entry, or be undone by its rollback.
func InFlight(dir string) (*Entry, error) {
	if err := secureDir(dir); err != nil {
		return nil, err
	}
	s := store{dir: filepath.Clean(dir)}
	st, err := s.load()
	if err != nil {
		return nil, err
	}
	return st.Entry, nil
}
