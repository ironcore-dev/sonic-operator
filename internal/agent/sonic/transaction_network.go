// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// NetworkTableGroup is the transaction table group of the network kinds
// written through EnsureNetworkResource.
const NetworkTableGroup = "network"

// SetTransactionGuard installs the transaction engine's write guard. While a
// transaction is in flight, network writes and the writers that guard on
// them (VLAN, breakout) outside the transaction are refused, so that a
// rollback cannot undo them or be undone by them. Startup only.
func (m *SonicAgent) SetTransactionGuard(guard func(context.Context) error) {
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	m.transactionGuard = guard
}

func (m *SonicAgent) checkTransactionGuard(ctx context.Context) error {
	if m.transactionGuard == nil {
		return nil
	}
	return m.transactionGuard(ctx)
}

// transactionUnsaved reports whether a transaction may hold unsaved network
// writes: ctx runs inside one, or one is in flight (or the engine has not
// recovered its journal yet). Writes inside a transaction stamp the network
// journal's fingerprints as a save outside a transaction does, because
// Persist saves them all after confirmation and Restore puts the journal back
// on rollback, and later entries of the same transaction check them. Until
// Persist has run nothing is saved, so no network resource may be reported
// as persisted meanwhile.
func (m *SonicAgent) transactionUnsaved(ctx context.Context) bool {
	if txn.IsWithin(ctx) {
		return true
	}
	return m.checkTransactionGuard(ctx) != nil
}

// NetworkTransactionGroup returns the table group driver for the network
// kinds. It requires the network journal.
func (m *SonicAgent) NetworkTransactionGroup() (txn.Group, error) {
	if m.networkJournalDir == "" {
		return nil, fmt.Errorf("the network transaction group requires --network-journal-dir")
	}
	return &networkGroup{m: m}, nil
}

type networkGroup struct{ m *SonicAgent }

// PendingNetworkRequests returns the recorded request of every pending
// network journal record, in identity order. A pending record blocks every
// transaction of the network table group (Snapshot refuses it). The agent
// server completes them through RecoverNetworkResource, which only finishes
// the recorded operation, when the manager leaves recovery to the switch.
func (m *SonicAgent) PendingNetworkRequests(ctx context.Context) ([]agent.NetworkRequest, error) {
	if m.networkJournalDir == "" {
		return nil, nil
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		return nil, err
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		return nil, err
	}
	identities := slices.Sorted(maps.Keys(state.Records))
	var out []agent.NetworkRequest
	for _, identity := range identities {
		if p := state.Records[identity].Pending; p != nil {
			r := p.Request
			r.Spec = append(json.RawMessage(nil), p.Request.Spec...)
			out = append(out, r)
		}
	}
	return out, nil
}

// SameNetworkTarget reports whether two network requests are of the same
// kind and owner and address the same network identity (the target their
// specs select). An invalid spec matches nothing.
func SameNetworkTarget(a, b *agent.NetworkRequest) bool {
	if a == nil || b == nil || a.Kind != b.Kind || a.OwnerID != b.OwnerID {
		return false
	}
	x, err := networkIdentity(a)
	if err != nil {
		return false
	}
	y, err := networkIdentity(b)
	return err == nil && x == y
}

// networkSnapshot is the restore point of the network table group: the whole
// CONFIG_DB, the network journal and the saved startup configuration
// (config_db.json). Restore uses the journal to find the fields the
// transaction wrote and puts only those back, and uses Saved to leave or
// bring back the saved configuration as it was.
type networkSnapshot struct {
	Version int                  `json:"version"`
	DB      vlanChangeDB         `json:"db"`
	Journal *networkJournalState `json:"journal"`
	// Saved is the saved configuration file, byte for byte (base64; a
	// json.RawMessage would be compacted); set from version 2.
	Saved []byte `json:"saved,omitempty"`
}

// networkSnapshotVersion is the snapshot format written. Version 1 (without
// Saved) is still restored.
const networkSnapshotVersion = 2

func (g *networkGroup) Name() string { return NetworkTableGroup }

// Deadline: network writes are CONFIG_DB writes; the default deadline applies.
func (g *networkGroup) Deadline() time.Duration { return 0 }

// lock takes configMutex and the cooperating journal locks in the order every
// writer uses, and returns the locked network journal.
func (g *networkGroup) lock(ctx context.Context) (hostWriterLocks, func(), error) {
	m := g.m
	for !m.configMutex.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return hostWriterLocks{}, nil, err
		}
	}
	var locks hostWriterLocks
	var closers []func()
	unlock := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		m.configMutex.Unlock()
	}
	if m.journalDir != "" {
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			unlock()
			return hostWriterLocks{}, nil, err
		}
		locks.vlan = j
		closers = append(closers, j.close)
	}
	if m.breakoutJournalDir != "" {
		j, err := m.lockBreakoutJournal(ctx)
		if err != nil {
			unlock()
			return hostWriterLocks{}, nil, err
		}
		locks.breakout = j
		closers = append(closers, j.close)
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		unlock()
		return hostWriterLocks{}, nil, err
	}
	closers = append(closers, j.close)
	locks.network = j
	return locks, unlock, nil
}

// checkOtherWriters refuses a transaction while an operation outside the
// engine is unfinished: a management change that awaits its confirmation, or
// a pending VLAN, breakout or artifact operation. The generation's writes
// would be refused then, and the generation latched as failed although
// nothing is wrong with it.
func (g *networkGroup) checkOtherWriters(ctx context.Context, locks hostWriterLocks) error {
	if err := host.CheckPending(g.m.hostJournalDir); err != nil {
		return fmt.Errorf("a management change is unfinished: %w", err)
	}
	if locks.vlan != nil {
		if err := locks.vlan.checkPending(0); err != nil {
			return err
		}
	}
	if locks.breakout != nil {
		r, err := loadBreakoutRecord(locks.breakout)
		if err != nil {
			return err
		}
		if r != nil && r.Pending {
			return fmt.Errorf("breakout of %s is pending; complete it before a transaction", r.Request.Port)
		}
	}
	return g.m.artifactAdmission(ctx)
}

func (g *networkGroup) Snapshot(ctx context.Context) ([]byte, error) {
	locks, unlock, err := g.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := g.checkOtherWriters(ctx, locks); err != nil {
		return nil, err
	}
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	for identity, r := range state.Records {
		if r.Pending != nil {
			return nil, fmt.Errorf("network operation %s is pending; complete it before a transaction", identity)
		}
	}
	db, _, err := g.m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := g.m.savedConfigFile()
	if err != nil {
		return nil, savedConfigError(err)
	}
	if !json.Valid(saved) {
		return nil, fmt.Errorf("the saved configuration is not valid JSON")
	}
	// Persist saves through SONiC's host service on the system D-Bus. Refuse
	// now, before anything is written, when it cannot.
	if err := g.m.checkConfigSavePath(ctx); err != nil {
		return nil, err
	}
	g.m.txnPersistChecks = nil
	g.m.txnPreflightWait = networkPreflightWait
	return json.Marshal(networkSnapshot{Version: networkSnapshotVersion, DB: db, Journal: state, Saved: saved})
}

// Persist saves the configuration once the generation is confirmed, and
// runs the saved-input checks of the writes made in the transaction.
func (g *networkGroup) Persist(ctx context.Context) error {
	_, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m := g.m
	m.configDirty = true
	if st := m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
		return fmt.Errorf("config save: %s", st.Message)
	}
	for _, check := range m.txnPersistChecks {
		verified, err := check(ctx, m)
		if err != nil || !verified {
			return fmt.Errorf("saved startup inputs do not match the confirmed generation")
		}
	}
	m.txnPersistChecks = nil
	m.configDirty = false
	return nil
}

// networkFieldSet is a set of CONFIG_DB key/field pairs.
type networkFieldSet map[string]map[string]bool

func (s networkFieldSet) add(db vlanChangeDB) {
	for key, fields := range db {
		if s[key] == nil {
			s[key] = map[string]bool{}
		}
		for field := range fields {
			s[key][field] = true
		}
	}
}

func (s networkFieldSet) addRecord(r *networkRecord) {
	if r == nil {
		return
	}
	s.add(r.Fields)
	s.add(r.Owned)
	if r.Pending != nil {
		s.add(r.Pending.After)
		s.add(r.Pending.Owned)
		s.add(r.Pending.Before)
	}
}

// restrict returns the values of db for the fields in s.
func (s networkFieldSet) restrict(db vlanChangeDB) vlanChangeDB {
	out := vlanChangeDB{}
	for key, fields := range s {
		for field := range fields {
			if value, ok := db[key][field]; ok {
				if out[key] == nil {
					out[key] = map[string]string{}
				}
				out[key][field] = value
			}
		}
	}
	return out
}

// touchedNetworkFields returns the fields the transaction wrote or claimed:
// those of every journal record that differs between the snapshot and now.
//
// A record that differs only in its fingerprint needs a closer look. Every
// write refreshes the fingerprint of all other records, so it may not have
// been written at all; but writing a drifted field again changes nothing
// else either. Such a field counts only if the snapshot did not hold the
// recorded value and CONFIG_DB does now. Any other difference was made
// outside the transaction and is kept.
func touchedNetworkFields(before, after *networkJournalState, snapshot, now vlanChangeDB) networkFieldSet {
	set := networkFieldSet{}
	identities := map[string]bool{}
	for id := range before.Records {
		identities[id] = true
	}
	for id := range after.Records {
		identities[id] = true
	}
	for id := range identities {
		b, a := before.Records[id], after.Records[id]
		if reflect.DeepEqual(b, a) {
			continue
		}
		if b != nil && a != nil {
			same := *b
			same.Fingerprint = a.Fingerprint
			if reflect.DeepEqual(&same, a) {
				set.add(repairedFields(a.Fields, snapshot, now))
				continue
			}
		}
		set.addRecord(b)
		set.addRecord(a)
	}
	return set
}

// repairedFields returns the recorded fields whose value is in now but was
// not in the snapshot.
func repairedFields(recorded, snapshot, now vlanChangeDB) vlanChangeDB {
	out := vlanChangeDB{}
	for key, fields := range recorded {
		for field, value := range fields {
			old, had := snapshot[key][field]
			current, has := now[key][field]
			if (had && old == value) || !has || current != value {
				continue
			}
			if out[key] == nil {
				out[key] = map[string]string{}
			}
			out[key][field] = value
		}
	}
	return out
}

// Restore puts back the CONFIG_DB fields that the transaction's network
// journal records cover and the network journal itself. Fields outside those
// records, including foreign ones and those of other writers, are not
// touched.
//
// The saved configuration is left alone when it is still the one in the
// snapshot: writes inside a transaction do not save, so an unconfirmed
// generation normally never reaches config_db.json, and saving here would
// persist running changes that nobody saved. Only when the saved
// configuration changed since the snapshot (the transaction reached persist
// and then failed, or another writer saved) is the restored running
// configuration saved, because the agent cannot write config_db.json
// itself; the restored fields are then checked against the snapshot.
func (g *networkGroup) Restore(ctx context.Context, data []byte) error {
	var snap networkSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil || snap.Version < 1 || snap.Version > networkSnapshotVersion || snap.Journal == nil || snap.Journal.Records == nil || (snap.Version >= 2 && !json.Valid(snap.Saved)) {
		return fmt.Errorf("invalid network snapshot")
	}
	m := g.m
	ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	locks, unlock, err := g.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := loadNetworkJournal(locks.network)
	if err != nil {
		return err
	}
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	touched := touchedNetworkFields(snap.Journal, current, snap.DB, db)
	to := touched.restrict(snap.DB)
	if err := m.restoreNetworkFields(ctx, db, raw, touched, to, current); err != nil {
		return err
	}
	restored := *snap.Journal
	restored.Records = maps.Clone(snap.Journal.Records)
	if !reflect.DeepEqual(current.Records, restored.Records) {
		// Not storeNetworkJournal: an artifact reservation made meanwhile
		// refuses new work, but a rollback must finish.
		if err := artifactstate.CheckRecovery(m.artifactStateDir); err != nil {
			return fmt.Errorf("network journal restore: %w", err)
		}
		if err := writeNetworkJournal(locks.network, &restored); err != nil {
			return fmt.Errorf("network journal restore: %w", err)
		}
	}
	db, _, err = m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(touched.restrict(db), to) {
		return fmt.Errorf("network restore not verified in CONFIG_DB")
	}
	m.txnPersistChecks = nil
	if snap.Saved != nil {
		current, err := m.savedConfigFile()
		if err != nil {
			return fmt.Errorf("read the saved configuration after network restore: %w", err)
		}
		if bytes.Equal(current, snap.Saved) {
			return nil
		}
	}
	m.configDirty = true
	if st := m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
		return fmt.Errorf("config save after network restore: %s", st.Message)
	}
	m.configDirty = false
	if snap.Saved != nil {
		current, err := m.savedConfigFile()
		if err != nil {
			return fmt.Errorf("read the saved configuration after network restore: %w", err)
		}
		if keys := savedRowsDiffer(touched, snap.Saved, current); len(keys) > 0 {
			// Running and saved differed for these rows before the
			// transaction; the save wrote the restored running values.
			log.Printf("network restore: saved rows %v now hold the restored running values, not the previously saved ones", keys)
		}
	}
	return nil
}

// restoreNetworkFields writes the touched fields back to their values in to.
// A port that moved between VLANs moves back in two steps, as it moved (see
// casVLANChangeOrdered); current is the network journal before the restore.
func (m *SonicAgent) restoreNetworkFields(ctx context.Context, db vlanChangeDB, raw string, touched networkFieldSet, to vlanChangeDB, current *networkJournalState) error {
	covered := vlanChangeDB{}
	for _, r := range current.Records {
		maps.Copy(covered, r.Owned)
	}
	var written []string
	for step := 0; ; step++ {
		from := touched.restrict(db)
		if reflect.DeepEqual(from, to) {
			return nil
		}
		if step == 2 {
			return fmt.Errorf("CONFIG_DB changed during network restore; retrying")
		}
		m.configDirty = true
		first, _ := untaggedMoves(from, to)
		applied, done, err := m.casVLANChangeOrdered(ctx, raw, from, to, covered)
		var wait *vlanMoveWaitError
		if errors.As(err, &wait) {
			// The step wrote nothing: what is written is known.
			return fmt.Errorf("network restore stopped before its next write, which wrote nothing: %w; written by this restore: %s; not written yet: %s; the rollback resumes from here on retry", err, restoreKeys(written), restoreKeys(changedKeys(from, to)))
		}
		if err != nil {
			return fmt.Errorf("network restore write outcome uncertain: %w", err)
		}
		if !applied {
			return fmt.Errorf("CONFIG_DB changed during network restore; retrying")
		}
		if done {
			return nil
		}
		// The first of two steps: the port left its VLAN, alone.
		written = append(written, slices.Sorted(maps.Keys(first))...)
		if db, raw, err = m.vlanChangeSnapshot(ctx); err != nil {
			return err
		}
	}
}

// changedKeys returns the sorted keys whose rows differ between from and to.
func changedKeys(from, to vlanChangeDB) []string {
	keys := map[string]bool{}
	for key := range from {
		keys[key] = true
	}
	for key := range to {
		keys[key] = true
	}
	var out []string
	for key := range keys {
		if !maps.Equal(from[key], to[key]) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

func restoreKeys(keys []string) string {
	if len(keys) == 0 {
		return "nothing"
	}
	return strings.Join(keys, ", ")
}

// savedRowsDiffer returns the touched keys whose rows differ between two
// saved configuration files.
func savedRowsDiffer(touched networkFieldSet, before, after []byte) []string {
	var b, a map[string]map[string]any
	if json.Unmarshal(before, &b) != nil || json.Unmarshal(after, &a) != nil {
		return []string{"(unparseable saved configuration)"}
	}
	var out []string
	for key := range touched {
		table, row, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		if !reflect.DeepEqual(b[table][row], a[table][row]) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}
