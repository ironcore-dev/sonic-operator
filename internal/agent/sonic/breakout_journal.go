// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// One record serializes the whole switch. Only target PORT fields are stored;
// unrelated CONFIG_DB (including credentials) is bound by a fingerprint.
type breakoutRecord struct {
	Checksum        string                    `json:"checksum"`
	Version         int                       `json:"version"`
	Request         agent.PortBreakoutRequest `json:"request"`
	Platform        breakoutPlatform          `json:"platform"`
	Before          vlanChangeDB              `json:"before"`
	Native          vlanChangeDB              `json:"native"`
	After           vlanChangeDB              `json:"after"`
	UnrelatedHash   string                    `json:"unrelated_hash"`
	Pending         bool                      `json:"pending"`
	NativeSucceeded bool                      `json:"native_succeeded"`

	// From version 2, written by the native (CONFIG_DB) apply.

	// Phase is breakoutPhaseApplying until the transition is verified and
	// confirmed (breakoutPhaseConfirmed); a pending record before
	// confirmation is rolled back, never finished.
	Phase string `json:"phase,omitempty"`
	// Defaults are the per-port default rows the transition removes and
	// creates; DefaultsBefore is the default scope before it.
	Defaults       *breakoutDefaults `json:"defaults,omitempty"`
	DefaultsBefore vlanChangeDB      `json:"defaults_before,omitempty"`
	// OIDs are the SAI OIDs of the deleted ports, for the removal wait.
	OIDs map[string]string `json:"oids,omitempty"`
	// RollbackOIDs are the ports the rollback deletes (the new ports that
	// are not in the previous layout) with their SAI OIDs, "" where
	// COUNTERS_DB has none. They are journaled before the rollback's first
	// write, so that a rollback resumed after a crash still waits until
	// orchagent has removed them, by OID, before it adds the previous ports.
	RollbackOIDs map[string]string `json:"rollback_oids,omitempty"`
	// Failure latches a request that was rolled back.
	Failure *breakoutFailure `json:"failure,omitempty"`
	// RollbackError is why the last rollback attempt did not finish; it is
	// reported while the record is pending.
	RollbackError string `json:"rollback_error,omitempty"`
	// WasDirty is the configDirty flag of before the transition, which a
	// rollback restores, also when an earlier attempt set the flag. Only a
	// transition (a mode change) journals it, not an adoption, and it is
	// cleared when the record stops being pending.
	//
	// RollbackError and WasDirty are written only while a transition record
	// is pending. An older agent rejects a record with fields it does not know,
	// and then refuses all writes, so downgrading the agent while a breakout
	// record is pending is not supported: let the agent finish or roll it
	// back first (GetPortBreakout no longer reports it pending).
	WasDirty *bool `json:"was_dirty,omitempty"`
}

// breakoutRecordVersion is the record format written. Version 1 records,
// written by the former CLI path, are still read.
const breakoutRecordVersion = 2

// ConfigureBreakoutJournal is a startup-only opt-in, not the RPC allow-breakout
// gate. Configure BOTH journal paths on EVERY cooperating writer, even after
// disabling breakout. Keep this private persistent directory across restarts.
// An unresolved native command needs manual inspection, never blind rollback.
func (m *SonicAgent) ConfigureBreakoutJournal(dir string) error {
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("breakout journal requires an absolute persistent path")
	}
	dir = filepath.Clean(dir)
	if dir == m.journalDir || dir == m.networkJournalDir {
		return fmt.Errorf("breakout, VLAN and network journals require separate directories")
	}
	if m.breakoutJournalDir != "" && m.breakoutJournalDir != dir {
		return fmt.Errorf("breakout journal already configured")
	}
	// Reuse the secured root-only initialization and fsync discipline.
	j := &SonicAgent{}
	if err := j.ConfigureVLANAuthorityJournal(dir); err != nil {
		return err
	}
	m.breakoutJournalDir = dir
	return nil
}

func (m *SonicAgent) lockBreakoutJournal(ctx context.Context) (*vlanAuthorityJournal, error) {
	if m.breakoutJournalDir == "" {
		return nil, fmt.Errorf("breakout journal is not configured")
	}
	j := &SonicAgent{journalDir: m.breakoutJournalDir, journalSync: m.journalSync, artifactStateDir: m.artifactStateDir}
	return j.lockVLANAuthorityJournal(ctx)
}

func loadBreakoutRecord(j *vlanAuthorityJournal) (*breakoutRecord, error) {
	dir, err := j.root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() != ".lock" && entry.Name() != "breakout.json" && entry.Name() != "breakout.json.tmp" {
			return nil, fmt.Errorf("unrecognized breakout journal entry; inspect before writes")
		}
	}
	f, err := j.root.OpenFile("breakout.json", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := vlanAuthoritySecure(info, false); err != nil {
		return nil, err
	}
	var r breakoutRecord
	d := json.NewDecoder(io.LimitReader(f, 4<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return nil, fmt.Errorf("invalid breakout journal: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("trailing or oversized breakout journal")
	}
	checksum := r.Checksum
	r.Checksum = ""
	data, err := json.Marshal(r)
	if err != nil || checksum != vlanChangeHash(data) {
		return nil, fmt.Errorf("breakout journal checksum mismatch")
	}
	r.Checksum = checksum
	if err := validateBreakoutRecord(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// validateBreakoutRecord checks a decoded record: version and phase, the
// request and platform, and that the previous and desired layouts are
// complete layouts of the parent.
func validateBreakoutRecord(r *breakoutRecord) error {
	switch {
	case r.Version == 1 && r.Phase == "" && r.Defaults == nil && r.DefaultsBefore == nil && r.OIDs == nil && r.RollbackOIDs == nil && r.Failure == nil && r.RollbackError == "" && r.WasDirty == nil:
	case r.Version == breakoutRecordVersion && slices.Contains([]string{breakoutPhaseApplying, breakoutPhaseConfirmed, breakoutPhaseRollingBack, breakoutPhaseRolledBack}, r.Phase):
	default:
		return fmt.Errorf("invalid breakout journal version or phase")
	}
	if validateBreakoutRequest(&r.Request) != nil || validateBreakoutPlatform(&r.Platform) != nil || r.Platform.Port != r.Request.Port || !vlanAuthorityDigestValid(r.UnrelatedHash) || r.Before == nil || r.Native == nil || r.After == nil {
		return fmt.Errorf("invalid breakout journal identity or targets")
	}
	if err := breakoutConfigMatches(r.Before, &r.Platform, breakoutMode(r.Before, &r.Platform)); r.Version == breakoutRecordVersion && err != nil {
		return fmt.Errorf("invalid breakout journal previous layout: %w", err)
	}
	if err := breakoutConfigMatches(r.After, &r.Platform, r.Request.Mode); err != nil {
		return fmt.Errorf("invalid breakout journal desired target: %w", err)
	}
	return nil
}

func storeBreakoutRecord(j *vlanAuthorityJournal, r *breakoutRecord) error {
	old, err := loadBreakoutRecord(j)
	if err != nil {
		return err
	}
	if err := j.artifactPublication(old != nil && old.Pending); err != nil {
		return err
	}
	if artifactstate.CheckPending(j.artifactDir) != nil && r.Pending && (old == nil || !old.Pending || old.Request != r.Request) {
		return artifactstate.ErrReserved
	}
	copy := *r
	copy.Checksum = ""
	data, err := json.Marshal(copy)
	if err != nil {
		return err
	}
	copy.Checksum = vlanChangeHash(data)
	data, err = json.Marshal(copy)
	if err != nil {
		return err
	}
	const tmp = "breakout.json.tmp"
	if err := j.root.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := j.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := j.root.Rename(tmp, "breakout.json"); err != nil {
		return err
	}
	return j.sync()
}

// Call with configMutex AND the VLAN journal lock (if configured) held. Every
// writer uses VLAN -> breakout -> network ordering, including pending recovery.
func (m *SonicAgent) guardBreakoutWrites(ctx context.Context) (func(), error) {
	if m.breakoutJournalDir == "" {
		return m.guardNetworkWrites(ctx)
	}
	j, err := m.lockBreakoutJournal(ctx)
	if err != nil {
		return nil, err
	}
	r, err := loadBreakoutRecord(j)
	if err == nil && r != nil && r.Pending {
		err = fmt.Errorf("%s has pending breakout; reconcile its recorded request or inspect manually before other writes", r.Request.Port)
	}
	if err != nil {
		j.close()
		return nil, err
	}
	networkUnlock, err := m.guardNetworkWrites(ctx)
	if err != nil {
		j.close()
		return nil, err
	}
	return func() { networkUnlock(); j.close() }, nil
}
