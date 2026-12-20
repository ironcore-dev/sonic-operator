// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// Table groups of the agent's transaction engine for the host kinds. A
// generation that carries a Management or System entry is applied by the
// engine (snapshot, journal, watchdog, apply, verify, confirm, persist); the
// commit-confirm transaction of Engine.Ensure is not used for it.
const (
	ManagementTableGroup = "management"
	SystemTableGroup     = "system"
)

// ManagementDeadline is the commit-confirm deadline of a generation that
// changes management configuration. It is longer than txn.DefaultDeadline:
// a changed MAC cycles the management link, verification pings each
// gateway, and the manager has to reach the switch again over a new
// connection on the management network it just changed. 120 s is the
// commit-confirm window the host write path has always used by default
// (spec.rollbackSeconds), so a switch that a change cuts off is not
// unreachable for longer than operators already plan for. The engine keeps
// a quarter of it (30 s) for the confirmation; apply and verify get 90 s.
const ManagementDeadline = 120 * time.Second

// ErrTransactionRequired refuses a host entry outside the transaction
// engine: without it nothing would roll the change back.
var ErrTransactionRequired = errors.New("management and system configuration in a SwitchConfig generation requires the transaction engine (--switchconfig-transactions)")

type candidateKey struct{}

// restoringKey marks the context of a table group's Restore.
type restoringKey struct{}

// saveOutsideTransaction saves the running configuration, except inside a
// transaction or a table group's Restore: the engine saves a generation only
// after its confirmation, and a restore of the network group, which runs
// after the host groups', decides whether the saved configuration has to be
// written again. Saving earlier would save the unconfirmed generation.
func (n *Native) saveOutsideTransaction(ctx context.Context) error {
	if txn.IsWithin(ctx) || ctx.Value(restoringKey{}) != nil {
		return nil
	}
	return n.Save(ctx)
}

// WithManagementCandidate records in ctx the management configuration that
// the transaction started with ctx applies. The management snapshot keeps it:
// a restore may remove only addresses of the snapshot or of the candidate.
func WithManagementCandidate(ctx context.Context, m Management) context.Context {
	return context.WithValue(ctx, candidateKey{}, m)
}

// managementFiles and systemFiles are the native files the groups' writes
// change. A restore puts each back byte for byte, or removes it when it was
// absent.
var (
	managementFiles = map[string]os.FileMode{"/etc/network/interfaces": 0o644, bootFile: 0o600, macDropIn: 0o644}
	ntpFiles        = map[string]os.FileMode{"/etc/chrony/chrony.conf": 0o644, "/etc/ntpsec/ntp.conf": 0o644, chronyStepFile: 0o644}
	snmpFiles       = map[string]os.FileMode{snmpBootstrapPath: 0o600}
)

var (
	managementTables = []string{"MGMT_INTERFACE"}
	ntpTables        = []string{"NTP", "NTP_SERVER"}
	snmpTables       = []string{"SNMP", "SNMP_COMMUNITY", "SNMP_USER"}
)

// hostRowWritable mirrors the rows a host write may change (the CAS
// allowlist of the SONiC adapter). Restore changes no other row.
func hostRowWritable(table, row string) bool {
	switch table {
	case "NTP":
		return row == "global"
	case "NTP_SERVER", "SNMP_COMMUNITY", "SNMP_USER":
		return true
	case "SNMP":
		return row == "LOCATION" || row == "CONTACT"
	case "MGMT_INTERFACE":
		return strings.HasPrefix(row, "eth0|")
	}
	return false
}

// hostTxnSnapshot is the restore point of a host table group. It holds the
// group's writable CONFIG_DB rows and native files, which can contain SNMP
// credentials: the transaction journal directory is private, like the saved
// configuration that holds the same values.
type hostTxnSnapshot struct {
	Version int `json:"version"`
	// Claim is the group's claim in the host record.
	Claim *claim `json:"claim,omitempty"`
	// RolledBack is the record's rolled-back claim (management only).
	RolledBack *claim `json:"rolledBack,omitempty"`
	// Rows are the writable rows of the group's tables.
	Rows Database `json:"rows"`
	// Files maps each native file to its content; nil when it was absent.
	Files map[string]*[]byte `json:"files"`
	// Runtime is the management runtime (addresses, routes, active MAC).
	// A management snapshot always holds it: Snapshot fails without it.
	Runtime *Snapshot `json:"runtime,omitempty"`
	// Candidate is the management configuration the transaction applies.
	Candidate *Management `json:"candidate,omitempty"`
}

const hostTxnSnapshotVersion = 1

// hostGroup is the transaction table group of one host kind.
type hostGroup struct {
	e *Engine
	n *Native
	// management selects the management group; otherwise system.
	management bool
}

// TransactionGroups returns the management and system table groups. Their
// writes never save the configuration: the network table group, which every
// SwitchConfig plan lists first, saves it after confirmation and decides on
// rollback whether the saved configuration has to be written again. Each
// group's Persist saves as well, so that its rows are checked in the saved
// configuration.
func (e *Engine) TransactionGroups() ([]txn.Group, error) {
	n, ok := e.backend.(*Native)
	if !ok || n.WithTransactionLocks == nil {
		return nil, fmt.Errorf("the host backend does not support transactions")
	}
	return []txn.Group{&hostGroup{e: e, n: n, management: true}, &hostGroup{e: e, n: n}}, nil
}

func (g *hostGroup) Name() string {
	if g.management {
		return ManagementTableGroup
	}
	return SystemTableGroup
}

// Deadline: see ManagementDeadline. System changes are CONFIG_DB writes and
// a daemon restart; the default deadline applies.
func (g *hostGroup) Deadline() time.Duration {
	if g.management {
		return ManagementDeadline
	}
	return 0
}

func (g *hostGroup) tables() []string {
	if g.management {
		return managementTables
	}
	return append(slices.Clone(ntpTables), snmpTables...)
}

func (g *hostGroup) files() map[string]os.FileMode {
	if g.management {
		return managementFiles
	}
	out := maps.Clone(ntpFiles)
	maps.Copy(out, snmpFiles)
	return out
}

func (g *hostGroup) claimOf(r *record) **claim {
	if g.management {
		return &r.Management
	}
	return &r.System
}

// writableRows returns the writable rows of tables in db.
func writableRows(db Database, tables []string) Database {
	out := Database{}
	for _, table := range tables {
		for row, fields := range db[table] {
			if !hostRowWritable(table, row) {
				continue
			}
			if out[table] == nil {
				out[table] = map[string]map[string]string{}
			}
			out[table][row] = maps.Clone(fields)
		}
	}
	return out
}

func rowsEqual(a, b Database, tables []string) bool {
	return scopedEqual(writableRows(a, tables), writableRows(b, tables), tables...)
}

func fileEqual(a, b *[]byte) bool {
	return (a == nil) == (b == nil) && (a == nil || bytes.Equal(*a, *b))
}

func filesEqual(a, b map[string]*[]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for path, content := range a {
		other, ok := b[path]
		if !ok || !fileEqual(content, other) {
			return false
		}
	}
	return true
}

func (n *Native) readFiles(paths map[string]os.FileMode) (map[string]*[]byte, error) {
	out := map[string]*[]byte{}
	for path := range paths {
		b, err := n.read(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			out[path] = nil
		case err != nil:
			return nil, fmt.Errorf("read %s: %w", path, err)
		default:
			out[path] = &b
		}
	}
	return out, nil
}

func (n *Native) removeFile(path string) error {
	if n.RemoveFile != nil {
		return n.RemoveFile(path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrNative
	}
	return nil
}

// requireRestoreDestinations refuses, with Host, a restore that would put a
// file back in a directory the agent cannot write (requireDestinations):
// it checks the directory of each file that differs from want.
func (n *Native) requireRestoreDestinations(want map[string]*[]byte, modes map[string]os.FileMode) error {
	if n.Host == nil {
		return nil
	}
	current, err := n.readFiles(modes)
	if err != nil {
		return err
	}
	var dirs []string
	for path := range modes {
		if !fileEqual(want[path], current[path]) {
			dirs = append(dirs, filepath.Dir(path))
		}
	}
	return n.requireDestinations(dirs...)
}

// restoreFiles puts every file back to its snapshot content. It reports
// which files it changed.
func (n *Native) restoreFiles(want map[string]*[]byte, modes map[string]os.FileMode) ([]string, error) {
	current, err := n.readFiles(modes)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, path := range slices.Sorted(maps.Keys(modes)) {
		w, c := want[path], current[path]
		if fileEqual(w, c) {
			continue
		}
		changed = append(changed, path)
		if w == nil {
			err = n.removeFile(path)
		} else {
			err = n.write(path, *w, modes[path])
		}
		if err != nil {
			return changed, fmt.Errorf("restore %s: %w", path, err)
		}
	}
	return changed, nil
}

func (g *hostGroup) Snapshot(ctx context.Context) ([]byte, error) {
	var out []byte
	err := g.e.withExclusiveRecord(ctx, g.n.transactionLocks, func(locked context.Context, r *record) error {
		if r.Pending != nil {
			return fmt.Errorf("a management change of the host write path awaits its confirmation or recovery; it must finish before a transaction")
		}
		db, err := g.n.Load(locked)
		if err != nil {
			return fmt.Errorf("read the host tables: %w", err)
		}
		files, err := g.n.readFiles(g.files())
		if err != nil {
			return err
		}
		snap := hostTxnSnapshot{Version: hostTxnSnapshotVersion, Claim: *g.claimOf(r), Rows: writableRows(db, g.tables()), Files: files}
		if g.management {
			snap.RolledBack = r.RolledBack
			// Without the runtime (addresses, routes, rules, active MAC) a
			// restore could put back only the rows and files. A failed read
			// refuses the transaction before anything is written, also when
			// it would succeed moments later in EnsureWithin.
			rt, err := g.n.Snapshot(locked)
			if err != nil {
				return fmt.Errorf("read the management runtime: %w", err)
			}
			snap.Runtime = &rt
			if m, ok := ctx.Value(candidateKey{}).(Management); ok {
				snap.Candidate = &m
			}
		}
		out, err = json.Marshal(snap)
		return err
	})
	return out, err
}

// Persist checks that the saved configuration holds the group's rows as
// they run, and saves the configuration when it does not. The network group,
// which every plan lists first, has saved it already then.
func (g *hostGroup) Persist(ctx context.Context) error {
	return g.n.transactionLocks(ctx, func(locked context.Context) error {
		held := func() (bool, error) {
			db, err := g.n.Load(locked)
			if err != nil {
				return false, err
			}
			saved, err := g.n.saved()
			if err != nil {
				return false, fmt.Errorf("read the saved configuration: %w", err)
			}
			return rowsEqual(db, saved, g.tables()), nil
		}
		ok, err := held()
		if err != nil || ok {
			return err
		}
		if g.n.Persist == nil {
			return ErrStorage
		}
		if err := g.n.Persist(locked); err != nil {
			return fmt.Errorf("config save: %w", err)
		}
		if ok, err = held(); err == nil && !ok {
			err = fmt.Errorf("the saved configuration does not hold the %s rows of the confirmed generation", g.Name())
		}
		return err
	})
}

// Restore puts the group back to its snapshot: the writable rows of its
// tables, the management runtime, the native files and daemons, and the
// group's claim in the host record. It does not save the configuration (see
// TransactionGroups). It takes only the writer locks: a restore must finish
// even while a network operation that the network group restores afterwards
// is pending.
func (g *hostGroup) Restore(ctx context.Context, data []byte) error {
	var snap hostTxnSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil || snap.Version != hostTxnSnapshotVersion || snap.Files == nil {
		return fmt.Errorf("invalid %s snapshot", g.Name())
	}
	ctx = context.WithValue(ctx, restoringKey{}, true)
	return g.e.withExclusiveRecord(ctx, g.n.transactionLocks, func(locked context.Context, r *record) error {
		var err error
		if g.management {
			err = g.restoreManagement(locked, &snap)
		} else {
			err = g.restoreSystem(locked, &snap)
		}
		if err != nil {
			return err
		}
		db, err := g.n.Load(locked)
		if err != nil {
			return err
		}
		if !rowsEqual(db, snap.Rows, g.tables()) {
			return fmt.Errorf("%s restore not verified in CONFIG_DB", g.Name())
		}
		files, err := g.n.readFiles(g.files())
		if err != nil {
			return err
		}
		if !filesEqual(files, snap.Files) {
			return fmt.Errorf("%s restore not verified in the native files", g.Name())
		}
		changed := false
		if c := g.claimOf(r); !reflect.DeepEqual(*c, snap.Claim) {
			*c, changed = snap.Claim, true
		}
		if g.management && !reflect.DeepEqual(r.RolledBack, snap.RolledBack) {
			r.RolledBack, changed = snap.RolledBack, true
		}
		if changed {
			g.e.proof = proof{}
			return g.e.save(r)
		}
		return nil
	})
}

// restoreRows writes the snapshot's writable rows of tables back.
func (g *hostGroup) restoreRows(ctx context.Context, want Database, tables []string) (bool, error) {
	db, err := g.n.Load(ctx)
	if err != nil {
		return false, err
	}
	if rowsEqual(db, want, tables) {
		return false, nil
	}
	after := cloneDB(db)
	for _, table := range tables {
		for row := range after[table] {
			if hostRowWritable(table, row) {
				delete(after[table], row)
			}
		}
		for row, fields := range want[table] {
			if after[table] == nil {
				after[table] = map[string]map[string]string{}
			}
			after[table][row] = maps.Clone(fields)
		}
	}
	if err := g.n.CAS(ctx, db, after); err != nil {
		return true, fmt.Errorf("restore the %s rows: %w", g.Name(), err)
	}
	return true, nil
}

func (g *hostGroup) restoreManagement(ctx context.Context, snap *hostTxnSnapshot) error {
	// Snapshot refuses a transaction whose management runtime it cannot
	// read. A snapshot without it cannot prove the kernel restored: the
	// restore stops with this error instead of reporting it done.
	if snap.Runtime == nil {
		return fmt.Errorf("the management snapshot holds no runtime state; restore the management interface by hand")
	}
	current, err := g.n.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("read the management runtime: %w", err)
	}
	db, err := g.n.Load(ctx)
	if err != nil {
		return err
	}
	// A file it would put back in a directory the agent cannot write stops
	// the restore here, before the CAS and every write, and says which.
	if err := g.n.requireRestoreDestinations(snap.Files, managementFiles); err != nil {
		return fmt.Errorf("restore the management interface: %w", err)
	}
	if !rowsEqual(db, snap.Rows, managementTables) || !managementEqual(current.Management, snap.Runtime.Management) || current.ActiveMAC != snap.Runtime.ActiveMAC {
		// The restore renders and writes the kernel state with the
		// switch's programs. Without one it stops here, before the CAS
		// and every write, and says which.
		if err := g.n.missingPrograms(ctx, "Management", nil); err != nil {
			return fmt.Errorf("restore the management interface: %w", err)
		}
		candidate := snap.Runtime.Management
		if snap.Candidate != nil {
			candidate = *snap.Candidate
		}
		owned := candidate.MAC != ""
		scope := RecoveryScope{MACOwned: &owned, Before: *snap.Runtime, Candidate: candidate, ObservedActiveMAC: snap.Runtime.ActiveMAC}
		if err := g.n.RestoreManagement(ctx, scope); err != nil {
			return fmt.Errorf("restore the management interface: %w", err)
		}
	}
	changed, err := g.n.restoreFiles(snap.Files, managementFiles)
	if err != nil {
		return err
	}
	if slices.Contains(changed, macDropIn) {
		if _, err := g.n.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("reload systemd after restoring %s: %w", macDropIn, err)
		}
	}
	return nil
}

func (g *hostGroup) restoreSystem(ctx context.Context, snap *hostTxnSnapshot) error {
	// A file it would put back in a directory the agent cannot write stops
	// the restore here, before the owed-restart marker, the rows and every
	// file are written.
	if err := g.n.requireRestoreDestinations(snap.Files, g.files()); err != nil {
		return fmt.Errorf("restore the system settings: %w", err)
	}
	// The SNMP daemon restart is owed from the moment the SNMP rows or files
	// are put back until it has run: a retried restore finds them restored
	// already and would skip it. A durable marker records it first.
	snmpOwed, err := g.n.runtimeMarked(snmpRestartOwed)
	if err != nil {
		return err
	}
	if snmpOwed {
		// A restart owed by an earlier attempt: refuse before the rows
		// and files are written again.
		if err := g.n.snmpRestartPrograms(ctx); err != nil {
			return fmt.Errorf("restore SNMP: %w", err)
		}
	} else {
		differs, err := g.snmpDiffers(ctx, snap)
		if err != nil {
			return err
		}
		if differs {
			// Also when the transaction changed only NTP: SNMP rows
			// that changed meanwhile restart snmpd. Every step of that
			// restart must be available before anything is written.
			if err := g.n.snmpRestartPrograms(ctx); err != nil {
				return fmt.Errorf("restore SNMP: %w", err)
			}
			if err := g.n.writeRuntime(snmpRestartOwed, struct{}{}); err != nil {
				return fmt.Errorf("record the owed SNMP restart: %w", err)
			}
			snmpOwed = true
		}
	}
	ntpRows, err := g.restoreRows(ctx, snap.Rows, ntpTables)
	if err != nil {
		return err
	}
	if _, err := g.restoreRows(ctx, snap.Rows, snmpTables); err != nil {
		return err
	}
	ntpChanged, err := g.n.restoreFiles(snap.Files, ntpFiles)
	if err != nil {
		return err
	}
	if _, err := g.n.restoreFiles(snap.Files, snmpFiles); err != nil {
		return err
	}
	if ntpRows || len(ntpChanged) > 0 {
		service := "chrony.service"
		if p, err := g.n.profile(ctx, "System"); err == nil {
			if profile, err := g.n.ntpProfile(p); err == nil {
				service = profile.service
			}
		}
		if _, err := g.n.run(ctx, "systemctl", "restart", service); err != nil {
			return fmt.Errorf("restart %s after the NTP restore: %w", service, err)
		}
	}
	if snmpOwed {
		if err := g.restartSNMP(ctx, snap); err != nil {
			return err
		}
		if err := g.n.removeRuntime(snmpRestartOwed); err != nil {
			return fmt.Errorf("clear the owed SNMP restart: %w", err)
		}
	}
	return nil
}

// snmpRestartOwed marks, in the native runtime state, an SNMP restore whose
// daemon restart has not completed.
const snmpRestartOwed = "snmp.restore-restart.json"

// snmpDiffers reports whether the SNMP rows or files differ from snap.
func (g *hostGroup) snmpDiffers(ctx context.Context, snap *hostTxnSnapshot) (bool, error) {
	db, err := g.n.Load(ctx)
	if err != nil {
		return false, err
	}
	if !rowsEqual(db, snap.Rows, snmpTables) {
		return true, nil
	}
	files, err := g.n.readFiles(snmpFiles)
	if err != nil {
		return false, err
	}
	for path, content := range files {
		if !fileEqual(content, snap.Files[path]) {
			return true, nil
		}
	}
	return false, nil
}

// restartSNMP restarts snmpd on the restored configuration. A stopping
// snmpd persists its loaded USM users, so a daemon with persisted users is
// stopped, scrubbed and started (prepareSNMPActivation); there is no plain
// restart to fall back to, which would bring a rolled-back user back. The
// restart is verified: the daemon persists exactly the users of the restored
// SNMP_USER rows.
func (g *hostGroup) restartSNMP(ctx context.Context, snap *hostTxnSnapshot) error {
	_, command, err := g.n.prepareSNMPActivation(ctx, "snmp.service")
	if err != nil {
		return fmt.Errorf("prepare the snmp restart after the SNMP restore: %w", err)
	}
	if _, err := g.n.run(ctx, command...); err != nil {
		return fmt.Errorf("restart snmp after the SNMP restore: %w", err)
	}
	want := slices.Sorted(maps.Keys(snap.Rows["SNMP_USER"]))
	ready, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		evidence, err := g.n.daemonEvidence(ready, "snmp")
		if err == nil && slices.Equal(want, slices.Sorted(slices.Values(evidence.PersistedUsers))) {
			return nil
		}
		select {
		case <-ready.Done():
			return fmt.Errorf("snmp does not run the restored SNMPv3 users after the SNMP restore")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// EnsureWithin applies q inside the agent's transaction engine. It records
// the claim like Ensure but no pending transaction of its own and saves
// nothing: the engine journals, confirms, persists and, on rollback,
// restores through the table groups. A setting that is already in place is
// only claimed.
func (e *Engine) EnsureWithin(ctx context.Context, q Request) (out Result, err error) {
	if !txn.IsWithin(ctx) {
		return out, ErrTransactionRequired
	}
	if ValidateRequest(q) != nil {
		return out, ErrInvalid
	}
	err = e.withExclusiveRecord(ctx, e.backend.Exclusive, func(locked context.Context, r *record) error {
		c := r.System
		if q.Kind == "Management" {
			c = r.Management
		}
		if !ownerMatches(c, q) {
			return fmt.Errorf("%w: the switch's %s is claimed by another object", ErrConflict, strings.ToLower(q.Kind))
		}
		if r.Pending != nil {
			return fmt.Errorf("%w: a management change of the host write path is pending", ErrConflict)
		}
		claimIt := func() error {
			if q.Kind == "Management" {
				r.Management = requestClaim(q)
				if r.RolledBack != nil && *r.RolledBack == *requestClaim(q) {
					r.RolledBack = nil
				}
			} else {
				r.System = requestClaim(q)
			}
			return e.save(r)
		}
		current, er := e.backend.Observe(locked, q)
		if er == nil && current.ConfigurationVerified && current.RuntimeVerified && current.GatewayVerified {
			if er = claimIt(); er != nil {
				return er
			}
			out = current
			out.Owner, out.Recovery = q.Owner, "Idle"
			return nil
		}
		if er = e.backend.Validate(locked, q); er != nil {
			if errors.Is(er, ErrProgramsMissing) {
				return er
			}
			return fmt.Errorf("%w: the switch refused the %s configuration (host profile, templates or current state)", ErrNative, strings.ToLower(q.Kind))
		}
		if er = claimIt(); er != nil {
			return er
		}
		if q.Kind == "System" {
			if er = e.backend.ApplySystem(locked, q); er != nil {
				return fmt.Errorf("%w: applying the system configuration failed", ErrNative)
			}
		} else {
			before, er := e.backend.Snapshot(locked)
			if er != nil {
				return fmt.Errorf("%w: the management interface could not be read", ErrNative)
			}
			if er = e.backend.ApplyManagement(locked, before, *q.Management); er != nil {
				return fmt.Errorf("%w: applying the management configuration failed", ErrNative)
			}
		}
		out, er = e.backend.Observe(locked, q)
		if er != nil {
			return fmt.Errorf("%w: the %s configuration could not be read back", ErrNative, strings.ToLower(q.Kind))
		}
		out.Owner, out.Recovery = q.Owner, "Idle"
		return nil
	})
	return out, err
}
