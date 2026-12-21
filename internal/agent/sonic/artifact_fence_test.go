// SPDX-License-Identifier: Apache-2.0
package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"golang.org/x/sys/unix"
)

func TestArtifactFenceSerializesAndRejectsPendingNetworkRecovery(t *testing.T) {
	m := &SonicAgent{journalDir: t.TempDir(), breakoutJournalDir: t.TempDir(), networkJournalDir: t.TempDir()}
	f := &ArtifactWriterFence{agent: m}
	called := false
	for _, dir := range []string{m.journalDir, m.breakoutJournalDir, m.networkJournalDir} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.WithMutation(t.Context(), func() error {
		called = true
		for _, dir := range []string{m.journalDir, m.breakoutJournalDir, m.networkJournalDir} {
			lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			_ = lock.Close()
			if err == nil {
				t.Fatal("cooperating writer journal was not locked")
			}
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("artifact fence: %v", err)
	}
	journal, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fields := vlanChangeDB{"VRF|VrfTest": {"NULL": "NULL"}}
	state := &networkJournalState{Version: 1, Records: map[string]*networkRecord{"VRF|VrfTest": {Kind: "VRF", OwnerID: "uid-1", Pending: &networkPending{Request: agent.NetworkRequest{Kind: "VRF", OwnerID: "uid-1", Spec: json.RawMessage(`{"name":"VrfTest"}`)}, Activation: "Prepared", Before: vlanChangeDB{}, After: fields, Owned: fields, PreHash: strings.Repeat("a", 64), PostHash: strings.Repeat("b", 64)}}}}
	if err := storeNetworkJournal(journal, state); err != nil {
		t.Fatal(err)
	}
	journal.close()
	called = false
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); err == nil || called {
		t.Fatal("artifact activation bypassed durable network recovery")
	}
}

func TestArtifactFenceWaitHonorsCancellation(t *testing.T) {
	m := &SonicAgent{}
	m.configMutex.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- (&ArtifactWriterFence{agent: m}).WithMutation(ctx, func() error { t.Error("canceled queued action executed"); return nil })
	}()
	cancel()
	select {
	case err := <-done:
		m.configMutex.Unlock()
		if err == nil {
			t.Fatal("canceled wait accepted")
		}
	case <-time.After(100 * time.Millisecond):
		m.configMutex.Unlock()
		<-done
		t.Fatal("artifact writer lock ignored cancellation")
	}
}

// fenceTxnGroup is a table group that holds nothing, for a transaction
// journal with an entry in flight.
type fenceTxnGroup struct{}

func (fenceTxnGroup) Name() string                             { return NetworkTableGroup }
func (fenceTxnGroup) Deadline() time.Duration                  { return 0 }
func (fenceTxnGroup) Snapshot(context.Context) ([]byte, error) { return []byte("{}"), nil }
func (fenceTxnGroup) Persist(context.Context) error            { return nil }
func (fenceTxnGroup) Restore(context.Context, []byte) error    { return nil }

type fenceClock struct{}

func (fenceClock) Now() (txn.BootTime, error) { return txn.BootTime{ID: "boot", Seconds: 100}, nil }

// An artifact operation must not start while a SwitchConfig transaction is
// in flight: its reservation would refuse the next entry of the generation
// and roll the generation back (#135).
func TestArtifactFenceWaitsForTheTransactionInFlight(t *testing.T) {
	m := &SonicAgent{journalDir: t.TempDir(), breakoutJournalDir: t.TempDir(), networkJournalDir: t.TempDir()}
	txnDir := filepath.Join(t.TempDir(), "txn")
	for _, dir := range []string{m.journalDir, m.breakoutJournalDir, m.networkJournalDir} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &ArtifactWriterFence{agent: m, transactionDir: txnDir}
	engine, err := txn.Open(txnDir, []txn.Group{fenceTxnGroup{}}, txn.Options{Clock: fenceClock{}, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("no transaction in flight: %v", err)
	}
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: strings.Repeat("0", 64)},
		Groups:     []string{NetworkTableGroup},
		Apply:      func(context.Context) error { return nil },
		Verify:     func(context.Context) error { return nil },
	}
	if r, err := engine.Apply(t.Context(), plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	called = false
	err = f.WithMutation(t.Context(), func() error { called = true; return nil })
	if !errors.Is(err, artifactstate.ErrForeignPending) || called {
		t.Fatalf("artifact mutation ran while a transaction was in flight: %v", err)
	}
	if r, err := engine.Apply(t.Context(), plan, "c2"); err != nil || r.Outcome != txn.OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("confirmed transaction still blocks: %v", err)
	}
}

// The fleet fence checks the fleet transaction journal whenever it exists,
// independent of the installed configuration: a missing directory (a switch
// bootstrapped with FleetHostV1) is no transaction, every other state is
// checked, and one that cannot be read is a refusal.
func TestFleetArtifactFenceChecksTheTransactionJournalWhenItExists(t *testing.T) {
	m := &SonicAgent{journalDir: t.TempDir(), breakoutJournalDir: t.TempDir(), networkJournalDir: t.TempDir()}
	for _, dir := range []string{m.journalDir, m.breakoutJournalDir, m.networkJournalDir} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	txnDir := filepath.Join(t.TempDir(), "txn")
	f := &ArtifactWriterFence{agent: m, transactionDir: txnDir, transactionDirOptional: true}
	called := false
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("missing fleet transaction journal: %v", err)
	}
	// Not private: the journal cannot be trusted, so nothing runs.
	if err := os.Mkdir(txnDir, 0o755); err != nil {
		t.Fatal(err)
	}
	called = false
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); err == nil || called {
		t.Fatalf("unreadable fleet transaction journal accepted: %v", err)
	}
	if err := os.Chmod(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	engine, err := txn.Open(txnDir, []txn.Group{fenceTxnGroup{}}, txn.Options{Clock: fenceClock{}, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: strings.Repeat("0", 64)},
		Groups:     []string{NetworkTableGroup},
		Apply:      func(context.Context) error { return nil },
		Verify:     func(context.Context) error { return nil },
	}
	if r, err := engine.Apply(t.Context(), plan, "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	called = false
	if err := f.WithMutation(t.Context(), func() error { called = true; return nil }); !errors.Is(err, artifactstate.ErrForeignPending) || called {
		t.Fatalf("artifact mutation ran while a transaction was in flight: %v", err)
	}
}
