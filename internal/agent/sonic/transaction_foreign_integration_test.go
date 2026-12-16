//go:build integration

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

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
)

// mtuSwitch is a switch whose network resources each want mtu 9100 on one
// port channel or port.
type mtuSwitch struct {
	t      *testing.T
	m      *SonicAgent
	db     *redis.Client
	engine *txn.Engine
	clock  *transactionClock
}

func newMTUSwitch(t *testing.T) *mtuSwitch {
	t.Helper()
	m, db, _, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	m.planNetwork = func(_ vlanChangeDB, r *agent.NetworkRequest) (*networkPlan, error) {
		identity, err := networkIdentity(r)
		if err != nil {
			return nil, err
		}
		var spec struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			return nil, err
		}
		return &networkPlan{Identity: identity, Desired: vlanChangeDB{"PORTCHANNEL|" + spec.Name: {"mtu": "9100"}}}, nil
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "transactions")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &transactionClock{seconds: 100}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: clock, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	return &mtuSwitch{t: t, m: m, db: db, engine: engine, clock: clock}
}

func (s *mtuSwitch) ensure(ctx context.Context, name string) error {
	r := &agent.NetworkRequest{Kind: "PortChannel", OwnerID: "uid-" + name, Spec: json.RawMessage(`{"name":"` + name + `"}`)}
	if _, st := s.m.EnsureNetworkResource(ctx, r); st != nil {
		return errors.New(st.Message)
	}
	return nil
}

func (s *mtuSwitch) plan(apply func(context.Context) error) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: strings.Repeat("0", 64)},
		Groups:     []string{NetworkTableGroup},
		Apply:      apply,
		Verify:     func(context.Context) error { return nil },
	}
}

func (s *mtuSwitch) mtu(name string) string {
	return s.db.HGet(s.t.Context(), "PORTCHANNEL|"+name, "mtu").Val()
}

func (s *mtuSwitch) setMTU(name, mtu string) {
	s.t.Helper()
	if err := s.db.HSet(s.t.Context(), "PORTCHANNEL|"+name, "mtu", mtu).Err(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *mtuSwitch) rollBack() {
	s.t.Helper()
	s.clock.seconds += txn.DefaultDeadline.Seconds() + 1
	if done, err := s.engine.Expire(s.t.Context()); !done || err != nil {
		s.t.Fatal(done, err)
	}
}

// Every write refreshes the fingerprint of all other records. A rollback
// must not take that for a write: it keeps an outside change to a resource
// the generation did not write, adopted or owned.
func TestRollbackKeepsOutsideChangeToUnwrittenResource(t *testing.T) {
	for _, adopted := range []bool{true, false} {
		t.Run(map[bool]string{true: "adopted", false: "owned"}[adopted], func(t *testing.T) {
			s := newMTUSwitch(t)
			if adopted {
				s.setMTU("PortChannel1", "9100")
			}
			if err := s.ensure(t.Context(), "PortChannel1"); err != nil {
				t.Fatal(err)
			}
			if r, err := s.engine.Apply(t.Context(), s.plan(func(ctx context.Context) error { return s.ensure(ctx, "PortChannel2") }), "a"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("%+v %v", r, err)
			}
			s.setMTU("PortChannel1", "1500")
			s.rollBack()
			if got := s.mtu("PortChannel1"); got != "1500" {
				t.Fatalf("the rollback replaced an outside change with %q", got)
			}
			if got := s.mtu("PortChannel2"); got != "" {
				t.Fatalf("the generation's write was not rolled back: %q", got)
			}
		})
	}
}

// Writing a drifted field again leaves the record as it was but for its
// fingerprint. It is still a write of the generation and is rolled back.
func TestRollbackUndoesDriftRepair(t *testing.T) {
	s := newMTUSwitch(t)
	if err := s.ensure(t.Context(), "PortChannel1"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.HSet(t.Context(), "PORTCHANNEL|PortChannel1", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.db.HDel(t.Context(), "PORTCHANNEL|PortChannel1", "mtu").Err(); err != nil {
		t.Fatal(err)
	}
	if r, err := s.engine.Apply(t.Context(), s.plan(func(ctx context.Context) error { return s.ensure(ctx, "PortChannel1") }), "a"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if got := s.mtu("PortChannel1"); got != "9100" {
		t.Fatalf("drift not repaired: %q", got)
	}
	s.rollBack()
	if got := s.mtu("PortChannel1"); got != "" {
		t.Fatalf("the repair was not rolled back: %q", got)
	}
}

// The artifact supervisor can reserve the switch while a generation is in
// flight. That must not keep the rollback from finishing.
func TestRollbackFinishesDuringArtifactReservation(t *testing.T) {
	s := newMTUSwitch(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.m.artifactStateDir = dir
	if r, err := s.engine.Apply(t.Context(), s.plan(func(ctx context.Context) error { return s.ensure(ctx, "PortChannel1") }), "a"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if err := artifactstate.Store(dir, artifactstate.Reservation{Version: 1, Owner: "u", Token: strings.Repeat("a", 32), Manifest: strings.Repeat("b", 64), Phase: "Active"}); err != nil {
		t.Fatal(err)
	}
	s.rollBack()
	if got := s.mtu("PortChannel1"); got != "" {
		t.Fatalf("not rolled back: %q", got)
	}
	if err := s.engine.Guard(t.Context()); err != nil {
		t.Fatalf("writers still frozen: %v", err)
	}
	if err := s.ensure(t.Context(), "PortChannel2"); err == nil {
		t.Fatal("a new write was admitted during the reservation")
	}
}

// A runtime probe can fail right after a write, before the consumers have
// seen it. Inside a transaction that does not fail the write, because the
// transaction verifies the runtime afterwards. A read still reports it.
func TestRuntimeProbeErrorDoesNotFailWriteInTransaction(t *testing.T) {
	s := newMTUSwitch(t)
	plan := s.m.planNetwork
	s.m.planNetwork = func(db vlanChangeDB, r *agent.NetworkRequest) (*networkPlan, error) {
		p, err := plan(db, r)
		if err == nil {
			p.Runtime = func(context.Context, *SonicAgent) (bool, json.RawMessage, error) {
				return false, nil, errors.New("consumer not ready")
			}
		}
		return p, err
	}
	var read error
	r, err := s.engine.Apply(t.Context(), s.plan(func(ctx context.Context) error {
		if err := s.ensure(ctx, "PortChannel1"); err != nil {
			return err
		}
		_, st := s.m.GetNetworkResource(ctx, &agent.NetworkRequest{Kind: "PortChannel", OwnerID: "uid-PortChannel1", Spec: json.RawMessage(`{"name":"PortChannel1"}`)})
		if st != nil {
			read = errors.New(st.Message)
		}
		return nil
	}), "a")
	if err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if read == nil || !strings.Contains(read.Error(), "consumer not ready") {
		t.Fatalf("the read hides the failed probe: %v", read)
	}
	s.rollBack()
	if err := s.ensure(t.Context(), "PortChannel2"); err == nil {
		t.Fatal("outside a transaction the write must report the failed probe")
	}
}
