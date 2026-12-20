//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// hostTransactionFixture is a switch with a host engine and a transaction
// engine, and a plan for one VRF.
func hostTransactionFixture(t *testing.T) (*hostDeviceFixture, *host.Engine, *txn.Engine, func(n int64) txn.Plan, func() bool) {
	t.Helper()
	f, db, req := hostNetworkFixture(t)
	f.agent.readSavedPortConfig = func() ([]byte, error) { return os.ReadFile(f.file("/etc/sonic/config_db.json")) }
	if err := f.agent.ConfigureHostJournal(filepath.Join(f.dir, "journal")); err != nil {
		t.Fatal(err)
	}
	hostEngine, err := host.NewEngine(filepath.Join(f.dir, "journal"), f.native)
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.agent.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.dir, "transactions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: &transactionClock{seconds: 100}, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.agent.SetTransactionGuard(engine.Guard)
	plan := func(n int64) txn.Plan {
		return txn.Plan{
			Generation: txn.Generation{UID: "sc", Number: n, Digest: strings.Repeat("0", 64)},
			Groups:     []string{NetworkTableGroup},
			Apply: func(ctx context.Context) error {
				if _, st := f.agent.EnsureNetworkResource(ctx, req); st != nil {
					return errors.New(st.Message)
				}
				return nil
			},
			Verify: func(context.Context) error { return nil },
		}
	}
	saved := func() bool {
		data, err := os.ReadFile(f.file("/etc/sonic/config_db.json"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(data), "VrfRecovery")
	}
	if db.Exists(t.Context(), "VRF|VrfRecovery").Val() != 0 || saved() {
		t.Fatal("fixture already has the VRF")
	}
	return f, hostEngine, engine, plan, saved
}

func hostChangeRequest() host.Request {
	m := hostCandidate()
	return host.Request{Kind: "Management", Owner: "host-owner", Target: "switch", Revision: "2", Management: &m, RollbackSeconds: 60}
}

// A host write saves the whole running configuration. While a generation is
// in flight it is refused before it records or changes anything, because it
// would save the unconfirmed generation.
func TestHostWriteIsFrozenWhileATransactionIsInFlight(t *testing.T) {
	f, hostEngine, engine, plan, saved := hostTransactionFixture(t)
	if r, err := engine.Apply(t.Context(), plan(1), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	before := f.kernel()
	if _, err := hostEngine.Ensure(t.Context(), hostChangeRequest(), "host-1"); !errors.Is(err, host.ErrConflict) {
		t.Fatalf("host write during a transaction: %v", err)
	}
	if saved() {
		t.Fatal("the host write saved an unconfirmed generation")
	}
	if err := host.CheckPending(filepath.Join(f.dir, "journal")); err != nil {
		t.Fatalf("the refused host write left a pending record: %v", err)
	}
	if a, b := before, f.kernel(); len(a.Routes) != len(b.Routes) || a.MAC != b.MAC {
		t.Fatal("the refused host write changed the kernel")
	}
	if r, err := engine.Apply(t.Context(), plan(1), "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := hostEngine.Ensure(t.Context(), hostChangeRequest(), "host-1"); err != nil {
		t.Fatalf("host write after the transaction: %v", err)
	}
}

// Reading back a host setting that is already in place still works while a
// generation is in flight, so its object does not turn unready for every
// generation.
func TestHostReadbackWorksWhileATransactionIsInFlight(t *testing.T) {
	_, hostEngine, engine, plan, _ := hostTransactionFixture(t)
	if out, err := hostEngine.Ensure(t.Context(), hostRepairRequest(), "host-1"); err != nil || !out.Ready() {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := engine.Apply(t.Context(), plan(1), "c1"); err != nil {
		t.Fatal(err)
	}
	if out, err := hostEngine.Ensure(t.Context(), hostRepairRequest(), "host-1"); err != nil || !out.Ready() {
		t.Fatalf("readback during a transaction: %+v %v", out, err)
	}
}

// A generation that meets an unconfirmed management change waits for it. It
// is not attempted, so it is not latched as failed either.
func TestTransactionWaitsForPendingManagementChange(t *testing.T) {
	f, hostEngine, engine, plan, _ := hostTransactionFixture(t)
	if _, err := hostEngine.Ensure(t.Context(), hostChangeRequest(), "host-1"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(host.CheckPending(filepath.Join(f.dir, "journal")), host.ErrConflict) {
		t.Fatal("the management change is not pending")
	}
	if r, err := engine.Apply(t.Context(), plan(1), "c1"); err == nil || r.Outcome != "" {
		t.Fatalf("applied beside a pending management change: %+v %v", r, err)
	}
	st, err := engine.Status(t.Context())
	if err != nil || st.Failed != nil || st.Entry != nil {
		t.Fatalf("%+v %v", st, err)
	}
}
