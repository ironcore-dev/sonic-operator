//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
)

// vlanVNIBatchEntries is the number of VLANVNI entries of the batched
// measurement: a few hundred, as many Subnets on one switch produce.
const vlanVNIBatchEntries = 300

// vlanVNIBatchCommands bounds the container commands of a batched apply and
// verify, whatever the number of entries: the checks that the entries
// share run once.
const vlanVNIBatchCommands = 10

// vlanVNIBatchBudget is the time a transaction has to apply and verify a
// generation (txn.DefaultDeadline's apply and verify share).
const vlanVNIBatchBudget = 45 * time.Second

// vlanVNIRequests creates the VLANs of n mappings and returns their requests.
func vlanVNIRequests(t *testing.T, db *redis.Client, first, n int) []*agent.NetworkRequest {
	t.Helper()
	pipe := db.Pipeline()
	var reqs []*agent.NetworkRequest
	for i := range n {
		id := first + i
		pipe.HSet(t.Context(), fmt.Sprintf("VLAN|Vlan%d", id), "vlanid", fmt.Sprint(id))
		reqs = append(reqs, vlanVNIRequest(id))
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	return reqs
}

func vlanVNIRequest(id int) *agent.NetworkRequest {
	spec := fmt.Sprintf(`{"tunnel":"vtep1","vlanID":%d,"vni":%d,"routeDistinguisher":"65001:%d","importRouteTargets":["65001:%d"],"exportRouteTargets":["65001:%d"]}`, id, 10000+id, id, id, id)
	r := evpnTestRequest("VLANVNI", spec)
	r.OwnerID = fmt.Sprintf("vni-%d", id)
	return r
}

// vlanVNICommands counts every container command run under the returned
// context, which is inside a transaction.
func vlanVNICommands(t *testing.T, m *SonicAgent) (context.Context, *atomic.Int64) {
	t.Helper()
	var commands atomic.Int64
	ctx := evpnTestCommands(t, evpnTestFRR, func(*exec.Cmd) ([]byte, error, bool) {
		commands.Add(1)
		return nil, nil, false
	})
	routing := ctx.Value(routingCommandRunnerKey{}).(routingCommandRunner)
	ctx = context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		commands.Add(1)
		return routing(cmd)
	}))
	m.txnPreflightWait = networkPreflightWait
	return txn.Within(ctx), &commands
}

func vlanVNIJournal(t *testing.T, m *SonicAgent) *networkJournalState {
	t.Helper()
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func vlanVNIRows(db vlanChangeDB) vlanChangeDB {
	out := vlanChangeDB{}
	for key, row := range db {
		if strings.HasPrefix(key, "VXLAN_TUNNEL_MAP|") || strings.HasPrefix(key, "BGP_GLOBALS_EVPN_VNI") {
			out[key] = row
		}
	}
	return out
}

// TestNetworkVLANVNIBatchBudget measures a few hundred VLANVNI entries
// applied and verified together (#142), against a local Redis, and counts
// the container commands. One at a time the same work takes about 16
// commands per entry (TestNetworkVLANVNIManyEntriesBudget).
func TestNetworkVLANVNIBatchBudget(t *testing.T) {
	m, db := evpnRedisFixture(t)
	reqs := vlanVNIRequests(t, db, 100, vlanVNIBatchEntries)
	ctx, commands := vlanVNICommands(t, m)

	start := time.Now()
	_, statuses := m.NetworkVLANVNIs(ctx, reqs, true)
	for i, st := range statuses {
		if st != nil {
			t.Fatalf("%s: %+v", reqs[i].OwnerID, st)
		}
	}
	applied, applyCommands := time.Since(start), commands.Load()
	start = time.Now()
	results, statuses := m.NetworkVLANVNIs(ctx, reqs, false)
	for i := range reqs {
		if statuses[i] != nil || results[i] == nil || !results[i].ConfigurationVerified {
			t.Fatalf("%s not verified: %+v %+v", reqs[i].OwnerID, results[i], statuses[i])
		}
	}
	verified, verifyCommands := time.Since(start), commands.Load()-applyCommands
	t.Logf("%d VLANVNI entries together: apply %s, verify %s, %d container commands in all (apply %d, verify %d)",
		vlanVNIBatchEntries, applied.Round(time.Millisecond), verified.Round(time.Millisecond), applyCommands+verifyCommands, applyCommands, verifyCommands)
	if applyCommands+verifyCommands > vlanVNIBatchCommands {
		t.Fatalf("%d container commands for %d entries; a batch runs its shared checks once (at most %d)", applyCommands+verifyCommands, vlanVNIBatchEntries, vlanVNIBatchCommands)
	}
	if applied+verified > vlanVNIBatchBudget {
		t.Fatalf("apply and verify took %s, more than a transaction's %s", applied+verified, vlanVNIBatchBudget)
	}
	if got := len(vlanVNIJournal(t, m).Records); got != vlanVNIBatchEntries {
		t.Fatalf("%d journal records, want %d", got, vlanVNIBatchEntries)
	}
}

// A batch leaves CONFIG_DB and the journal as the same entries written one
// at a time do, and sending it again writes nothing.
func TestNetworkVLANVNIBatchMatchesOneAtATime(t *testing.T) {
	one, oneDB := evpnRedisFixture(t)
	many, manyDB := evpnRedisFixture(t)
	reqs := vlanVNIRequests(t, oneDB, 200, 5)
	vlanVNIRequests(t, manyDB, 200, 5)
	ctx, _ := vlanVNICommands(t, one)
	for _, r := range reqs {
		if _, st := one.EnsureNetworkResource(ctx, r); st != nil {
			t.Fatalf("%s: %+v", r.OwnerID, st)
		}
	}
	ctx, _ = vlanVNICommands(t, many)
	if _, statuses := many.NetworkVLANVNIs(ctx, reqs, true); slicesNotNil(statuses) {
		t.Fatalf("batch: %+v", statuses)
	}
	a, _, err := one.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b, raw, err := many.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("CONFIG_DB differs:\none at a time %v\ntogether %v", vlanVNIRows(a), vlanVNIRows(b))
	}
	if ja, jb := vlanVNIJournal(t, one), vlanVNIJournal(t, many); !reflect.DeepEqual(ja.Records, jb.Records) {
		t.Fatalf("journal differs:\none at a time %+v\ntogether %+v", ja.Records, jb.Records)
	}
	// Each entry is observed as one entry is.
	for _, r := range reqs {
		out, st := many.GetNetworkResource(ctx, r)
		results, statuses := many.NetworkVLANVNIs(ctx, []*agent.NetworkRequest{r}, false)
		if st != nil || statuses[0] != nil || !reflect.DeepEqual(out, results[0]) {
			t.Fatalf("%s observed differently:\none %+v %+v\nbatch %+v %+v", r.OwnerID, out, st, results[0], statuses[0])
		}
	}
	if _, statuses := many.NetworkVLANVNIs(ctx, reqs, true); slicesNotNil(statuses) {
		t.Fatalf("again: %+v", statuses)
	}
	if _, again, _ := many.vlanChangeSnapshot(t.Context()); again != raw {
		t.Fatal("sending the batch again changed CONFIG_DB")
	}
}

func slicesNotNil(statuses []*agent.Status) bool {
	for _, st := range statuses {
		if st != nil {
			return true
		}
	}
	return false
}

// A generation keeps its dependency order: a mapping whose VLAN is not
// there yet refuses the whole batch, and nothing is written; once the
// generation's VLANs are written (NetworkVLANs, before the run of
// mappings), the same batch is written.
func TestNetworkVLANVNIBatchAfterItsVLANs(t *testing.T) {
	m, db := evpnRedisFixture(t)
	reqs := vlanVNIRequests(t, db, 300, 3)
	reqs = append(reqs, vlanVNIRequest(310))
	ctx, _ := vlanVNICommands(t, m)
	before, raw, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	journal := vlanVNIJournal(t, m)
	_, statuses := m.NetworkVLANVNIs(ctx, reqs, true)
	for i, st := range statuses {
		if st == nil {
			t.Fatalf("%s written without its VLAN", reqs[i].OwnerID)
		}
	}
	if statuses[3].Code != agenterrors.BAD_REQUEST || !strings.Contains(statuses[3].Message, "VLAN must already exist") || !strings.Contains(statuses[0].Message, "not written") {
		t.Fatalf("statuses: %+v", statuses)
	}
	if _, again, _ := m.vlanChangeSnapshot(t.Context()); again != raw {
		t.Fatalf("a refused batch wrote: %v", vlanVNIRows(before))
	}
	if !reflect.DeepEqual(vlanVNIJournal(t, m).Records, journal.Records) {
		t.Fatal("a refused batch changed the journal")
	}
	vlan := &agent.NetworkRequest{Kind: networkKindVLAN, OwnerID: "vlan-310", Spec: []byte(`{"vlanID":310,"members":[],"reconcilePolicy":"Additive"}`)}
	if _, statuses := m.NetworkVLANs(ctx, []*agent.NetworkRequest{vlan}, true); slicesNotNil(statuses) {
		t.Fatalf("VLAN: %+v", statuses)
	}
	if _, statuses := m.NetworkVLANVNIs(ctx, reqs, true); slicesNotNil(statuses) {
		t.Fatalf("after the VLAN: %+v", statuses)
	}
	if db.Exists(t.Context(), "VXLAN_TUNNEL_MAP|vtep1|map_10310_Vlan310").Val() != 1 {
		t.Fatal("the mapping of the new VLAN is not written")
	}
}

// A batched write that stops part way, with its outcome unknown, is rolled
// back completely: the journal covered every entry before the first write,
// so the transaction's restore removes every mapping, also those the write
// did not reach, and keeps foreign configuration.
func TestNetworkVLANVNIBatchPartialWriteRollsBackEveryVNI(t *testing.T) {
	m, db := evpnRedisFixture(t)
	saves := 0
	m.saveConfig = func(context.Context) *agent.Status { saves++; return nil }
	withSavedFile(m, &saves)
	reqs := vlanVNIRequests(t, db, 400, 20)
	if err := db.HSet(t.Context(), "FOREIGN|x", "a", "1").Err(); err != nil {
		t.Fatal(err)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := group.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// The write reaches half of the rows, then its connection fails.
	written := 0
	change := vlanVNIChange
	t.Cleanup(func() { vlanVNIChange = change })
	vlanVNIChange = func(ctx context.Context, m *SonicAgent, _ string, _, to vlanChangeDB) (bool, error) {
		// The batch holds the journal lock: read it as evpnOwnedPeer does.
		root, err := os.OpenRoot(m.networkJournalDir)
		if err != nil {
			return false, err
		}
		recorded, err := loadNetworkJournal(&vlanAuthorityJournal{root: root})
		_ = root.Close()
		if err != nil {
			return false, err
		}
		for key := range to {
			covered := false
			for _, r := range recorded.Records {
				covered = covered || r.Fields[key] != nil
			}
			if !covered {
				t.Errorf("%s is written before the journal covers it", key)
			}
		}
		for key, fields := range to {
			if written >= len(to)/2 {
				break
			}
			if err := db.HSet(ctx, key, fields).Err(); err != nil {
				return false, err
			}
			written++
		}
		return false, fmt.Errorf("connection reset")
	}
	ctx, _ := vlanVNICommands(t, m)
	_, statuses := m.NetworkVLANVNIs(ctx, reqs, true)
	for i, st := range statuses {
		if st == nil || st.Code != agenterrors.SERVER_ERROR || !strings.Contains(st.Message, "outcome is unknown") {
			t.Fatalf("%s: %+v", reqs[i].OwnerID, st)
		}
	}
	partial, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n := len(vlanVNIRows(partial)); written == 0 || n != written {
		t.Fatalf("the failed write left %d rows, want %d", n, written)
	}
	if got := len(vlanVNIJournal(t, m).Records); got != len(reqs) {
		t.Fatalf("%d journal records, want one per entry (%d)", got, len(reqs))
	}
	if err := db.HSet(t.Context(), "FOREIGN|x", "a", "2").Err(); err != nil {
		t.Fatal(err)
	}

	if err := group.Restore(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	after, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rows := vlanVNIRows(after); len(rows) != 0 {
		t.Fatalf("rollback left %d mapping rows: %v", len(rows), rows)
	}
	want := maps.Clone(before)
	want["FOREIGN|x"] = map[string]string{"a": "2"}
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("rollback changed other configuration:\nbefore %v\nafter %v", before, after)
	}
	if got := vlanVNIJournal(t, m).Records; len(got) != 0 {
		t.Fatalf("journal not restored: %+v", got)
	}
	// The restored switch takes the whole batch again.
	vlanVNIChange = change
	if _, statuses := m.NetworkVLANVNIs(ctx, reqs, true); slicesNotNil(statuses) {
		t.Fatalf("again: %+v", statuses)
	}
}

// A write whose outcome is unknown is never answered NOT_READY ("nothing
// was written"), also when its cause is a deadline that runs out during
// the CONFIG_DB change: the transaction must not treat it as not ready.
func TestNetworkVLANVNIBatchUnknownWriteIsNotNotReady(t *testing.T) {
	m, db := evpnRedisFixture(t)
	reqs := vlanVNIRequests(t, db, 500, 3)
	change := vlanVNIChange
	t.Cleanup(func() { vlanVNIChange = change })
	vlanVNIChange = func(context.Context, *SonicAgent, string, vlanChangeDB, vlanChangeDB) (bool, error) {
		return false, fmt.Errorf("eval: %w", context.DeadlineExceeded)
	}
	ctx, _ := vlanVNICommands(t, m)
	_, statuses := m.NetworkVLANVNIs(ctx, reqs, true)
	for i, st := range statuses {
		if st == nil || st.Code != agenterrors.SERVER_ERROR || !strings.Contains(st.Message, "outcome is unknown") || !strings.Contains(st.Message, "deadline exceeded") {
			t.Fatalf("%s: %+v", reqs[i].OwnerID, st)
		}
	}
}

// A rejected write whose journal cannot be put back names the keys that the
// journal still records, which the rollback resets.
func TestNetworkVLANVNIBatchPutBackFailureNamesKeys(t *testing.T) {
	m, db := evpnRedisFixture(t)
	reqs := vlanVNIRequests(t, db, 600, 2)
	change := vlanVNIChange
	t.Cleanup(func() {
		vlanVNIChange = change
		_ = os.Chmod(m.networkJournalDir, 0o700)
	})
	vlanVNIChange = func(context.Context, *SonicAgent, string, vlanChangeDB, vlanChangeDB) (bool, error) {
		// The write is rejected, and the journal can no longer be stored.
		if err := os.Chmod(m.networkJournalDir, 0o500); err != nil {
			t.Fatal(err)
		}
		return false, nil
	}
	ctx, _ := vlanVNICommands(t, m)
	_, statuses := m.NetworkVLANVNIs(ctx, reqs, true)
	for i, st := range statuses {
		if st == nil || st.Code != agenterrors.SERVER_ERROR || !strings.Contains(st.Message, "could not be put back") ||
			!strings.Contains(st.Message, "VXLAN_TUNNEL_MAP|vtep1|map_10600_Vlan600") || !strings.Contains(st.Message, "BGP_GLOBALS_EVPN_VNI|default|l2vpn_evpn|10601") {
			t.Fatalf("%s: %+v", reqs[i].OwnerID, st)
		}
	}
}
