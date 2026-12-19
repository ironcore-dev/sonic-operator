// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// txBackend is a network backend whose state the in-memory group can
// snapshot and restore.
type txBackend struct {
	switchAgent.SwitchAgent
	mu      sync.Mutex
	applied map[string]bool
	// saved is what Persist saved; like the agent, nothing is reported as
	// persisted while a transaction is in flight.
	saved   map[string]bool
	ensured []string
	failOwn string
	// failCode is the status code of failOwn's failure; zero is
	// ALREADY_EXISTS.
	failCode uint32
	// wait runs before an owner's write; a status it returns fails the
	// write without writing.
	wait  map[string]func(context.Context) *agent.Status
	guard func(context.Context) error
	// runtime overrides the runtime state of an owner's resource; it is in
	// effect as soon as it is applied otherwise.
	runtime map[string]func() (bool, *agent.Status)
	daemons func() (map[string]string, error)
}

func (b *txBackend) RunningDaemons(context.Context) (map[string]string, error) {
	if b.daemons == nil {
		return map[string]string{"swss.service": "1", "bgp.service": "1"}, nil
	}
	return b.daemons()
}

func (b *txBackend) GetNetworkResource(ctx context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ok := b.applied[r.OwnerID]
	unsaved := txn.IsWithin(ctx) || (b.guard != nil && b.guard(ctx) != nil)
	running, st := ok, (*agent.Status)(nil)
	if probe := b.runtime[r.OwnerID]; probe != nil && ok {
		running, st = probe()
	}
	return &agent.NetworkResult{Exists: ok, ConfigurationVerified: ok, RuntimeVerified: running, PersistenceVerified: ok && b.saved[r.OwnerID] && !unsaved, Observed: json.RawMessage(`{}`)}, st
}

func (b *txBackend) EnsureNetworkResource(ctx context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	if b.guard != nil {
		if err := b.guard(ctx); err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
	}
	if wait := b.wait[r.OwnerID]; wait != nil {
		if st := wait(ctx); st != nil {
			return nil, st
		}
	}
	b.mu.Lock()
	b.ensured = append(b.ensured, r.OwnerID)
	if r.OwnerID == b.failOwn {
		b.mu.Unlock()
		if b.failCode != 0 {
			return nil, agenterrors.NewErrorStatus(b.failCode, "not ready")
		}
		return &agent.NetworkResult{Message: "conflict"}, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, "conflict")
	}
	b.applied[r.OwnerID] = true
	b.mu.Unlock()
	return b.GetNetworkResource(ctx, r)
}

type txGroup struct{ b *txBackend }

func (g txGroup) Name() string            { return sonic.NetworkTableGroup }
func (g txGroup) Deadline() time.Duration { return 0 }
func (g txGroup) Persist(context.Context) error {
	g.b.mu.Lock()
	defer g.b.mu.Unlock()
	g.b.saved = maps.Clone(g.b.applied)
	return nil
}
func (g txGroup) Snapshot(context.Context) ([]byte, error) {
	g.b.mu.Lock()
	defer g.b.mu.Unlock()
	return json.Marshal(g.b.applied)
}
func (g txGroup) Restore(_ context.Context, data []byte) error {
	var applied map[string]bool
	if err := json.Unmarshal(data, &applied); err != nil {
		return err
	}
	g.b.mu.Lock()
	defer g.b.mu.Unlock()
	g.b.applied = maps.Clone(applied)
	if g.b.applied == nil {
		g.b.applied = map[string]bool{}
	}
	return nil
}

type txClock struct {
	mu  sync.Mutex
	sec float64
}

func (c *txClock) Now() (txn.BootTime, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return txn.BootTime{ID: "boot", Seconds: c.sec}, nil
}

func txServer(t *testing.T) (*proxyServer, *txBackend, *txClock) {
	t.Helper()
	b := &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &txClock{sec: 10}
	e, err := txn.Open(dir, []txn.Group{txGroup{b}}, txn.Options{Clock: clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.guard = e.Guard
	return &proxyServer{SwitchAgent: b, transactions: e}, b, clock
}

func onConnection(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, hostConnectionKey{}, id)
}

func TestSwitchConfigTransactionConfirmsOverANewConnection(t *testing.T) {
	s, b, _ := txServer(t)
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if err != nil || out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(out.GetResults()) != 2 {
		t.Fatalf("apply: %+v %v", out, err)
	}
	for _, r := range out.GetResults() {
		if !r.GetAttempted() || r.GetStatus().GetCode() != 0 || !r.GetNetwork().GetConfigurationVerified() {
			t.Fatalf("entry: %+v", r)
		}
	}
	// A per-kind write outside the transaction is frozen meanwhile.
	if _, st := b.EnsureNetworkResource(t.Context(), &agent.NetworkRequest{Kind: "VRF", OwnerID: "x"}); st == nil {
		t.Fatal("write outside the transaction must be refused while it is in flight")
	}
	// The connection that applied it cannot confirm it.
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(b.ensured) != 2 {
		t.Fatalf("same connection: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != 0 || len(out.GetResults()) != 2 || !out.GetResults()[1].GetNetwork().GetConfigurationVerified() {
		t.Fatalf("confirm: %+v", out)
	}
	if len(b.ensured) != 2 {
		t.Fatalf("confirmation must not apply again: %v", b.ensured)
	}
	st, err := s.transactions.Status(t.Context())
	if err != nil || st.Applied == nil || st.Applied.Number != 3 || st.Entry != nil {
		t.Fatalf("status: %+v %v", st, err)
	}
}

func TestSwitchConfigTransactionRollsBackAFailedGenerationAndLatchesIt(t *testing.T) {
	s, b, _ := txServer(t)
	b.failOwn = "b"
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "not attempted again") {
		t.Fatalf("status: %+v", out.GetStatus())
	}
	if r := out.GetResults()[0]; r.GetStatus().GetCode() != agenterrors.ROLLED_BACK {
		t.Fatalf("applied entry of a rolled back generation: %+v", r)
	}
	if r := out.GetResults()[1]; r.GetStatus().GetCode() != agenterrors.ALREADY_EXISTS {
		t.Fatalf("failing entry keeps its cause: %+v", r)
	}
	if b.applied["a"] {
		t.Fatal("entry a not rolled back")
	}
	b.failOwn = ""
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || len(b.ensured) != 2 {
		t.Fatalf("latched generation retried: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
	request.Generation = 4
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("next generation: %+v", out.GetStatus())
	}
}

func TestSwitchConfigTransactionRollsBackWithoutConfirmation(t *testing.T) {
	s, b, clock := txServer(t)
	request := switchConfigRequest([2]string{"VRF", "a"})
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	other := switchConfigRequest([2]string{"VRF", "z"})
	other.Generation = 9
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), other)
	if out.GetStatus().GetCode() != agenterrors.SERVER_ERROR || out.GetResults()[0].GetAttempted() {
		t.Fatalf("other generation while one is in flight: %+v", out)
	}
	clock.mu.Lock()
	clock.sec += txn.DefaultDeadline.Seconds()
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if b.applied["a"] {
		t.Fatal("not rolled back")
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "deadline") {
		t.Fatalf("late confirmation: %+v", out.GetStatus())
	}
}

func TestConfigureTransactionsFlags(t *testing.T) {
	s := &proxyServer{}
	if err := configureTransactions(t.Context(), &txBackend{}, s, transactionOptions{Enabled: false, Dir: "", Deadline: time.Minute}); err != nil || s.transactions != nil {
		t.Fatalf("disabled: %v", err)
	}
	if err := configureTransactions(t.Context(), &txBackend{}, s, transactionOptions{Enabled: false, Dir: "/var/lib/x", Deadline: time.Minute}); err == nil {
		t.Fatal("journal directory without the flag accepted")
	}
	if err := configureTransactions(t.Context(), &txBackend{}, s, transactionOptions{Enabled: true, Dir: "", Deadline: time.Minute}); err == nil {
		t.Fatal("flag without a journal directory accepted")
	}
	if err := configureTransactions(t.Context(), &txBackend{}, s, transactionOptions{Enabled: true, Dir: "/var/lib/x", Deadline: time.Minute}); err == nil {
		t.Fatal("backend without transaction support accepted")
	}
}

// The answer to a confirmation reports the persisted state: no entry is
// reported persisted before confirmation, every entry after it.
func TestSwitchConfigTransactionReportsPersistenceOnlyAfterConfirmation(t *testing.T) {
	s, _, _ := txServer(t)
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	for _, r := range out.GetResults() {
		if r.GetNetwork().GetPersistenceVerified() {
			t.Fatalf("unconfirmed entry reported persisted: %+v", r)
		}
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != 0 {
		t.Fatal(out.GetStatus())
	}
	for _, r := range out.GetResults() {
		if !r.GetNetwork().GetPersistenceVerified() {
			t.Fatalf("confirmed entry not reported persisted: %+v", r)
		}
	}
}

// After a controller restart during the confirm window, the controller sends
// the generation with every entry that is not in sync, which now includes
// entries that were in sync before. That request confirms the transaction in
// flight, whose entries it contains unchanged, and is then applied itself.
func TestSwitchConfigTransactionConfirmedByARequestWithMoreEntries(t *testing.T) {
	s, b, _ := txServer(t)
	first := switchConfigRequest([2]string{"VRF", "a"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), first)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	more := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	// Over the connection that applied it, it is not a confirmation.
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), more)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(out.GetResults()) != 2 || len(b.ensured) != 1 {
		t.Fatalf("same connection: %+v ensured=%v", out, b.ensured)
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), more)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(out.GetResults()) != 2 {
		t.Fatalf("superset: %+v", out)
	}
	st, err := s.transactions.Status(t.Context())
	if err != nil || st.Applied == nil || st.Entry == nil || st.Failed != nil {
		t.Fatalf("the first transaction must be confirmed and the request applied as a new one: %+v %v", st, err)
	}
	if !b.saved["a"] || b.saved["b"] {
		t.Fatalf("saved: %v", b.saved)
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c3"), more)
	if out.GetStatus().GetCode() != 0 || !out.GetResults()[1].GetNetwork().GetPersistenceVerified() {
		t.Fatalf("confirm: %+v", out)
	}
	if st, _ := s.transactions.Status(t.Context()); st.Entry != nil {
		t.Fatalf("entry left: %+v", st.Entry)
	}
}

// A request of the in-flight generation that drops or changes one of its
// entries does not confirm it; the transaction is rolled back at the
// deadline, which latches the generation for every entry set.
func TestSwitchConfigTransactionDifferentEntriesDoNotConfirm(t *testing.T) {
	s, b, clock := txServer(t)
	first := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), first); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	changed := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	changed.Entries[1].Network.SpecJson = []byte(`{"name":"VrfOther"}`)
	for _, request := range []*pb.ApplySwitchConfigRequest{switchConfigRequest([2]string{"VRF", "a"}), changed} {
		out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
		if out.GetStatus().GetCode() != agenterrors.SERVER_ERROR || out.GetResults()[0].GetAttempted() {
			t.Fatalf("different entries: %+v", out)
		}
	}
	clock.mu.Lock()
	clock.sec += txn.DefaultDeadline.Seconds()
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), first); out.GetStatus().GetCode() != agenterrors.ROLLED_BACK {
		t.Fatalf("rolled back entry set: %+v", out.GetStatus())
	}
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), switchConfigRequest([2]string{"VRF", "a"})); out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || len(b.ensured) != 2 {
		t.Fatalf("other entry set of the rolled back generation: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
}

// txServerAt opens a server on the journal in dir, as a (re)started agent.
func txServerAt(t *testing.T, dir string, b *txBackend, clock *txClock) *proxyServer {
	t.Helper()
	e, err := txn.Open(dir, []txn.Group{txGroup{b}}, txn.Options{Clock: clock, Logf: t.Logf, ConfirmSettle: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.guard = e.Guard
	return &proxyServer{SwitchAgent: b, transactions: e}
}

// A generation rolled back at its deadline while the controller could not
// reach the switch: the controller never saw ROLLED_BACK and has no
// failedGeneration. A replacement object with the same content (and so the
// same generation) but another owner, sent by that controller or by one that
// restarted, is not applied: the agent answers ROLLED_BACK, also after the
// agent restarts, and nothing is written.
func TestSwitchConfigTransactionReplacementAfterAnUnseenRollbackIsNotApplied(t *testing.T) {
	b := &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &txClock{sec: 10}
	s := txServerAt(t, dir, b, clock)
	cut := switchConfigRequest([2]string{"L3Interface", "owner-020"})
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), cut); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	clock.mu.Lock()
	clock.sec += txn.DefaultDeadline.Seconds()
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	replacement := switchConfigRequest([2]string{"L3Interface", "owner-030"})
	replacement.Entries[0].Network.SpecJson = cut.Entries[0].Network.SpecJson
	for i, server := range []*proxyServer{s, txServerAt(t, dir, b, clock)} {
		out, _ := server.ApplySwitchConfig(onConnection(t.Context(), fmt.Sprintf("r%d", i)), replacement)
		if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), "deadline") {
			t.Fatalf("replacement (agent restarted: %t): %+v", i == 1, out.GetStatus())
		}
		if r := out.GetResults()[0]; r.GetStatus().GetCode() != agenterrors.ROLLED_BACK || r.GetNetwork().GetExists() {
			t.Fatalf("replacement entry (agent restarted: %t): %+v", i == 1, r)
		}
		if len(b.ensured) != 1 || b.applied["owner-030"] {
			t.Fatalf("replacement written (agent restarted: %t): ensured=%v", i == 1, b.ensured)
		}
	}
}

// txConfigBackend supports transactions like the SONiC backend.
type txConfigBackend struct{ *txBackend }

func (b txConfigBackend) NetworkTransactionGroup() (txn.Group, error) {
	return txGroup{b.txBackend}, nil
}
func (b txConfigBackend) SetTransactionGuard(g func(context.Context) error) {
	b.guard = g
}

func TestSwitchConfigTransactionRefusedWithoutWatchdog(t *testing.T) {
	if _, err := (txn.SystemClock{}).Now(); err != nil {
		t.Skip("no boot clock:", err)
	}
	b := txConfigBackend{&txBackend{applied: map[string]bool{}}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &proxyServer{SwitchAgent: b}
	if err := configureTransactions(t.Context(), b, s, transactionOptions{Enabled: true, Dir: dir, Deadline: time.Minute, ConfirmSettle: -1}); err != nil {
		t.Fatal(err)
	}
	request := switchConfigRequest([2]string{"VRF", "a"})
	apply := func() *pb.ApplySwitchConfigResponse {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.GetStatus().GetMessage(), "not recovered") || time.Now().After(deadline) {
				return out
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// The watchdog unit is not active: it never wrote a heartbeat.
	out := apply()
	if out.GetStatus().GetCode() != agenterrors.SERVER_ERROR || !strings.Contains(out.GetStatus().GetMessage(), "watchdog") || len(b.ensured) != 0 {
		t.Fatalf("apply without the watchdog: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
	// One pass of the independent watchdog, as cmd/host-recovery runs it.
	wd, err := txn.Open(dir, []txn.Group{txGroup{b.txBackend}}, txn.Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wd.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	out = apply()
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(b.ensured) != 1 {
		t.Fatalf("apply with the watchdog: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
}

func TestConfigureTransactionsAllowWithoutWatchdogNeedsTransactions(t *testing.T) {
	if err := configureTransactions(t.Context(), &txBackend{}, &proxyServer{}, transactionOptions{AllowWithoutWatchdog: true}); err == nil {
		t.Fatal("--allow-transactions-without-watchdog without --switchconfig-transactions accepted")
	}
}

// A delivery that requires the transaction engine is refused by an agent
// without it, and nothing is written. With the engine the response says that
// the generation went through it.
func TestSwitchConfigRequireTransaction(t *testing.T) {
	t.Parallel()
	b := &switchConfigBackend{}
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	request.RequireTransaction = true
	out, err := NewProxyServer(b).ApplySwitchConfig(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetStatus().GetCode() != agenterrors.TRANSACTION_REQUIRED || out.GetTransactional() || len(out.GetResults()) != 2 || out.GetGeneration() != 3 {
		t.Fatalf("response: %+v", out)
	}
	for _, r := range out.GetResults() {
		if r.GetAttempted() || r.GetStatus().GetCode() != agenterrors.TRANSACTION_REQUIRED {
			t.Fatalf("entry: %+v", r)
		}
	}
	if len(b.ensured) != 0 {
		t.Fatalf("nothing may be written: %v", b.ensured)
	}

	request.RequireTransaction = false
	out, _ = NewProxyServer(b).ApplySwitchConfig(t.Context(), request)
	if out.GetStatus().GetCode() != 0 || out.GetTransactional() || len(b.ensured) != 2 {
		t.Fatalf("without the requirement the generation is dispatched without the engine: %+v ensured=%v", out, b.ensured)
	}

	s, tb, _ := txServer(t)
	request.RequireTransaction = true
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || !out.GetTransactional() || len(tb.ensured) != 2 {
		t.Fatalf("apply through the engine: %+v ensured=%v", out, tb.ensured)
	}
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request)
	if out.GetStatus().GetCode() != 0 || !out.GetTransactional() {
		t.Fatalf("confirm: %+v", out)
	}
}

// pendingTxBackend has pending network journal records; recovering one
// completes it.
type pendingTxBackend struct {
	*txBackend
	pending   []agent.NetworkRequest
	recovered []string
}

func (b *pendingTxBackend) PendingNetworkRequests(context.Context) ([]agent.NetworkRequest, error) {
	return append([]agent.NetworkRequest(nil), b.pending...), nil
}

func (b *pendingTxBackend) RecoverNetworkResource(_ context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	b.recovered = append(b.recovered, r.Kind+"/"+r.OwnerID)
	kept := b.pending[:0]
	for _, p := range b.pending {
		if p.OwnerID != r.OwnerID {
			kept = append(kept, p)
		}
	}
	b.pending = kept
	return &agent.NetworkResult{Message: "recovered"}, nil
}

// With a generation that requires the transaction engine, the switch
// completes a pending network journal record before the transaction only
// when the delivery authorises it: the record's kind is delivered through
// SwitchConfig and the delivery carries an entry for the same object and
// target, which the manager stages only with every write gate of the object
// open. Without the requirement nothing is completed here.
func TestSwitchConfigRequireTransactionCompletesAuthorisedPendingNetwork(t *testing.T) {
	t.Parallel()
	writes, err := ceiling.Parse("base,network")
	if err != nil {
		t.Fatal(err)
	}
	pending := []agent.NetworkRequest{{Kind: "VRF", OwnerID: "a", Spec: json.RawMessage(`{"name":"Vrfa"}`)}}

	s, tb, _ := txServer(t)
	b := &pendingTxBackend{txBackend: tb, pending: slices.Clone(pending)}
	s.SwitchAgent, s.writes = b, writes
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if len(b.recovered) != 0 {
		t.Fatalf("without the requirement nothing is completed here: %v", b.recovered)
	}
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("apply: %+v", out.GetStatus())
	}

	s, tb, _ = txServer(t)
	b = &pendingTxBackend{txBackend: tb, pending: slices.Clone(pending)}
	s.SwitchAgent, s.writes = b, writes
	request.RequireTransaction = true
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if len(b.recovered) != 1 || b.recovered[0] != "VRF/a" || len(b.pending) != 0 {
		t.Fatalf("the record of a carried object is completed: recovered %v, pending %v", b.recovered, b.pending)
	}
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || !out.GetTransactional() {
		t.Fatalf("apply: %+v", out)
	}
}

// A pending record that the delivery does not authorise is left to its own
// recovery driver, and the transaction does not start: the delivery fails
// closed with NETWORK_OPERATION_PENDING, naming the record and why it stays,
// and nothing is attempted.
func TestSwitchConfigRequireTransactionLeavesUnauthorisedPendingNetwork(t *testing.T) {
	t.Parallel()
	writes, err := ceiling.Parse("base,network,redundancy")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		record  agent.NetworkRequest
		entries [][2]string
		why     string
	}{{
		// A per-kind kind: its controller's recovery finalizer, under the
		// manager's gates (--allow-frr-migration), is the only driver.
		name:    "per-kind kind",
		record:  agent.NetworkRequest{Kind: "FRRMigration", OwnerID: "m", Spec: json.RawMessage(`{"mode":"unified"}`)},
		entries: [][2]string{{"VRF", "a"}},
		why:     "FRRMigration/m: its kind is not delivered through SwitchConfig",
	}, {
		// A delivered kind whose object the manager did not stage: a closed
		// manager gate or ManagementPolicy Observe keeps it out of the
		// delivery.
		name:    "object not delivered",
		record:  agent.NetworkRequest{Kind: "VRF", OwnerID: "gated", Spec: json.RawMessage(`{"name":"Vrfgated"}`)},
		entries: [][2]string{{"VRF", "a"}},
		why:     "VRF/gated: this delivery does not carry its object",
	}, {
		// The same object, but the delivery selects another target.
		name:    "other target",
		record:  agent.NetworkRequest{Kind: "VRF", OwnerID: "a", Spec: json.RawMessage(`{"name":"VrfOld"}`)},
		entries: [][2]string{{"VRF", "a"}},
		why:     "VRF/a: this delivery does not carry its object for the same target",
	}, {
		name:    "outside the local write ceiling",
		record:  agent.NetworkRequest{Kind: "ACLPolicy", OwnerID: "acl", Spec: json.RawMessage(`{"name":"acl"}`)},
		entries: [][2]string{{"ACLPolicy", "acl"}},
		why:     "ACLPolicy/acl: its kind is outside the local write ceiling",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, tb, _ := txServer(t)
			b := &pendingTxBackend{txBackend: tb, pending: []agent.NetworkRequest{tc.record}}
			s.SwitchAgent, s.writes = b, writes
			request := switchConfigRequest(tc.entries...)
			request.RequireTransaction = true
			out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
			if len(b.recovered) != 0 || len(b.pending) != 1 {
				t.Fatalf("the record must stay pending: recovered %v, pending %v", b.recovered, b.pending)
			}
			if len(tb.ensured) != 0 {
				t.Fatalf("nothing may be attempted: %v", tb.ensured)
			}
			if out.GetStatus().GetCode() != agenterrors.NETWORK_OPERATION_PENDING || !out.GetTransactional() || !strings.Contains(out.GetStatus().GetMessage(), tc.why) {
				t.Fatalf("status: %+v", out)
			}
			for _, r := range out.GetResults() {
				if r.GetAttempted() || r.GetStatus().GetCode() != agenterrors.NETWORK_OPERATION_PENDING {
					t.Fatalf("entry: %+v", r)
				}
			}
		})
	}
}

// A generation latched after a rollback the manager did not see is answered
// ROLLED_BACK before pending records are looked at: a pending record that
// the delivery would otherwise authorise is not completed for it, and the
// manager learns the rollback instead of NETWORK_OPERATION_PENDING.
func TestSwitchConfigRequireTransactionLatchedGenerationCompletesNothing(t *testing.T) {
	t.Parallel()
	writes, err := ceiling.Parse("base,network")
	if err != nil {
		t.Fatal(err)
	}
	s, tb, clock := txServer(t)
	b := &pendingTxBackend{txBackend: tb}
	s.SwitchAgent, s.writes = b, writes
	cut := switchConfigRequest([2]string{"VRF", "a"})
	cut.RequireTransaction = true
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), cut); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	clock.mu.Lock()
	clock.sec += txn.DefaultDeadline.Seconds()
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	b.pending = []agent.NetworkRequest{{Kind: "VRF", OwnerID: "b", Spec: json.RawMessage(`{"name":"Vrfb"}`)}}
	replacement := switchConfigRequest([2]string{"VRF", "b"})
	replacement.RequireTransaction = true
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), replacement)
	if out.GetStatus().GetCode() != agenterrors.ROLLED_BACK || !out.GetTransactional() {
		t.Fatalf("latched generation: %+v", out.GetStatus())
	}
	if len(b.recovered) != 0 || len(b.pending) != 1 || len(tb.ensured) != 1 {
		t.Fatalf("a latched generation wrote: recovered %v, pending %v, ensured %v", b.recovered, b.pending, tb.ensured)
	}
	// The next generation completes the record it carries as before.
	replacement.Generation++
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), replacement); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(b.recovered) != 1 {
		t.Fatalf("next generation: %+v recovered %v", out.GetStatus(), b.recovered)
	}
}

// An entry that the switch was not ready for (a lock wait, an artifact
// operation, an EVPN underlay that is down; #135, #145) rolls the
// generation back without latching it: the same generation applies once
// the switch is ready, and is confirmed as usual.
func TestSwitchConfigTransactionNotReadyEntryDoesNotLatch(t *testing.T) {
	s, b, _ := txServer(t)
	b.failOwn, b.failCode = "b", agenterrors.NOT_READY
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if code := out.GetStatus().GetCode(); code == 0 || code == agenterrors.ROLLED_BACK || code == agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("not-ready generation: %+v", out.GetStatus())
	}
	if !strings.Contains(out.GetStatus().GetMessage(), "rolled back") || !strings.Contains(out.GetStatus().GetMessage(), "attempt 1 of") {
		t.Fatalf("the rollback is not reported: %+v", out.GetStatus())
	}
	if b.applied["a"] || b.saved["a"] {
		t.Fatal("entry a not rolled back, or saved")
	}
	if st, err := s.transactions.Status(t.Context()); err != nil || st.Failed != nil || st.Entry != nil {
		t.Fatalf("latched: %+v %v", st, err)
	}
	b.failOwn = ""
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c1"), request)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("ready again: %+v", out.GetStatus())
	}
	if out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), request); out.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm: %+v", out.GetStatus())
	}
	// Any other failed entry still latches.
	b.failOwn, b.failCode = "c", 0
	request = switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "c"})
	request.Generation = 9
	if out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c3"), request); out.GetStatus().GetCode() != agenterrors.ROLLED_BACK {
		t.Fatalf("a failed entry did not latch: %+v", out.GetStatus())
	}
}

// A generation whose own entries take most of the apply time, so that a
// later entry runs out the time, does not fit into the transaction: once
// that happened twice in a row it is latched like any other failure. Time
// spent waiting for other writers' locks is the switch being busy, whichever
// entry waited and whether it succeeded: such a generation is NOT_READY and
// is not latched (#180).
func TestSwitchConfigTransactionTooSlowGenerationLatches(t *testing.T) {
	const deadline = 800 * time.Millisecond // apply time: 600 ms
	// lockWait waits for a lock another writer holds, for d or until ctx
	// ends, as the backends do (txn.Backoff).
	lockWait := func(ctx context.Context, d time.Duration) {
		for end := time.Now().Add(d); time.Now().Before(end); {
			if txn.Backoff(ctx, 5*time.Millisecond) != nil {
				return
			}
		}
	}
	notReady := func(ctx context.Context) *agent.Status {
		return agenterrors.NewErrorStatus(agenterrors.NOT_READY, "not written, the switch is busy: "+ctx.Err().Error())
	}
	// a writes successfully after its own work and a lock wait; b runs
	// out the apply time, with its own work or waiting for a lock.
	run := func(t *testing.T, aWork, aLock time.Duration, bLock bool) []*pb.ApplySwitchConfigResponse {
		t.Helper()
		b := &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
		dir := filepath.Join(t.TempDir(), "txn")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		e, err := txn.Open(dir, []txn.Group{txGroup{b}}, txn.Options{Clock: &txClock{sec: 10}, Logf: t.Logf, ConfirmSettle: -1, Deadline: deadline})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		b.guard = e.Guard
		s := &proxyServer{SwitchAgent: b, transactions: e}
		b.wait = map[string]func(context.Context) *agent.Status{
			"a": func(ctx context.Context) *agent.Status { //nolint:unparam // the hook type returns a status; a writes successfully
				time.Sleep(aWork)
				lockWait(ctx, aLock)
				return nil
			},
			"b": func(ctx context.Context) *agent.Status {
				if bLock {
					lockWait(ctx, time.Hour)
				} else {
					<-ctx.Done()
				}
				return notReady(ctx)
			},
		}
		var outs []*pb.ApplySwitchConfigResponse
		for _, conn := range []string{"c1", "c2"} {
			out, _ := s.ApplySwitchConfig(onConnection(t.Context(), conn), switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"}))
			if b.applied["a"] || b.saved["a"] {
				t.Fatal("entry a not rolled back, or saved")
			}
			outs = append(outs, out)
		}
		return outs
	}
	retried := func(t *testing.T, out *pb.ApplySwitchConfigResponse, attempt int) {
		t.Helper()
		if out.GetStatus().GetCode() == agenterrors.ROLLED_BACK || !strings.Contains(out.GetStatus().GetMessage(), fmt.Sprintf("attempt %d of", attempt)) {
			t.Fatalf("apply %d latched the generation: %+v", attempt, out.GetStatus())
		}
	}
	t.Run("slow", func(t *testing.T) {
		outs := run(t, 400*time.Millisecond, 0, false)
		retried(t, outs[0], 1)
		if outs[1].GetStatus().GetCode() != agenterrors.ROLLED_BACK || !strings.Contains(outs[1].GetStatus().GetMessage(), "does not fit") {
			t.Fatalf("a generation too slow twice in a row was not latched: %+v", outs[1].GetStatus())
		}
	})
	t.Run("busy", func(t *testing.T) {
		outs := run(t, 0, 0, true)
		retried(t, outs[0], 1)
		retried(t, outs[1], 2)
	})
	// a succeeds, but waited most of the apply time for a lock; b then
	// runs out the rest by its own work.
	t.Run("contended", func(t *testing.T) {
		outs := run(t, 0, 400*time.Millisecond, false)
		retried(t, outs[0], 1)
		retried(t, outs[1], 2)
	})
}

// The manager sends entries of a generation awaiting confirmation again,
// without repeating its own checks for them (for MLAG, the peer's), in a
// confirm-only request (#179). When the switch rolled that transaction back
// meanwhile without latching it, here because the agent restarted, such a
// request must not start a new transaction: it is answered NOT_IN_FLIGHT
// and nothing is written. While the transaction is in flight it confirms
// it, also when it carries more entries, which are then not applied.
func TestSwitchConfigConfirmOnlyNeverStartsATransaction(t *testing.T) {
	b := &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &txClock{sec: 10}
	s := txServerAt(t, dir, b, clock)
	mlag := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"MLAG", "peer"})
	out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), mlag)
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || !out.GetConfirmOnlySupported() {
		t.Fatalf("apply: %+v", out)
	}
	// The agent restarts: recovery rolls the transaction back, unlatched.
	s = txServerAt(t, dir, b, clock)
	if b.applied["a"] || b.applied["peer"] {
		t.Fatalf("not rolled back: %v", b.applied)
	}
	ensured := len(b.ensured)
	resend := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"MLAG", "peer"})
	resend.ConfirmOnly = true
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), resend)
	if out.GetStatus().GetCode() != agenterrors.NOT_IN_FLIGHT || !out.GetConfirmOnlySupported() {
		t.Fatalf("confirm-only after a rollback: %+v", out.GetStatus())
	}
	for _, r := range out.GetResults() {
		if r.GetAttempted() || r.GetStatus().GetCode() != agenterrors.NOT_IN_FLIGHT {
			t.Fatalf("entry of a confirm-only request after a rollback: %+v", r)
		}
	}
	if len(b.ensured) != ensured || b.applied["a"] || b.applied["peer"] {
		t.Fatalf("confirm-only request wrote: ensured=%v applied=%v", b.ensured[ensured:], b.applied)
	}
	if st, err := s.transactions.Status(t.Context()); err != nil || st.Entry != nil || st.Applied != nil || st.Failed != nil {
		t.Fatalf("confirm-only request changed the transaction state: %+v %v", st, err)
	}

	// While in flight, the same entries confirm the transaction.
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c3"), mlag); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	ensured = len(b.ensured)
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c4"), resend)
	if out.GetStatus().GetCode() != 0 || len(b.ensured) != ensured || !b.saved["peer"] {
		t.Fatalf("confirm-only confirmation: %+v ensured=%v saved=%v", out.GetStatus(), b.ensured[ensured:], b.saved)
	}

	// A confirm-only request with more entries confirms the transaction
	// in flight, and applies nothing beyond it.
	next := switchConfigRequest([2]string{"VRF", "a"})
	next.Generation = 4
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c5"), next); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatal(out.GetStatus())
	}
	more := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"})
	more.Generation, more.ConfirmOnly = 4, true
	ensured = len(b.ensured)
	out, _ = s.ApplySwitchConfig(onConnection(t.Context(), "c6"), more)
	if out.GetStatus().GetCode() != agenterrors.NOT_IN_FLIGHT || len(b.ensured) != ensured || b.applied["b"] {
		t.Fatalf("confirm-only superset: %+v ensured=%v applied=%v", out.GetStatus(), b.ensured[ensured:], b.applied)
	}
	if r := out.GetResults()[0]; !r.GetAttempted() || r.GetStatus().GetCode() != 0 {
		t.Fatalf("confirmed entry: %+v", r)
	}
	if r := out.GetResults()[1]; r.GetAttempted() || r.GetStatus().GetCode() != agenterrors.NOT_IN_FLIGHT {
		t.Fatalf("entry beyond the transaction: %+v", r)
	}
	if st, err := s.transactions.Status(t.Context()); err != nil || st.Entry != nil || st.Applied == nil || st.Applied.Number != 4 {
		t.Fatalf("status: %+v %v", st, err)
	}
}

// Without the transaction engine nothing is ever in flight: a confirm-only
// request is answered NOT_IN_FLIGHT and writes nothing.
func TestSwitchConfigConfirmOnlyWithoutTransactions(t *testing.T) {
	b := &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
	s := &proxyServer{SwitchAgent: b}
	request := switchConfigRequest([2]string{"VRF", "a"})
	request.ConfirmOnly = true
	out, err := s.ApplySwitchConfig(t.Context(), request)
	if err != nil || out.GetStatus().GetCode() != agenterrors.NOT_IN_FLIGHT || out.GetConfirmOnlySupported() || len(b.ensured) != 0 {
		t.Fatalf("%+v %v ensured=%v", out, err, b.ensured)
	}
}
