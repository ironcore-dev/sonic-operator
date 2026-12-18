// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

type txnTestClock struct{ seconds float64 }

func (c *txnTestClock) Now() (txn.BootTime, error) {
	return txn.BootTime{ID: "boot", Seconds: c.seconds}, nil
}

// systemTransaction is a system fixture with the transaction engine over its
// system table group.
type systemTransaction struct {
	f      *systemFixture
	engine *txn.Engine
	clock  *txnTestClock
	saves  int
}

func newSystemTransaction(t *testing.T) *systemTransaction {
	t.Helper()
	s := &systemTransaction{f: newSystemFixture(t), clock: &txnTestClock{seconds: 100}}
	save := s.f.n.Save
	s.f.n.Save = func(ctx context.Context) error { s.saves++; return save(ctx) }
	s.f.n.Persist = s.f.n.Save
	s.f.n.WithTransactionLocks = func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	groups, err := s.f.engine.TransactionGroups()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.engine, err = txn.Open(dir, groups, txn.Options{Clock: s.clock, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *systemTransaction) plan(number int64, q Request) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: number, Digest: hex.EncodeToString(make([]byte, 32))},
		Groups:     []string{SystemTableGroup},
		Apply: func(ctx context.Context) error {
			_, err := s.f.engine.EnsureWithin(ctx, q)
			return err
		},
		Verify: func(ctx context.Context) error {
			out, err := s.f.engine.Get(ctx, q, "")
			if err == nil && (!out.ConfigurationVerified || !out.RuntimeVerified) {
				err = errors.New("not verified")
			}
			return err
		},
	}
}

func (s *systemTransaction) state() (Database, map[string][]byte) {
	return cloneDB(s.f.db), maps.Clone(s.f.files)
}

// An unconfirmed system change is restored completely (CONFIG_DB rows,
// native files, the running daemon and the claim) and never saved; a
// confirmed one is saved once and ready.
func TestSystemTableGroupRollsBackAndPersists(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	q := s.f.request(SNMP{Location: "rack-7", Community: "operator"})
	db, files := s.state()
	restarts := s.f.restarts

	if r, err := s.engine.Apply(ctx, s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if reflect.DeepEqual(db, s.f.db) || s.f.restarts == restarts {
		t.Fatal("the generation did not change the switch")
	}
	if s.saves != 0 {
		t.Fatalf("an unconfirmed generation was saved %d times", s.saves)
	}
	if out, err := s.f.engine.Get(ctx, q, ""); err != nil || out.Owner != q.Owner {
		t.Fatalf("the generation did not claim the setting: %+v %v", out, err)
	}

	s.clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := s.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	afterDB, afterFiles := s.state()
	if !scopedEqual(db, afterDB, HostTables...) {
		t.Fatalf("CONFIG_DB not restored:\n%v\n%v", db, afterDB)
	}
	if !reflect.DeepEqual(files["/etc/sonic/config_db.json"], afterFiles["/etc/sonic/config_db.json"]) || !reflect.DeepEqual(files[snmpBootstrapPath], afterFiles[snmpBootstrapPath]) {
		t.Fatal("native files not restored")
	}
	if !scopedEqual(s.f.loaded, db, HostTables...) {
		t.Fatalf("the daemon runs the rolled-back configuration: %v", s.f.loaded)
	}
	if s.saves != 0 {
		t.Fatalf("the rollback saved %d times", s.saves)
	}
	if out, err := s.f.engine.Get(ctx, q, ""); err != nil || out.Owner != "" {
		t.Fatalf("the rolled-back setting stays claimed: %+v %v", out, err)
	}

	for _, connection := range []string{"c1", "c2"} {
		r, err := s.engine.Apply(ctx, s.plan(2, q), connection)
		if err != nil || (connection == "c2") != (r.Outcome == txn.OutcomeApplied) {
			t.Fatalf("%s: %+v %v", connection, r, err)
		}
	}
	if s.saves != 1 {
		t.Fatalf("want one save after confirmation, got %d", s.saves)
	}
	if out, err := s.f.engine.Get(ctx, q, ""); err != nil || !out.Ready() || out.Owner != q.Owner {
		t.Fatalf("confirmed setting not ready: %+v %v", out, err)
	}

	// The confirmed setting is in place: a later generation that carries it
	// unchanged changes nothing and needs no restart.
	restarts = s.f.restarts
	for _, connection := range []string{"c3", "c4"} {
		if _, err := s.engine.Apply(ctx, s.plan(3, q), connection); err != nil {
			t.Fatal(err)
		}
	}
	if s.f.restarts != restarts {
		t.Fatal("an unchanged setting restarted the daemon")
	}
}

// A host entry is applied only inside a transaction, and only by its owner.
func TestEnsureWithinRefusals(t *testing.T) {
	s := newSystemTransaction(t)
	q := s.f.request(SNMP{Location: "rack-7"})
	if _, err := s.f.engine.EnsureWithin(t.Context(), q); !errors.Is(err, ErrTransactionRequired) {
		t.Fatalf("outside a transaction: %v", err)
	}
	if _, err := s.f.engine.Ensure(t.Context(), q, "writer"); err != nil {
		t.Fatal(err)
	}
	other := q
	other.Owner = "other-owner"
	saves := s.saves
	r, err := s.engine.Apply(t.Context(), s.plan(1, other), "c1")
	if r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("another owner's setting was applied: %+v %v", r, err)
	}
	if s.saves != saves {
		t.Fatal("the refused generation saved")
	}
	if out, err := s.f.engine.Get(t.Context(), q, ""); err != nil || out.Owner != q.Owner {
		t.Fatalf("the refused generation changed the claim: %+v %v", out, err)
	}
}

// A snapshot is refused while a management change of the host write path is
// pending: the transaction would hide it from its recovery.
func TestHostGroupSnapshotRefusesPendingManagement(t *testing.T) {
	s := newSystemTransaction(t)
	if err := s.f.engine.withRecord(t.Context(), func(r *record) error {
		r.Pending = &transaction{ID: "legacy"}
		return s.f.engine.save(r)
	}); err != nil {
		t.Fatal(err)
	}
	groups, _ := s.f.engine.TransactionGroups()
	for _, g := range groups {
		if _, err := g.Snapshot(t.Context()); err == nil {
			t.Fatalf("%s snapshot beside a pending management change", g.Name())
		}
	}
}

func TestHostGroupDeadlines(t *testing.T) {
	s := newSystemTransaction(t)
	groups, _ := s.f.engine.TransactionGroups()
	want := map[string]txn.Group{}
	for _, g := range groups {
		want[g.Name()] = g
	}
	if want[ManagementTableGroup].Deadline() != ManagementDeadline || want[SystemTableGroup].Deadline() != 0 {
		t.Fatal("unexpected group deadlines")
	}
	if ManagementDeadline <= txn.DefaultDeadline {
		t.Fatal("a management change must get a longer deadline than the default")
	}
}

// A rollback that removes an SNMPv3 user must not restart snmpd with a plain
// restart when the persistent USM state cannot be read: the stopping daemon
// would persist the user again and it would come back. The restore fails
// and is retried until the daemon runs without the user.
func TestSystemRollbackDoesNotRepersistRemovedSNMPUser(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	user := fixtureUSMUser(SNMPAuthPriv)
	q := s.f.request(SNMP{Location: "public", Users: []SNMPUser{user}})
	if r, err := s.engine.Apply(ctx, s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := s.f.usm[user.Name]; !ok {
		t.Fatal("the generation did not load the user")
	}

	run := s.f.n.Run
	failures := 1
	s.f.n.Run = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		if failures > 0 && len(args) == 4 && args[0] == "docker" && args[1] == "cp" && args[3] == "-" {
			failures--
			return nil, ErrNative
		}
		return run(ctx, args, input)
	}
	s.clock.seconds += txn.DefaultDeadline.Seconds()
	for attempt := 0; ; attempt++ {
		done, err := s.engine.Expire(ctx)
		if done && err == nil {
			break
		}
		if attempt > 3 {
			t.Fatalf("the rollback did not finish: %v %v", done, err)
		}
	}
	if failures != 0 {
		t.Fatal("the restore did not read the persistent USM state")
	}
	if _, ok := s.f.usm[user.Name]; ok {
		t.Fatal("the rolled-back user is still loaded")
	}
	if slices.Contains(s.f.persistedUsers(), user.Name) {
		t.Fatal("the rolled-back user is persisted and would come back")
	}
	if len(s.f.db["SNMP_USER"]) != 0 {
		t.Fatalf("SNMP_USER not restored: %v", s.f.db["SNMP_USER"])
	}
}
