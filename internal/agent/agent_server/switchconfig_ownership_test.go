// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// ownBackend adds the ownership operations to txBackend: every applied
// owner is one VRF record.
type ownBackend struct {
	*txBackend
	deletes []string
	blocked map[string]bool
}

func (b *ownBackend) NetworkClaims(context.Context) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for owner, ok := range b.applied {
		if ok {
			out[agent.ClaimID("VRF", owner)] = true
		}
	}
	return out, nil
}

func (b *ownBackend) NetworkPlannedKeys(_ context.Context, r *agent.NetworkRequest) (map[string][]string, error) {
	return map[string][]string{"VRF|Vrf" + r.OwnerID: {"NULL"}, "VXLAN_TUNNEL|vtep": {"src_ip", "dst_ip"}}, nil
}

func (b *ownBackend) DeleteNetworkClaim(ctx context.Context, kind, owner string) error {
	if b.guard != nil {
		if err := b.guard(ctx); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deletes = append(b.deletes, agent.ClaimID(kind, owner))
	if b.blocked[owner] {
		return &sonic.DeleteBlockedError{Reason: "still referenced"}
	}
	delete(b.applied, owner)
	return nil
}

func ownServer(t *testing.T) (*proxyServer, *ownBackend, *txClock, string) {
	t.Helper()
	s, b, clock := txServer(t)
	own := &ownBackend{txBackend: b, blocked: map[string]bool{}}
	s.SwitchAgent = own
	s.writes, _ = ceiling.Parse("network")
	dir := filepath.Join(t.TempDir(), "own")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ownership.json")
	if err := configureOwnership(t.Context(), s, path, true); err != nil {
		t.Fatal(err)
	}
	return s, own, clock, path
}

// ownedRequest is a generation that claims claims and sends entries.
func ownedRequest(generation int64, claims []string, entries ...string) *pb.ApplySwitchConfigRequest {
	var pairs [][2]string
	for _, e := range entries {
		pairs = append(pairs, [2]string{"VRF", e})
	}
	r := switchConfigRequest(pairs...)
	r.Generation = generation
	r.Ownership = &pb.SwitchConfigOwnership{Claims: claims}
	return r
}

// apply sends a generation and confirms it over a second connection.
func apply(t *testing.T, s *proxyServer, r *pb.ApplySwitchConfigRequest) (first, confirmed *pb.ApplySwitchConfigResponse) {
	t.Helper()
	first, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r)
	if err != nil || first.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("apply generation %d: %+v %v", r.GetGeneration(), first, err)
	}
	confirmed, err = s.ApplySwitchConfig(onConnection(t.Context(), "c2"), r)
	if err != nil || confirmed.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm generation %d: %+v %v", r.GetGeneration(), confirmed, err)
	}
	return first, confirmed
}

func recordedClaims(t *testing.T, path string) []string {
	t.Helper()
	r, err := (&ownershipStore{path: path}).load()
	if err != nil || r == nil {
		t.Fatalf("ownership record: %+v %v", r, err)
	}
	return r.Claims
}

// A claim that was owned and is dropped is deleted; a claim that was never
// owned is not, and claims whose entry is not sent stay.
func TestSwitchConfigOwnershipDeletesDroppedClaimsOnly(t *testing.T) {
	s, b, _, path := ownServer(t)
	_, confirmed := apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b", "VRF/c"}, "a", "b", "c"))
	if confirmed.GetOwnership() != agent.OwnershipKnown {
		t.Fatalf("greenfield switch: ownership %q", confirmed.GetOwnership())
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b", "VRF/c"}) {
		t.Fatalf("recorded claims %v", got)
	}
	// Configuration written outside the generations is never claimed.
	b.applied["foreign"] = true
	// Generation 2 sends only a; c stays claimed without an entry; b is
	// dropped; never-owned claims cannot be dropped.
	first, _ := apply(t, s, ownedRequest(2, []string{"VRF/a", "VRF/c"}, "a"))
	if !slices.Equal(first.GetDeleted(), []string{"VRF/b"}) || !slices.Equal(b.deletes, []string{"VRF/b"}) {
		t.Fatalf("deleted %v, delete calls %v", first.GetDeleted(), b.deletes)
	}
	if b.applied["b"] || !b.applied["c"] || !b.applied["foreign"] {
		t.Fatalf("state after delete: %v", b.applied)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/c"}) {
		t.Fatalf("recorded claims %v", got)
	}
}

// Dropping every claim leaves an empty record that stays usable: the next
// generation still knows its ownership.
func TestSwitchConfigOwnershipDropsEveryClaim(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a"}, "a"))
	first, _ := apply(t, s, ownedRequest(2, []string{}))
	if !slices.Equal(first.GetDeleted(), []string{"VRF/a"}) || b.applied["a"] {
		t.Fatalf("deleted %v, state %v", first.GetDeleted(), b.applied)
	}
	if got := recordedClaims(t, path); got == nil || len(got) != 0 {
		t.Fatalf("recorded claims %#v, want an empty list", got)
	}
	_, confirmed := apply(t, s, ownedRequest(3, []string{"VRF/a"}, "a"))
	if confirmed.GetOwnership() != agent.OwnershipKnown {
		t.Fatalf("after an empty record: ownership %q", confirmed.GetOwnership())
	}
}

// A blocked delete writes nothing and keeps the claim, so it is tried again.
func TestSwitchConfigOwnershipKeepsBlockedClaims(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	b.blocked["b"] = true
	first, confirmed := apply(t, s, ownedRequest(2, []string{"VRF/a"}, "a"))
	if len(first.GetDeleted()) != 0 || len(first.GetDeleteBlocked()) != 1 || !strings.Contains(first.GetDeleteBlocked()[0], "still referenced") {
		t.Fatalf("blocked delete: %+v", first)
	}
	if confirmed.GetStatus().GetCode() != 0 || !b.applied["b"] {
		t.Fatal("blocked delete must not fail the generation or delete")
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b"}) {
		t.Fatalf("blocked claim not kept: %v", got)
	}
	b.blocked["b"] = false
	if first, _ := apply(t, s, ownedRequest(3, []string{"VRF/a"}, "a")); !slices.Equal(first.GetDeleted(), []string{"VRF/b"}) {
		t.Fatalf("retried delete: %+v", first)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a"}) {
		t.Fatalf("recorded claims %v", got)
	}
}

// Deletes are bounded by the local write ceiling.
func TestSwitchConfigOwnershipDeletesWithinTheCeiling(t *testing.T) {
	s, b, _, _ := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "ACLPolicy/p"}, "a"))
	first, _ := apply(t, s, ownedRequest(2, []string{"VRF/a"}, "a"))
	if len(b.deletes) != 0 || len(first.GetDeleteBlocked()) != 1 || !strings.Contains(first.GetDeleteBlocked()[0], "outside the local write ceiling") {
		t.Fatalf("delete outside the ceiling: calls %v, report %+v", b.deletes, first)
	}
}

// A kind claim keeps every claim of its kind.
func TestSwitchConfigOwnershipKindClaimKeepsTheKind(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	first, _ := apply(t, s, ownedRequest(2, []string{"VRF/a", agent.KindClaim("VRF")}, "a"))
	if len(b.deletes) != 0 || len(first.GetDeleted()) != 0 || !b.applied["b"] {
		t.Fatalf("deleted under a kind claim: %v", b.deletes)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b"}) {
		t.Fatalf("recorded claims %v", got)
	}
}

// A rolled back generation restores what it deleted and keeps the record.
func TestSwitchConfigOwnershipRollbackRestoresDeletes(t *testing.T) {
	s, b, clock, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	r := ownedRequest(2, []string{"VRF/a"}, "a")
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), r); out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || b.applied["b"] {
		t.Fatalf("apply: %+v", out)
	}
	clock.mu.Lock()
	clock.sec += txn.DefaultDeadline.Seconds()
	clock.mu.Unlock()
	if done, err := s.transactions.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if !b.applied["b"] {
		t.Fatal("deleted claim not restored by the rollback")
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a", "VRF/b"}) {
		t.Fatalf("record changed by a rolled back generation: %v", got)
	}
}

// A lost ownership record deletes nothing and reports OwnershipUnknown until
// an operator confirms the claims of a generation.
func TestSwitchConfigOwnershipUnknownDeletesNothing(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	first, confirmed := apply(t, s, ownedRequest(2, []string{"VRF/a"}, "a"))
	if first.GetOwnership() != agent.OwnershipUnknown || confirmed.GetOwnership() != agent.OwnershipUnknown {
		t.Fatalf("ownership %q / %q", first.GetOwnership(), confirmed.GetOwnership())
	}
	if len(b.deletes) != 0 || !b.applied["b"] {
		t.Fatalf("deleted while ownership is unknown: %v", b.deletes)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("record written without confirmation")
	}
	// A confirmation for another generation does not count.
	stale := ownedRequest(3, []string{"VRF/a"}, "a")
	stale.Ownership.ConfirmedGeneration = 2
	if _, confirmed := apply(t, s, stale); confirmed.GetOwnership() != agent.OwnershipUnknown {
		t.Fatal("stale confirmation accepted")
	}
	// The operator confirms generation 4: its claims become the record,
	// and still nothing is deleted.
	confirm := ownedRequest(4, []string{"VRF/a"}, "a")
	confirm.Ownership.ConfirmedGeneration = 4
	if _, confirmed := apply(t, s, confirm); confirmed.GetOwnership() != agent.OwnershipKnown {
		t.Fatalf("confirmed: %q", confirmed.GetOwnership())
	}
	if len(b.deletes) != 0 || !b.applied["b"] {
		t.Fatal("confirmation deleted")
	}
	if got := recordedClaims(t, path); !slices.Equal(got, []string{"VRF/a"}) {
		t.Fatalf("recorded claims %v", got)
	}
	// From now on dropped claims are deleted again.
	apply(t, s, ownedRequest(5, []string{"VRF/a", "VRF/c"}, "a", "c"))
	if first, _ := apply(t, s, ownedRequest(6, []string{"VRF/a"}, "a")); !slices.Equal(first.GetDeleted(), []string{"VRF/c"}) {
		t.Fatalf("delete after confirmation: %+v", first)
	}
}

// A corrupt record is not trusted: ownership is unknown.
func TestSwitchConfigOwnershipCorruptRecordIsUnknown(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b"}, "a", "b"))
	if err := os.WriteFile(path, []byte(`{"version":1,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if first, _ := apply(t, s, ownedRequest(2, []string{"VRF/a"}, "a")); first.GetOwnership() != agent.OwnershipUnknown || len(b.deletes) != 0 {
		t.Fatalf("corrupt record: %+v deletes %v", first, b.deletes)
	}
}

// Observed keys and foreign fields of shared keys are never written.
func TestSwitchConfigOwnershipRefusesObservedAndSharedFields(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ownership *pb.SwitchConfigOwnership
		reason    string
	}{
		{"observed table", &pb.SwitchConfigOwnership{Claims: []string{"VRF/a"}, Observed: []*pb.SwitchConfigObservedTable{{Table: "VXLAN_TUNNEL"}}}, agent.EntryReasonObserved},
		{"observed key", &pb.SwitchConfigOwnership{Claims: []string{"VRF/a"}, Observed: []*pb.SwitchConfigObservedTable{{Table: "VRF", Keys: []string{"Vrfa"}}}}, agent.EntryReasonObserved},
		{"shared key with a foreign field", &pb.SwitchConfigOwnership{Claims: []string{"VRF/a"}, Shared: []*pb.SwitchConfigSharedKey{{Table: "VXLAN_TUNNEL", Key: "vtep", Fields: []string{"src_ip"}}}}, agent.EntryReasonSharedField},
		{"other observed key", &pb.SwitchConfigOwnership{Claims: []string{"VRF/a"}, Observed: []*pb.SwitchConfigObservedTable{{Table: "VRF", Keys: []string{"Vrfz"}}}}, ""},
		{"shared key with owned fields", &pb.SwitchConfigOwnership{Claims: []string{"VRF/a"}, Shared: []*pb.SwitchConfigSharedKey{{Table: "VXLAN_TUNNEL", Key: "vtep", Fields: []string{"src_ip", "dst_ip"}}}}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &ownBackend{txBackend: &txBackend{applied: map[string]bool{}}}
			s := NewProxyServer(b)
			r := switchConfigRequest([2]string{"VRF", "a"})
			r.Ownership = tt.ownership
			out, err := s.ApplySwitchConfig(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			result := out.GetResults()[0]
			if tt.reason == "" {
				if out.GetStatus().GetCode() != 0 || !b.applied["a"] {
					t.Fatalf("permitted entry refused: %+v", out)
				}
				return
			}
			if result.GetReason() != tt.reason || result.GetStatus().GetCode() != agenterrors.OWNERSHIP_REFUSED || out.GetStatus().GetCode() == 0 {
				t.Fatalf("result %+v status %+v", result, out.GetStatus())
			}
			if len(b.ensured) != 0 {
				t.Fatal("refused entry written")
			}
		})
	}
}

func TestConfigureOwnership(t *testing.T) {
	b := &ownBackend{txBackend: &txBackend{applied: map[string]bool{}}}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, "", false); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "own.json")
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, path, false); err == nil {
		t.Fatal("ownership without transactions accepted")
	}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, "relative.json", true); err == nil {
		t.Fatal("relative path accepted")
	}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: &txBackend{}}, path, true); err == nil {
		t.Fatal("backend without ownership accepted")
	}
	// A switch that already holds network records starts without a record:
	// ownership is unknown.
	b.applied = map[string]bool{"a": true}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, path, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("record created on a switch with network records")
	}
	// An empty switch starts with an empty record.
	b.applied = map[string]bool{}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, path, true); err != nil {
		t.Fatal(err)
	}
	if got := recordedClaims(t, path); len(got) != 0 {
		t.Fatalf("initial record %v", got)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := configureOwnership(t.Context(), &proxyServer{SwitchAgent: b}, path, true); err == nil {
		t.Fatal("world-writable directory accepted")
	}
}

// A request with more entries that confirms the in-flight transaction also
// saves that transaction's ownership record, so the new transaction it then
// starts deletes nothing again. A request with different ownership does not
// confirm it.
func TestSwitchConfigOwnershipConfirmedByARequestWithMoreEntries(t *testing.T) {
	s, b, _, path := ownServer(t)
	apply(t, s, ownedRequest(1, []string{"VRF/a", "VRF/b", "VRF/c"}, "a", "b", "c"))
	claims := []string{"VRF/a", "VRF/b"}
	first, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), ownedRequest(2, claims, "a"))
	if err != nil || first.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || !slices.Equal(first.GetDeleted(), []string{"VRF/c"}) {
		t.Fatalf("apply: %+v %v", first, err)
	}
	other := ownedRequest(2, []string{"VRF/a", "VRF/b", "VRF/d"}, "a", "b")
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), other); out.GetStatus().GetCode() != agenterrors.SERVER_ERROR {
		t.Fatalf("different ownership confirmed the transaction: %+v", out.GetStatus())
	}
	more := ownedRequest(2, claims, "a", "b")
	out, err := s.ApplySwitchConfig(onConnection(t.Context(), "c2"), more)
	if err != nil || out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("superset: %+v %v", out, err)
	}
	if got := recordedClaims(t, path); !slices.Equal(got, claims) {
		t.Fatalf("ownership record of the confirmed transaction not saved: %v", got)
	}
	if len(out.GetDeleted()) != 0 || !slices.Equal(b.deletes, []string{"VRF/c"}) {
		t.Fatalf("the new transaction deleted again: %v, delete calls %v", out.GetDeleted(), b.deletes)
	}
	if out, _ := s.ApplySwitchConfig(onConnection(t.Context(), "c3"), more); out.GetStatus().GetCode() != 0 {
		t.Fatalf("confirm: %+v", out.GetStatus())
	}
	if got := recordedClaims(t, path); !slices.Equal(got, claims) {
		t.Fatalf("recorded claims %v", got)
	}
}
