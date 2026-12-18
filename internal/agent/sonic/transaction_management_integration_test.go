//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// managementTransaction is a switch (Redis, a substituted kernel and native
// files) with the transaction engine over the network, management and
// system table groups, and the real management planner of the host engine.
type managementTransaction struct {
	f      *hostDeviceFixture
	host   *host.Engine
	engine *txn.Engine
	clock  *transactionClock
	saves  int
}

func newManagementTransaction(t *testing.T) *managementTransaction {
	t.Helper()
	f, _, _ := hostNetworkFixture(t)
	k := &managementTransaction{f: f, clock: &transactionClock{seconds: 100}}
	f.agent.readSavedPortConfig = func() ([]byte, error) { return os.ReadFile(f.file("/etc/sonic/config_db.json")) }
	save := f.agent.saveConfig
	f.agent.saveConfig = func(ctx context.Context) *agent.Status { k.saves++; return save(ctx) }
	if err := f.agent.ConfigureHostJournal(filepath.Join(f.dir, "journal")); err != nil {
		t.Fatal(err)
	}
	var err error
	if k.host, err = host.NewEngine(filepath.Join(f.dir, "journal"), f.native); err != nil {
		t.Fatal(err)
	}
	network, err := f.agent.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	hostGroups, err := k.host.TransactionGroups()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.dir, "transactions")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	k.engine, err = txn.Open(dir, append([]txn.Group{network}, hostGroups...), txn.Options{Clock: k.clock, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.agent.SetTransactionGuard(k.engine.Guard)
	return k
}

func (k *managementTransaction) plan(number int64, q host.Request) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: number, Digest: strings.Repeat("0", 64)},
		Groups:     []string{NetworkTableGroup, host.ManagementTableGroup},
		Apply: func(ctx context.Context) error {
			_, err := k.host.EnsureWithin(ctx, q)
			return err
		},
		Verify: func(ctx context.Context) error {
			out, err := k.host.Get(ctx, q, "")
			if err == nil && (!out.ConfigurationVerified || !out.RuntimeVerified || !out.GatewayVerified) {
				err = errors.New("not verified")
			}
			return err
		},
	}
}

func (k *managementTransaction) apply(t *testing.T, number int64, q host.Request, connection string) txn.Report {
	t.Helper()
	r, err := k.engine.Apply(host.WithManagementCandidate(t.Context(), *q.Management), k.plan(number, q), connection)
	if err != nil {
		t.Fatalf("%s: %+v %v", connection, r, err)
	}
	return r
}

type managementState struct {
	kernel hostKernel
	db     vlanChangeDB
	files  map[string][]byte
}

func (k *managementTransaction) state(t *testing.T) managementState {
	t.Helper()
	db, _, err := k.f.agent.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, path := range []string{"/etc/sonic/config_db.json", "/etc/network/interfaces", "/etc/sonic/sonic-operator-management.json", "/etc/systemd/system/interfaces-config.service.d/90-sonic-operator-management.conf"} {
		b, err := os.ReadFile(k.f.file(path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		files[path] = b
	}
	return managementState{kernel: k.f.kernel(), db: db, files: files}
}

// An unconfirmed management change (new MAC, address and gateway) is
// restored completely by the transaction engine: kernel, CONFIG_DB rows,
// native files and the claim; foreign management rows are kept and nothing
// is saved. A confirmed one is saved once.
func TestManagementTransactionRollsBackAndPersists(t *testing.T) {
	k := newManagementTransaction(t)
	ctx := t.Context()
	q := hostChangeRequest()
	before := k.state(t)
	if before.kernel.MAC == q.Management.MAC {
		t.Fatal("the fixture already runs the candidate")
	}

	if r := k.apply(t, 1, q, "c1"); r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	if applied := k.state(t); applied.kernel.MAC != q.Management.MAC || !applied.kernel.Addresses[q.Management.Addresses[0].Prefix] {
		t.Fatalf("the candidate does not run: %+v", applied.kernel)
	}
	if k.saves != 0 || !bytes.Equal(before.files["/etc/sonic/config_db.json"], k.state(t).files["/etc/sonic/config_db.json"]) {
		t.Fatalf("an unconfirmed management change was saved (%d saves)", k.saves)
	}

	k.clock.seconds += host.ManagementDeadline.Seconds()
	if done, err := k.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	after := k.state(t)
	if !reflect.DeepEqual(before.kernel, after.kernel) {
		t.Fatalf("kernel not restored:\n%+v\n%+v", before.kernel, after.kernel)
	}
	if !reflect.DeepEqual(before.db, after.db) {
		t.Fatalf("CONFIG_DB not restored:\n%v\n%v", before.db, after.db)
	}
	for path, content := range before.files {
		if !bytes.Equal(content, after.files[path]) {
			t.Fatalf("%s not restored", path)
		}
	}
	if after.db["MGMT_INTERFACE|eth1|192.0.2.2/24"] == nil || after.db["PORT|Ethernet0"]["unmanaged"] != "preserve" {
		t.Fatal("foreign configuration lost")
	}
	if k.saves != 0 {
		t.Fatalf("the rollback saved %d times", k.saves)
	}
	if out, err := k.host.Get(ctx, q, ""); err != nil || out.Owner != "" {
		t.Fatalf("the rolled-back change stays claimed: %+v %v", out, err)
	}
	if err := host.CheckPending(filepath.Join(k.f.dir, "journal")); err != nil {
		t.Fatalf("the engine path left a host write path transaction: %v", err)
	}

	if r := k.apply(t, 2, q, "c1"); r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	if r := k.apply(t, 2, q, "c2"); r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v", r)
	}
	if k.saves != 1 {
		t.Fatalf("want one save after confirmation, got %d", k.saves)
	}
	if out, err := k.host.Get(ctx, q, ""); err != nil || !out.Ready() || out.Owner != q.Owner {
		t.Fatalf("confirmed change not ready: %+v %v", out, err)
	}
	if final := k.state(t); final.db["MGMT_INTERFACE|eth1|192.0.2.2/24"] == nil || final.db["PORT|Ethernet0"]["unmanaged"] != "preserve" {
		t.Fatal("foreign configuration lost")
	}
}

// The independent watchdog opens the same journal with the same groups and
// restores an expired management change when the agent is gone.
func TestManagementTransactionWatchdogRestores(t *testing.T) {
	k := newManagementTransaction(t)
	q := hostChangeRequest()
	before := k.state(t)
	if r := k.apply(t, 1, q, "c1"); r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v", r)
	}
	network, err := k.f.agent.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	hostGroups, err := k.host.TransactionGroups()
	if err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: k.clock.seconds + host.ManagementDeadline.Seconds() + txn.WatchdogGrace.Seconds()}
	watchdog, err := txn.Open(filepath.Join(k.f.dir, "transactions"), append([]txn.Group{network}, hostGroups...), txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watchdog.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after := k.state(t); !reflect.DeepEqual(before.kernel, after.kernel) || !reflect.DeepEqual(before.db, after.db) {
		t.Fatalf("the watchdog did not restore the management change:\n%+v\n%+v", before.kernel, after.kernel)
	}
	if k.saves != 0 {
		t.Fatalf("the watchdog saved %d times", k.saves)
	}
}

// A management snapshot that cannot read the management runtime (here: one
// failed `ip -j address show`) refuses the transaction before anything is
// written. Without the runtime in the snapshot, a rollback could restore
// only CONFIG_DB and the files, and the kernel would keep the candidate MAC,
// address and default route.
func TestManagementTransactionRefusesSnapshotWithoutRuntime(t *testing.T) {
	k := newManagementTransaction(t)
	q := hostChangeRequest()
	before := k.state(t)
	run := k.f.native.Run
	failed := false
	k.f.native.Run = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		if !failed && strings.Join(args, " ") == "ip -j address show dev eth0" {
			failed = true
			return nil, errors.New("injected: ip failed once")
		}
		return run(ctx, args, input)
	}
	r, err := k.engine.Apply(host.WithManagementCandidate(t.Context(), *q.Management), k.plan(1, q), "c1")
	if !failed {
		t.Fatal("the snapshot did not read the management runtime")
	}
	if after := k.state(t); !reflect.DeepEqual(before.kernel, after.kernel) || !reflect.DeepEqual(before.db, after.db) {
		t.Fatalf("the management change was applied without a runtime snapshot (%+v %v):\n%+v\n%+v", r, err, before.kernel, after.kernel)
	}
	if r.Outcome == txn.OutcomeAwaitingConfirmation || r.Outcome == txn.OutcomeApplied {
		t.Fatalf("outcome %+v %v", r, err)
	}
	if k.saves != 0 {
		t.Fatalf("the refused generation saved %d times", k.saves)
	}
}
