//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

type transactionClock struct{ seconds float64 }

// withSavedFile makes the agent's saved configuration file change with every
// save, so tests can tell whether config_db.json was rewritten.
func withSavedFile(m *SonicAgent, saves *int) {
	m.readSavedPortConfig = func() ([]byte, error) {
		// Indented like config_db.json, so a snapshot that does not keep
		// the file byte for byte is caught.
		return fmt.Appendf(nil, "{\n    \"SAVES\": {\n        \"count\": {\n            \"n\": \"%d\"\n        }\n    }\n}\n", *saves), nil
	}
}

func (c *transactionClock) Now() (txn.BootTime, error) {
	return txn.BootTime{ID: "boot", Seconds: c.seconds}, nil
}

// The network table group restores exactly the fields its journal records
// cover, and the journal; foreign fields written meanwhile are kept.
func TestNetworkTransactionGroupRestore(t *testing.T) {
	m, db, req, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	if err := db.HSet(ctx, "FOREIGN|x", "a", "1").Err(); err != nil {
		t.Fatal(err)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := group.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("not applied")
	}
	if err := db.HSet(ctx, "FOREIGN|x", "a", "2").Err(); err != nil {
		t.Fatal(err)
	}
	savesBefore := *saves
	for range 2 { // idempotent
		if err := group.Restore(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("transaction write not restored")
	}
	if db.HGet(ctx, "FOREIGN|x", "a").Val() != "2" {
		t.Fatal("foreign field outside the transaction was touched")
	}
	if *saves == savesBefore {
		t.Fatal("the write outside a transaction saved; the restore must save the restored configuration")
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadNetworkJournal(j)
	j.close()
	if err != nil || len(state.Records) != 0 {
		t.Fatalf("network journal not restored: %+v %v", state, err)
	}
	// The resource can be applied again from the restored state.
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
}

// End to end through the engine: an unconfirmed generation is rolled back at
// the deadline, and writes outside the transaction are frozen until then.
func TestNetworkTransactionEngineRollback(t *testing.T) {
	m, db, req, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	sum := sha256.Sum256(req.Spec)
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(sum[:])},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
				return errors.New(st.Message)
			}
			return nil
		},
		Verify: func(ctx context.Context) error {
			out, st := m.GetNetworkResource(ctx, req)
			if st != nil || !out.ConfigurationVerified {
				return errors.New("not verified")
			}
			return nil
		},
	}
	r, err := engine.Apply(ctx, plan, "c1")
	if err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("not applied")
	}
	if *saves != 0 {
		t.Fatalf("an unconfirmed generation was saved (%d saves)", *saves)
	}
	if _, st := m.EnsureNetworkResource(ctx, req); st == nil {
		t.Fatal("a write outside the in-flight transaction must be refused")
	}
	clock.seconds += txn.DefaultDeadline.Seconds()
	if done, err := engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("not rolled back")
	}
	if *saves != 0 {
		t.Fatalf("the rollback saved although the saved configuration never changed (%d saves)", *saves)
	}
	if err := engine.Guard(ctx); err != nil {
		t.Fatal(err)
	}
	// The latched generation is not applied again; the next one is, and a
	// confirmation over a different connection persists it.
	if r, err := engine.Apply(ctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeRolledBack {
		t.Fatalf("%+v %v", r, err)
	}
	plan.Generation.Number = 2
	if r, err := engine.Apply(ctx, plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if *saves != 0 {
		t.Fatalf("saved before confirmation (%d saves)", *saves)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	clock.seconds += txn.DefaultConfirmSettle.Seconds()
	if r, err := engine.Apply(cctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("confirmed generation missing")
	}
	if *saves != 1 {
		t.Fatalf("want exactly one save, at persist after confirmation; got %d", *saves)
	}
}

// A generation of many entries saves once, at persist, not once per entry,
// so its apply does not spend the apply budget on config saves.
func TestNetworkTransactionManyEntriesSaveOnce(t *testing.T) {
	m, db, _, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	m.planNetwork = func(_ vlanChangeDB, r *agent.NetworkRequest) (*networkPlan, error) {
		var spec struct{ Name string }
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			return nil, err
		}
		key := "VRF|" + spec.Name
		return &networkPlan{Identity: key, Desired: vlanChangeDB{key: {"NULL": "NULL"}}}, nil
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	const entries = 40
	var reqs []*agent.NetworkRequest
	for i := range entries {
		reqs = append(reqs, &agent.NetworkRequest{Kind: "VRF", OwnerID: fmt.Sprintf("uid-%d", i), Spec: fmt.Appendf(nil, `{"name":"Vrf%d"}`, i)})
	}
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(make([]byte, 32))},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			for _, r := range reqs {
				if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
					return errors.New(st.Message)
				}
			}
			return nil
		},
		Verify: func(context.Context) error { return nil },
	}
	if r, err := engine.Apply(ctx, plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if *saves != 0 {
		t.Fatalf("apply saved %d times", *saves)
	}
	if r, err := engine.Apply(ctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if *saves != 1 {
		t.Fatalf("want one save, got %d", *saves)
	}
	if n := len(db.Keys(ctx, "VRF|*").Val()); n != entries {
		t.Fatalf("%d VRFs, want %d", n, entries)
	}
}

// The independent watchdog (cmd/host-recovery) restores an unconfirmed
// generation at the deadline with its own SonicAgent on the same journals,
// while the agent that applied it is gone.
func TestNetworkTransactionWatchdogRollbackWithoutAgent(t *testing.T) {
	m, db, req, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	sum := sha256.Sum256(req.Spec)
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(sum[:])},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
				return errors.New(st.Message)
			}
			return nil
		},
		Verify: func(context.Context) error { return nil },
	}
	if r, err := engine.Apply(ctx, plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	// The agent is gone. The watchdog has its own backend on the same
	// Redis and journal directories.
	wsaves := 0
	w := &SonicAgent{networkJournalDir: m.networkJournalDir, clientPool: m.clientPool, saveConfig: func(context.Context) *agent.Status { wsaves++; return nil }}
	withSavedFile(w, saves)
	wgroup, err := w.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	watchdog, err := txn.Open(dir, []txn.Group{wgroup}, txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := watchdog.Watch(ctx); done || err != nil {
		t.Fatalf("watch before the deadline: %v %v", done, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 1 {
		t.Fatal("rolled back before the deadline")
	}
	clock.seconds += (txn.DefaultDeadline + txn.WatchdogGrace).Seconds()
	if done, err := watchdog.Watch(ctx); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("not rolled back by the watchdog")
	}
	if *saves != 0 || wsaves != 0 {
		t.Fatalf("the rollback saved although the saved configuration never changed (%d/%d saves)", *saves, wsaves)
	}
	st, err := watchdog.Status(ctx)
	if err != nil || st.Entry != nil || st.Failed == nil || st.Failed.Generation.Number != 1 {
		t.Fatalf("not latched: %+v %v", st, err)
	}
}

// While a transaction is in flight nothing is saved, so no network resource
// is reported as persisted: neither the entry it wrote nor one that was
// saved before. Persist after confirmation makes both persisted again.
func TestNetworkTransactionReportsPersistenceOnlyAfterPersist(t *testing.T) {
	m, _, _, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	m.planNetwork = func(_ vlanChangeDB, r *agent.NetworkRequest) (*networkPlan, error) {
		var spec struct{ Name string }
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			return nil, err
		}
		key := "VRF|" + spec.Name
		return &networkPlan{Identity: key, Desired: vlanChangeDB{key: {"NULL": "NULL"}}}, nil
	}
	saved := &agent.NetworkRequest{Kind: "VRF", OwnerID: "uid-a", Spec: json.RawMessage(`{"name":"VrfA"}`)}
	unconfirmed := &agent.NetworkRequest{Kind: "VRF", OwnerID: "uid-b", Spec: json.RawMessage(`{"name":"VrfB"}`)}
	if out, st := m.EnsureNetworkResource(ctx, saved); st != nil || !out.PersistenceVerified {
		t.Fatalf("write outside a transaction: %+v %+v", out, st)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	persisted := func(ctx context.Context, r *agent.NetworkRequest) bool {
		t.Helper()
		out, st := m.GetNetworkResource(ctx, r)
		if st != nil || !out.ConfigurationVerified {
			t.Fatalf("read %s: %+v %+v", r.OwnerID, out, st)
		}
		return out.PersistenceVerified
	}
	var inside []bool
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(make([]byte, 32))},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			out, st := m.EnsureNetworkResource(ctx, unconfirmed)
			if st != nil {
				return errors.New(st.Message)
			}
			inside = append(inside, out.PersistenceVerified)
			return nil
		},
		Verify: func(ctx context.Context) error {
			inside = append(inside, persisted(ctx, unconfirmed), persisted(ctx, saved))
			return nil
		},
	}
	if r, err := engine.Apply(ctx, plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	for i, p := range inside {
		if p {
			t.Fatalf("observation %d inside the transaction reported persisted", i)
		}
	}
	if persisted(ctx, unconfirmed) || persisted(ctx, saved) {
		t.Fatal("a resource reported persisted while an unsaved transaction is in flight")
	}
	clock.seconds += txn.DefaultConfirmSettle.Seconds()
	if r, err := engine.Apply(ctx, plan, "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if *saves != 2 {
		t.Fatalf("want the save of the first write and the one at persist, got %d", *saves)
	}
	if !persisted(ctx, unconfirmed) || !persisted(ctx, saved) {
		t.Fatal("not reported persisted after persist")
	}
}
