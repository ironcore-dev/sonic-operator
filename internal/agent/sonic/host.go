// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

func (m *SonicAgent) ConfigureHostJournal(dir string) error {
	artifactDir := m.artifactStateDir
	if artifactDir == "" {
		artifactDir = artifactstate.DefaultDir
	}
	if err := host.ValidateJournalPaths(dir, m.journalDir, m.breakoutJournalDir, m.networkJournalDir, artifactDir); err != nil {
		return err
	}
	if !filepath.IsAbs(dir) {
		return host.ErrStorage
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return host.ErrStorage
	}
	m.hostJournalDir = dir
	return nil
}

type hostCASKey struct{}

func hostDatabase(db vlanChangeDB) host.Database {
	out := host.Database{}
	for key, fields := range db {
		table, row, ok := strings.Cut(key, "|")
		if ok && slices.Contains(host.HostTables, table) {
			if out[table] == nil {
				out[table] = map[string]map[string]string{}
			}
			out[table][row] = fields
		}
	}
	return out
}
func hostChanges(before, after host.Database) (vlanChangeDB, vlanChangeDB, error) {
	old, new := vlanChangeDB{}, vlanChangeDB{}
	tables := map[string]bool{}
	for t := range before {
		tables[t] = true
	}
	for t := range after {
		tables[t] = true
	}
	for t := range tables {
		rows := map[string]bool{}
		for k := range before[t] {
			rows[k] = true
		}
		for k := range after[t] {
			rows[k] = true
		}
		for row := range rows {
			a, b := before[t][row], after[t][row]
			if reflect.DeepEqual(a, b) {
				continue
			}
			allowed := (t == "NTP" && row == "global") || t == "NTP_SERVER" || t == "SNMP_COMMUNITY" || t == "SNMP_USER" || (t == "SNMP" && (row == "LOCATION" || row == "CONTACT")) || (t == "MGMT_INTERFACE" && strings.HasPrefix(row, "eth0|"))
			if !allowed {
				return nil, nil, host.ErrInvalid
			}
			if a != nil {
				old[t+"|"+row] = a
			}
			if b != nil {
				new[t+"|"+row] = b
			}
		}
	}
	return old, new, nil
}

// NewHostNative reuses the existing full-snapshot CAS and writer lock order,
// while the host protocol itself exposes only typed management/system settings.
func (m *SonicAgent) NewHostNative() *host.Native {
	n := &host.Native{
		BaseMAC: func(ctx context.Context) (string, error) {
			db, _, err := m.vlanChangeSnapshot(ctx)
			if err != nil {
				return "", host.ErrNative
			}
			return db["DEVICE_METADATA|localhost"]["mac"], nil
		},
		Load: func(ctx context.Context) (host.Database, error) {
			db, _, e := m.vlanChangeSnapshot(ctx)
			if e != nil {
				return nil, host.ErrNative
			}
			return hostDatabase(db), nil
		},
		CAS: func(ctx context.Context, before, after host.Database) error {
			old, next, e := hostChanges(before, after)
			if e != nil {
				return e
			}
			db, raw, e := m.vlanChangeSnapshot(ctx)
			if e != nil || !reflect.DeepEqual(hostDatabase(db), before) {
				return host.ErrConflict
			}
			if len(old) == 0 && len(next) == 0 {
				return nil
			}
			ok, e := m.casVLANChange(context.WithValue(ctx, hostCASKey{}, true), raw, old, next)
			if e != nil || !ok {
				return host.ErrConflict
			}
			return nil
		},
		Save: func(ctx context.Context) error {
			if st := m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
				return host.ErrNative
			}
			return nil
		},
		// Persist saves also where Save is not called: inside a
		// transaction (see host.Native.Persist).
		Persist: func(ctx context.Context) error {
			if st := m.saveConfigLocked(ctx); st != nil && st.Code != 0 {
				return host.ErrNative
			}
			return nil
		},
		WithTransactionLocks: m.withHostTransactionLocks,
		WithMutation:         m.withHostMutation,
		WithRecovery:         m.withHostRecordedRecovery,
		BeforePublication:    func(context.Context) error { return artifactstate.CheckPending(m.artifactStateDir) },
		// Host writes save the whole CONFIG_DB, which would persist an
		// unconfirmed transaction.
		BeforeChange:    m.checkTransactionGuard,
		BeforeRecovery:  m.recoverHostDependencies,
		Programs:        m.hostPrograms,
		ContainerAccess: m.ContainerAccess,
	}
	if m.hostUnits != nil {
		n.Host = m.hostUnits
	}
	return n
}
func (m *SonicAgent) withHostMutation(ctx context.Context, fn func() error) error {
	return m.withHostWriterLocks(ctx, func(locks hostWriterLocks) error {
		if err := checkHostDependencies(locks); err != nil {
			return err
		}
		if err := m.artifactAdmission(ctx); err != nil {
			return err
		}
		return fn()
	})
}

// withHostTransactionLocks holds the writer locks for the transaction
// engine's host table groups, without the admission checks: a restore must
// finish while a network operation that the network group restores after it
// is pending, and the engine already checked those before its snapshot.
func (m *SonicAgent) withHostTransactionLocks(ctx context.Context, fn func(context.Context) error) error {
	return m.withHostWriterLocks(ctx, func(hostWriterLocks) error {
		return fn(context.WithValue(ctx, artifactRecoveryKey{}, true))
	})
}

// Only Engine.RecoverExpired enters here; its persisted expired transaction and
// Native Before/Candidate checks remain the replay authority.
func (m *SonicAgent) withHostRecordedRecovery(ctx context.Context, fn func(context.Context) error) error {
	return m.withHostWriterLocks(ctx, func(locks hostWriterLocks) error {
		if err := checkHostDependencies(locks); err != nil {
			return err
		}
		if err := artifactstate.CheckRecovery(m.artifactStateDir); err != nil {
			return err
		}
		return fn(context.WithValue(ctx, artifactRecoveryKey{}, true))
	})
}

func checkHostDependencies(locks hostWriterLocks) error {
	if locks.vlan != nil {
		if err := locks.vlan.checkPending(0); err != nil {
			return host.ErrConflict
		}
	}
	if locks.breakout != nil {
		r, e := loadBreakoutRecord(locks.breakout)
		if e != nil {
			return host.ErrStorage
		}
		if r != nil && r.Pending {
			return host.ErrConflict
		}
	}
	if locks.network != nil {
		r, e := loadNetworkJournal(locks.network)
		if e != nil {
			return host.ErrStorage
		}
		for _, record := range r.Records {
			if record.Pending != nil {
				return host.ErrConflict
			}
		}
	}
	return nil
}

type hostWriterLocks struct{ vlan, breakout, network *vlanAuthorityJournal }

func (m *SonicAgent) withHostWriterLocks(ctx context.Context, fn func(hostWriterLocks) error) error {
	for !m.configMutex.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return err
		}
	}
	defer m.configMutex.Unlock()
	var locks hostWriterLocks
	if m.journalDir != "" {
		j, e := m.lockVLANAuthorityJournal(ctx)
		if e != nil {
			return host.ErrStorage
		}
		defer j.close()
		locks.vlan = j
	}
	if m.breakoutJournalDir != "" {
		j, e := m.lockBreakoutJournal(ctx)
		if e != nil {
			return host.ErrStorage
		}
		defer j.close()
		locks.breakout = j
	}
	if m.networkJournalDir != "" {
		j, e := m.lockNetworkJournal(ctx)
		if e != nil {
			return host.ErrStorage
		}
		defer j.close()
		locks.network = j
	}
	return fn(locks)
}
