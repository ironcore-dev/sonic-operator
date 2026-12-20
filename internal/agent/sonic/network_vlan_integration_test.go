//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn/txntest"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
)

func networkVLANRequest(id uint32, policy string, members ...string) *agent.NetworkRequest {
	list := []map[string]string{}
	for _, m := range members {
		name, mode, _ := strings.Cut(m, "=")
		list = append(list, map[string]string{"interfaceName": name, "taggingMode": mode})
	}
	spec, _ := json.Marshal(map[string]any{"switchRef": map[string]string{"name": "leaf-0"}, "managementPolicy": "Manage", "vlanID": id, "reconcilePolicy": policy, "members": list})
	return &agent.NetworkRequest{Kind: networkKindVLAN, OwnerID: fmt.Sprintf("uid-%d", id), Spec: spec}
}

func networkVLANEnsure(ctx context.Context, m *SonicAgent, r *agent.NetworkRequest) error {
	if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
		return errors.New(st.Message)
	}
	return nil
}

// networkVLANFixture is an agent on a switch with four ports. CONFIG_DB and
// APPL_DB are databases of one disposable Redis.
func networkVLANFixture(t *testing.T, seed vlanChangeDB) (*suiteBackend, *SonicAgent, *redis.Client) {
	t.Helper()
	db := newVLANRedis(t)
	all := vlanChangeDB{"PORT|Ethernet0": {"lanes": "1"}, "PORT|Ethernet4": {"lanes": "2"}, "PORT|Ethernet8": {"lanes": "3"}, "PORT|Ethernet12": {"lanes": "4"}}
	maps.Copy(all, seed)
	b, _ := newSuiteSwitch(t, db, all)
	opts := *db.Options()
	opts.DB = 0
	appl := redis.NewClient(&opts)
	t.Cleanup(func() { _ = appl.Close() })
	m := b.agent(t)
	m.clientPool["APPL_DB"] = appl
	return b, m, appl
}

func (b *suiteBackend) row(t *testing.T, key string) map[string]string {
	t.Helper()
	out, err := b.db.HGetAll(t.Context(), key).Result()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A generation that creates a VLAN, adds a port to one and removes one from
// it passes the transaction suite.
func TestNetworkVLANTransactionSuite(t *testing.T) {
	db := newVLANRedis(t)
	txntest.TestGroup(t, func(t *testing.T) *txntest.Switch {
		b, sw := newSuiteSwitch(t, db, vlanChangeDB{
			"PORT|Ethernet0": {"lanes": "1"}, "PORT|Ethernet4": {"lanes": "2"}, "PORT|Ethernet8": {"lanes": "3"},
			"VLAN|Vlan10":                  {"vlanid": "10"},
			"VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"},
			"FOREIGN|x":                    {"a": "1"},
		})
		if err := networkVLANEnsure(txn.Within(t.Context()), b.agent(t), networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
			t.Fatal(err)
		}
		if err := b.save(t.Context()); err != nil {
			t.Fatal(err)
		}
		var m *SonicAgent
		sw.Open = func(t *testing.T) txn.Group {
			m = b.agent(t)
			g, err := m.NetworkTransactionGroup()
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		for _, r := range []*agent.NetworkRequest{
			networkVLANRequest(10, "Owned", "Ethernet4=tagged"),
			networkVLANRequest(20, "Owned", "Ethernet4=tagged", "Ethernet0=tagged"),
		} {
			sw.Steps = append(sw.Steps, func(ctx context.Context) error { return networkVLANEnsure(ctx, m, r) })
		}
		sw.Foreign = func(t *testing.T) {
			changes := vlanChangeDB{"FOREIGN|x": {"a": "2"}, "VLAN_MEMBER|Vlan10|Ethernet12": {"tagging_mode": "tagged"}}
			for key, fields := range changes {
				if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
					t.Fatal(err)
				}
			}
		}
		return sw
	})
}

func TestNetworkVLANRemovesOnlyWhatItAdded(t *testing.T) {
	seed := vlanChangeDB{
		"VLAN|Vlan10":                  {"vlanid": "10"},
		"VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"},
		"VLAN_MEMBER|Vlan10|Ethernet4": {"tagging_mode": "tagged"},
	}
	for policy, want := range map[string]bool{"Owned": true, "Additive": false} {
		t.Run(policy, func(t *testing.T) {
			b, m, _ := networkVLANFixture(t, seed)
			ctx := txn.Within(t.Context())
			// Ethernet4 is adopted, Ethernet0 is added, Ethernet8 is foreign.
			if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, policy, "Ethernet0=untagged", "Ethernet4=tagged")); err != nil {
				t.Fatal(err)
			}
			if len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0 {
				t.Fatal("member not added")
			}
			if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, policy)); err != nil {
				t.Fatal(err)
			}
			if gone := len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0; gone != want {
				t.Fatalf("the member it added is gone: %v, want %v", gone, want)
			}
			for _, port := range []string{"Ethernet4", "Ethernet8"} {
				if b.row(t, "VLAN_MEMBER|Vlan10|"+port)["tagging_mode"] != "tagged" {
					t.Fatalf("%s, which it did not add, is gone", port)
				}
			}
			// A released member is foreign from now on.
			if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned")); err != nil {
				t.Fatal(err)
			}
			if gone := len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0; gone != want {
				t.Fatal("a released member was removed later")
			}
		})
	}
}

// A member whose mode somebody changed is not the one the operator added.
func TestNetworkVLANKeepsAMemberSomebodyChanged(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	if err := b.db.HSet(ctx, "VLAN_MEMBER|Vlan10|Ethernet0", "tagging_mode", "tagged").Err(); err != nil {
		t.Fatal(err)
	}
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned")); err != nil {
		t.Fatal(err)
	}
	if b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")["tagging_mode"] != "tagged" {
		t.Fatal("a member somebody changed was removed")
	}
}

func TestNetworkVLANRefusesUnsafeMembers(t *testing.T) {
	seed := vlanChangeDB{
		"VLAN|Vlan20":                                {"vlanid": "20"},
		"VLAN_MEMBER|Vlan20|Ethernet0":               {"tagging_mode": "untagged"},
		"VLAN|Vlan10":                                {"vlanid": "10"},
		"VLAN_MEMBER|Vlan10|Ethernet8":               {"tagging_mode": "tagged"},
		"INTERFACE|Ethernet4":                        {"NULL": "NULL"},
		"PORTCHANNEL|PortChannel1":                   {"admin_status": "up"},
		"PORTCHANNEL_MEMBER|PortChannel1|Ethernet12": {"NULL": "NULL"},
	}
	for name, tt := range map[string][2]string{
		"untagged in another VLAN": {"Ethernet0=untagged", "already an untagged member of Vlan20"},
		"routed":                   {"Ethernet4=tagged", "routed"},
		"other mode":               {"Ethernet8=untagged", "remove it before adding it"},
		"LAG member":               {"Ethernet12=tagged", "LAG"},
		"missing":                  {"Ethernet99=tagged", "Ethernet99"},
	} {
		t.Run(name, func(t *testing.T) {
			b, m, _ := networkVLANFixture(t, seed)
			before, err := b.running(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := networkVLANEnsure(txn.Within(t.Context()), m, networkVLANRequest(10, "Owned", tt[0])); err == nil || !strings.Contains(err.Error(), tt[1]) {
				t.Fatalf("got %v, want %q", err, tt[1])
			}
			after, err := b.running(t.Context())
			if err != nil || vlanAuthorityHash(before) != vlanAuthorityHash(after) {
				t.Fatalf("a refused request changed CONFIG_DB: %v", err)
			}
		})
	}
}

func TestNetworkVLANIsWrittenOnlyInATransaction(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	if err := networkVLANEnsure(t.Context(), m, networkVLANRequest(10, "Additive")); err == nil || len(b.row(t, "VLAN|Vlan10")) != 0 {
		t.Fatalf("written outside a transaction: %v", err)
	}
}

// Deleting the claim keeps the VLAN and its members: they become foreign.
func TestNetworkVLANClaimDeletionKeepsTheVLAN(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANRequest(10, "Owned", "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
		t.Fatal(err)
	}
	if len(b.row(t, "VLAN|Vlan10")) == 0 || len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0 {
		t.Fatal("configuration removed")
	}
	other := networkVLANRequest(10, "Owned")
	other.OwnerID = "uid-other"
	if err := networkVLANEnsure(ctx, m, other); err != nil {
		t.Fatalf("the VLAN cannot be claimed again: %v", err)
	}
	if len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0 {
		t.Fatal("the new owner removed a member it did not add")
	}
}

// An authoritative SwitchVLAN and a delivered one exclude each other.
func TestNetworkVLANExcludesAuthoritativeOwnership(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	m.journalDir = t.TempDir()
	if err := os.Chmod(m.journalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.journalDir, ".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	authority := &agent.VLANAuthorityRequest{OwnerID: "uid-other", VLAN: &agent.VLAN{ID: 10}, AdoptionDigest: vlanAuthorityDigest(mustRunning(t, b), 10)}
	if _, st := m.ReconcileVLANAuthority(t.Context(), authority); st == nil || !strings.Contains(st.Message, "SwitchConfig") {
		t.Fatalf("authoritative ownership of a delivered VLAN: %+v", st)
	}
	// The same SwitchVLAN changed its reconcilePolicy: its record gives way.
	same := networkVLANRequest(10, "Owned")
	if err := m.releaseNetworkVLANRecord(t.Context(), 10, same.OwnerID); err != nil {
		t.Fatal(err)
	}
	if err := m.releaseNetworkVLANRecord(t.Context(), 10, authority.OwnerID); err != nil {
		t.Fatalf("the released record still refuses authoritative ownership: %v", err)
	}
	if len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) == 0 {
		t.Fatal("releasing the record changed the switch")
	}
	authority = &agent.VLANAuthorityRequest{OwnerID: "uid-b", VLAN: &agent.VLAN{ID: 11}}
	j, err := m.lockVLANAuthorityJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	owned := vlanAuthorityDesired(authority)
	err = j.store(&vlanAuthorityRecord{Version: 1, VLANID: 11, OwnerID: "uid-b", Confirmed: owned, Fingerprint: vlanAuthorityHash(owned)})
	j.close()
	if err != nil {
		t.Fatal(err)
	}
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(11, "Owned")); err == nil || !strings.Contains(err.Error(), "authoritative") {
		t.Fatalf("a delivered VLAN over an authoritative one: %v", err)
	}
}

func mustRunning(t *testing.T, b *suiteBackend) vlanChangeDB {
	t.Helper()
	db, err := b.running(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestNetworkVLANRuntimeFollowsAPPLDB(t *testing.T) {
	b, m, appl := networkVLANFixture(t, vlanChangeDB{"VLAN|Vlan10": {"vlanid": "10"}, "VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"}})
	ctx := txn.Within(t.Context())
	r := networkVLANRequest(10, "Owned", "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	check := func(want bool, step string) {
		t.Helper()
		out, st := m.GetNetworkResource(ctx, r)
		if st != nil || out.RuntimeVerified != want {
			t.Fatalf("%s: %+v %+v, want runtime verified %v", step, out, st, want)
		}
	}
	set := func(key, field, value string) {
		t.Helper()
		if err := appl.HSet(ctx, key, field, value).Err(); err != nil {
			t.Fatal(err)
		}
	}
	check(false, "APPL_DB is empty")
	set("VLAN_TABLE:Vlan10", "admin_status", "up")
	set("VLAN_MEMBER_TABLE:Vlan10:Ethernet0", "tagging_mode", "tagged")
	check(false, "wrong mode")
	set("VLAN_MEMBER_TABLE:Vlan10:Ethernet0", "tagging_mode", "untagged")
	// The foreign Ethernet8 is configured and not in effect.
	check(true, "in effect")
	set("VLAN_MEMBER_TABLE:Vlan10:Ethernet4", "tagging_mode", "tagged")
	check(false, "APPL_DB keeps a member CONFIG_DB does not have")
	if err := b.db.HSet(ctx, "VLAN_MEMBER|Vlan10|Ethernet4", "tagging_mode", "tagged").Err(); err != nil {
		t.Fatal(err)
	}
	check(true, "the other member is configured")
}

// Adopting many VLANs at once, as the first generation on an existing switch
// does, stays well within the engine's budget for apply and verify.
func TestNetworkVLANManyVLANsFitTheBudget(t *testing.T) {
	const vlans = 300
	seed := vlanChangeDB{}
	for i := range 64 {
		seed[fmt.Sprintf("PORT|Ethernet%d", i*4)] = map[string]string{"lanes": fmt.Sprint(i), "alias": fmt.Sprintf("etp%d", i), "speed": "100000", "mtu": "9100", "admin_status": "up"}
	}
	var reqs []*agent.NetworkRequest
	for i := range vlans {
		id := uint32(100 + i)
		var members []string
		seed[fmt.Sprintf("VLAN|Vlan%d", id)] = map[string]string{"vlanid": fmt.Sprint(id)}
		for p := range 8 {
			port := fmt.Sprintf("Ethernet%d", p*4)
			seed[fmt.Sprintf("VLAN_MEMBER|Vlan%d|%s", id, port)] = map[string]string{"tagging_mode": "tagged"}
			members = append(members, port+"=tagged")
		}
		reqs = append(reqs, networkVLANRequest(id, "Additive", members...))
	}
	_, m, _ := networkVLANFixture(t, seed)
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: &transactionClock{seconds: 100}, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	var applied, verified time.Duration
	plan := txn.Plan{
		Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(make([]byte, 32))},
		Groups:     []string{NetworkTableGroup},
		Apply: func(ctx context.Context) error {
			start := time.Now()
			defer func() { applied = time.Since(start) }()
			_, statuses := m.NetworkVLANs(ctx, reqs, true)
			for _, st := range statuses {
				if st != nil {
					return errors.New(st.Message)
				}
			}
			return nil
		},
		Verify: func(ctx context.Context) error {
			start := time.Now()
			defer func() { verified = time.Since(start) }()
			results, statuses := m.NetworkVLANs(ctx, reqs, false)
			for i, out := range results {
				if statuses[i] != nil || !out.ConfigurationVerified {
					return fmt.Errorf("not verified: %+v", statuses[i])
				}
			}
			return nil
		},
	}
	r, err := engine.Apply(t.Context(), plan, "c1")
	t.Logf("%d VLANs: apply %s, verify %s", vlans, applied, verified)
	if err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if applied+verified > 15*time.Second {
		t.Fatalf("apply and verify take %s; a switch is several times slower than this machine and has 45s", applied+verified)
	}
}

// networkVLANWrite writes the VLANs of one generation.
func networkVLANWrite(ctx context.Context, m *SonicAgent, requests ...*agent.NetworkRequest) error {
	_, statuses := m.NetworkVLANs(ctx, requests, true)
	var errs []error
	for _, st := range statuses {
		if st != nil {
			errs = append(errs, errors.New(st.Message))
		}
	}
	return errors.Join(errs...)
}

// An untagged port that one VLAN drops and another adds in the same
// generation moves: the removal is written first, and the port is added to
// its new VLAN only after SONiC took it out of the old one (#139).
func TestNetworkVLANMovesAnUntaggedPortInOneGeneration(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged", "Ethernet4=tagged")); err != nil {
		t.Fatal(err)
	}
	// SONiC has the port untagged in Vlan10 until the test takes it out.
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan10", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_MEMBER_TABLE:Vlan10:Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	removed := make(chan struct{})
	addedEarly := make(chan bool, 1)
	go func() {
		defer close(removed)
		// Wait until CONFIG_DB no longer lists the port in Vlan10.
		for b.has("VLAN_MEMBER|Vlan10|Ethernet0") {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		addedEarly <- b.has("VLAN_MEMBER|Vlan20|Ethernet0")
		_ = appl.Del(context.Background(), "VLAN_MEMBER_TABLE:Vlan10:Ethernet0").Err()
	}()
	if err := networkVLANWrite(ctx, m,
		networkVLANRequest(10, "Owned", "Ethernet4=tagged"),
		networkVLANRequest(20, "Owned", "Ethernet0=untagged"),
	); err != nil {
		t.Fatal(err)
	}
	<-removed
	if <-addedEarly {
		t.Error("the port was added to Vlan20 before SONiC took it out of Vlan10")
	}
	if len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) != 0 || b.row(t, "VLAN_MEMBER|Vlan20|Ethernet0")["tagging_mode"] != "untagged" {
		t.Fatalf("running configuration: %v", mustRunning(t, b))
	}
	if b.row(t, "VLAN_MEMBER|Vlan10|Ethernet4")["tagging_mode"] != "tagged" {
		t.Fatal("the other member of Vlan10 was touched")
	}
}

// When SONiC does not take the port out of its old VLAN in time, the port is
// not added to the new one. The removal stays for the rollback to put back.
func TestNetworkVLANMoveStopsWhenTheRemovalTakesNoEffect(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan10", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_MEMBER_TABLE:Vlan10:Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	wait := networkVLANMoveWait
	networkVLANMoveWait = 500 * time.Millisecond
	t.Cleanup(func() { networkVLANMoveWait = wait })
	err := networkVLANWrite(ctx, m, networkVLANRequest(10, "Owned"), networkVLANRequest(20, "Owned", "Ethernet0=untagged"))
	if err == nil || !strings.Contains(err.Error(), "did not take Ethernet0 in Vlan10 out") {
		t.Fatalf("got %v, want the move to stop", err)
	}
	if len(b.row(t, "VLAN_MEMBER|Vlan20|Ethernet0")) != 0 {
		t.Fatal("the port was added to Vlan20 although it is still untagged in Vlan10")
	}
}

// The rollback of a move moves the port back in the same order (#139).
func TestNetworkVLANRollbackOfAMoveIsOrdered(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	if err := b.save(ctx); err != nil {
		t.Fatal(err)
	}
	before := mustRunning(t, b)
	g, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := g.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := networkVLANWrite(ctx, m, networkVLANRequest(10, "Owned"), networkVLANRequest(20, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	// SONiC has the port untagged in Vlan20 until the test takes it out.
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan20", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_MEMBER_TABLE:Vlan20:Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	addedEarly := make(chan bool, 1)
	go func() {
		for b.has("VLAN_MEMBER|Vlan20|Ethernet0") {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		addedEarly <- b.has("VLAN_MEMBER|Vlan10|Ethernet0")
		_ = appl.Del(context.Background(), "VLAN_MEMBER_TABLE:Vlan20:Ethernet0").Err()
	}()
	if err := g.Restore(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	if <-addedEarly {
		t.Error("the rollback put the port back into Vlan10 before SONiC took it out of Vlan20")
	}
	after := mustRunning(t, b)
	for _, key := range []string{"VLAN|Vlan10", "VLAN_MEMBER|Vlan10|Ethernet0", "VLAN_MEMBER|Vlan20|Ethernet0"} {
		if !maps.Equal(before[key], after[key]) {
			t.Errorf("%s = %v after the rollback, want %v", key, after[key], before[key])
		}
	}
}

// has reports whether CONFIG_DB has the row; for use outside the test's
// goroutine.
func (b *suiteBackend) has(key string) bool {
	n, err := b.db.Exists(context.Background(), key).Result()
	return err != nil || n == 1
}

// A rollback of a move whose wait for SONiC times out after it took the port
// out of the new VLAN says exactly what it wrote and what it did not, not
// that its outcome is uncertain, and finishes on retry
// (kubermatic-labs/sonic-operator#178).
func TestNetworkVLANRollbackOfAMoveReportsAWaitTimeout(t *testing.T) {
	b, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	if err := networkVLANEnsure(ctx, m, networkVLANRequest(10, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	if err := b.save(ctx); err != nil {
		t.Fatal(err)
	}
	before := mustRunning(t, b)
	g, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := g.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := networkVLANWrite(ctx, m, networkVLANRequest(10, "Owned"), networkVLANRequest(20, "Owned", "Ethernet0=untagged")); err != nil {
		t.Fatal(err)
	}
	// SONiC keeps the port untagged in Vlan20.
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan20", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_MEMBER_TABLE:Vlan20:Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	wait := networkVLANMoveWait
	networkVLANMoveWait = 500 * time.Millisecond
	t.Cleanup(func() { networkVLANMoveWait = wait })
	err = g.Restore(t.Context(), snap)
	if err == nil {
		t.Fatal("the restore finished although SONiC kept the port in Vlan20")
	}
	for _, want := range []string{
		"did not take Ethernet0 in Vlan20 out",
		"wrote nothing",
		"written by this restore: VLAN_MEMBER|Vlan20|Ethernet0",
		"not written yet: ",
		"VLAN_MEMBER|Vlan10|Ethernet0",
		"resumes from here on retry",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "uncertain") {
		t.Errorf("error %q calls a known outcome uncertain", err)
	}
	if b.has("VLAN_MEMBER|Vlan20|Ethernet0") || b.has("VLAN_MEMBER|Vlan10|Ethernet0") {
		t.Fatalf("running configuration: %v", mustRunning(t, b))
	}
	// Once SONiC took the port out, the retried restore finishes.
	if err := appl.Del(ctx, "VLAN_MEMBER_TABLE:Vlan20:Ethernet0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := g.Restore(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	after := mustRunning(t, b)
	for _, key := range []string{"VLAN|Vlan10", "VLAN_MEMBER|Vlan10|Ethernet0", "VLAN_MEMBER|Vlan20|Ethernet0"} {
		if !maps.Equal(before[key], after[key]) {
			t.Errorf("%s = %v after the rollback, want %v", key, after[key], before[key])
		}
	}
}
