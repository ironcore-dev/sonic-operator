//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// vlanVNIBudgetEntries is the number of VLANVNI entries measured: a Subnet
// produces one next to each VLAN, and a switch may carry a few hundred.
const vlanVNIBudgetEntries = 200

// vlanVNICommandsPerEntry is the number of container commands per VLANVNI
// entry (apply and verify) that the manager's limit of EVPN entries per
// generation (switchConfigMaxEVPNEntries) assumes.
const vlanVNICommandsPerEntry = 16

// TestNetworkVLANVNIManyEntriesBudget measures how long a generation of many
// VLANVNI entries takes to apply and verify one at a time (#142), against
// a local Redis, and counts the container commands each entry runs. On a
// switch every container command (docker exec into bgp or swss) costs
// another 0.1 to 0.5 s, which this machine does not show; the log line is
// the measurement the limit of entries per generation rests on.
func TestNetworkVLANVNIManyEntriesBudget(t *testing.T) {
	m, db := evpnRedisFixture(t)
	pipe := db.Pipeline()
	var reqs []*agent.NetworkRequest
	for i := range vlanVNIBudgetEntries {
		id := 100 + i
		pipe.HSet(t.Context(), fmt.Sprintf("VLAN|Vlan%d", id), "vlanid", fmt.Sprint(id))
		spec := fmt.Sprintf(`{"tunnel":"vtep1","vlanID":%d,"vni":%d,"routeDistinguisher":"65001:%d","importRouteTargets":["65001:%d"],"exportRouteTargets":["65001:%d"]}`, id, 10000+id, id, id, id)
		r := evpnTestRequest("VLANVNI", spec)
		r.OwnerID = fmt.Sprintf("vni-%d", id)
		reqs = append(reqs, r)
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	ctx = txn.Within(ctx)
	m.txnPreflightWait = networkPreflightWait

	start := time.Now()
	for _, r := range reqs {
		if _, st := m.EnsureNetworkResource(ctx, r); st != nil {
			t.Fatalf("%s: %+v", r.OwnerID, st)
		}
	}
	applied, applyCommands := time.Since(start), commands.Load()
	start = time.Now()
	for _, r := range reqs {
		out, _ := m.GetNetworkResource(ctx, r)
		if out == nil || !out.ConfigurationVerified {
			t.Fatalf("%s not verified: %+v", r.OwnerID, out)
		}
	}
	verified, verifyCommands := time.Since(start), commands.Load()-applyCommands
	perEntry := float64(applyCommands+verifyCommands) / vlanVNIBudgetEntries
	t.Logf("%d VLANVNI entries one at a time: apply %s, verify %s, %.1f container commands per entry (apply %d, verify %d)",
		vlanVNIBudgetEntries, applied.Round(time.Millisecond), verified.Round(time.Millisecond), perEntry, applyCommands, verifyCommands)
	if perEntry > vlanVNICommandsPerEntry {
		t.Fatalf("%.1f container commands per VLANVNI entry; the manager's limit of EVPN entries per generation assumes at most %d", perEntry, vlanVNICommandsPerEntry)
	}
}
