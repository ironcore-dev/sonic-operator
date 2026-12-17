// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"slices"
	"strings"
	"testing"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// vlanBatchBackend records what is written, in order.
type vlanBatchBackend struct {
	switchConfigBackend
}

func (b *vlanBatchBackend) NetworkVLANs(_ context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
	results, statuses := make([]*agent.NetworkResult, len(requests)), make([]*agent.Status, len(requests))
	var owners []string
	for i, r := range requests {
		owners = append(owners, r.OwnerID)
		results[i] = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, Message: r.OwnerID}
		if r.OwnerID == b.failOwn {
			results[i], statuses[i] = nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, "refused")
		}
	}
	if write {
		b.ensured = append(b.ensured, strings.Join(owners, "+"))
	}
	return results, statuses
}

func (b *vlanBatchBackend) NetworkClaims(context.Context) (map[string]bool, error) { return nil, nil }
func (b *vlanBatchBackend) DeleteNetworkClaim(context.Context, string, string) error {
	return nil
}
func (b *vlanBatchBackend) NetworkPlannedKeys(_ context.Context, r *agent.NetworkRequest) (map[string][]string, error) {
	return map[string][]string{"VLAN_MEMBER|" + r.OwnerID: {"tagging_mode"}}, nil
}

// All VLANs of a generation are written together, where the first one stands,
// and each entry gets its own result.
func TestApplySwitchConfigWritesVLANsTogether(t *testing.T) {
	t.Parallel()
	b := &vlanBatchBackend{switchConfigBackend: switchConfigBackend{failOwn: "v2"}}
	request := switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VLAN", "v1"}, [2]string{"VLAN", "v2"}, [2]string{"VLAN", "v3"}, [2]string{"VRF", "b"})
	out := vlanBatchServer(b).dispatchSwitchConfig(t.Context(), request)
	if want := []string{"a", "v1+v2+v3", "b"}; !slices.Equal(b.ensured, want) {
		t.Fatalf("writes %v, want %v", b.ensured, want)
	}
	for i, failed := range []bool{false, false, true, false, false} {
		r := out.GetResults()[i]
		if r.GetSource() != request.GetEntries()[i].GetSource() || (r.GetStatus().GetCode() != 0) != failed {
			t.Fatalf("result %d: %+v", i, r)
		}
	}
	if got := out.GetResults()[3].GetNetwork().GetMessage(); got != "v3" {
		t.Fatalf("the result of v3 is the one of %q", got)
	}
	if out.GetStatus().GetCode() != agenterrors.BAD_REQUEST || !strings.Contains(out.GetStatus().GetMessage(), "VLAN/v2") {
		t.Fatalf("generation status: %+v", out.GetStatus())
	}
	verified, err := vlanBatchServer(&vlanBatchBackend{}).verifySwitchConfig(t.Context(), switchConfigRequest([2]string{"VLAN", "v1"}, [2]string{"VLAN", "v2"}))
	if err != nil || verified.GetResults()[1].GetNetwork().GetMessage() != "v2" {
		t.Fatalf("verify: %+v %v", verified, err)
	}
}

// A VLAN that would write an observed row is left out of the common write.
func TestApplySwitchConfigLeavesRefusedVLANsOut(t *testing.T) {
	t.Parallel()
	b := &vlanBatchBackend{}
	request := switchConfigRequest([2]string{"VLAN", "v1"}, [2]string{"VLAN", "v2"})
	request.Ownership = &pb.SwitchConfigOwnership{Observed: []*pb.SwitchConfigObservedTable{{Table: "VLAN_MEMBER", Keys: []string{"v1"}}}}
	out := vlanBatchServer(b).dispatchSwitchConfig(t.Context(), request)
	if !slices.Equal(b.ensured, []string{"v2"}) {
		t.Fatalf("writes %v", b.ensured)
	}
	if out.GetResults()[0].GetReason() != agent.EntryReasonObserved || out.GetResults()[1].GetStatus().GetCode() != 0 {
		t.Fatalf("results: %+v", out.GetResults())
	}
}

func vlanBatchServer(b *vlanBatchBackend) *proxyServer { return NewProxyServer(b).(*proxyServer) }
