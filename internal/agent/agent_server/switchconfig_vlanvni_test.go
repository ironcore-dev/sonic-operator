// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// vlanVNIBatchBackend writes VLANs and VLANVNI entries in batches and
// records every write in order.
type vlanVNIBatchBackend struct {
	vlanBatchBackend
}

func (b *vlanVNIBatchBackend) NetworkVLANVNIs(_ context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
	results, statuses := make([]*agent.NetworkResult, len(requests)), make([]*agent.Status, len(requests))
	var owners []string
	for i, r := range requests {
		owners = append(owners, r.OwnerID)
		results[i] = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, Message: r.OwnerID}
	}
	if write {
		b.ensured = append(b.ensured, "vni:"+strings.Join(owners, "+"))
	}
	return results, statuses
}

// A generation is written in its entry order: each run of VLANs and each
// run of VLANVNI entries together, where the run starts. An entry of
// another kind between two VLANVNI entries ends the run, because the later
// one may depend on it.
func TestApplySwitchConfigWritesVLANVNIRunsInOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entries [][2]string
		want    []string
	}{
		{"compile order", [][2]string{{"VXLANTunnel", "t"}, {"VLAN", "v1"}, {"VLAN", "v2"}, {"VLANVNI", "n1"}, {"VLANVNI", "n2"}, {"EVPN", "e"}},
			[]string{"t", "v1+v2", "vni:n1+n2", "e"}},
		{"interleaved", [][2]string{{"VLAN", "v1"}, {"VLANVNI", "n1"}, {"VLAN", "v2"}, {"VXLANTunnel", "t"}, {"VLANVNI", "n2"}, {"VLANVNI", "n3"}},
			[]string{"v1", "vni:n1", "v2", "t", "vni:n2+n3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &vlanVNIBatchBackend{}
			request := switchConfigRequest(tc.entries...)
			out := NewProxyServer(b).(*proxyServer).dispatchSwitchConfig(txn.Within(t.Context()), request)
			if !slices.Equal(b.ensured, tc.want) {
				t.Fatalf("writes %v, want %v", b.ensured, tc.want)
			}
			for i, r := range out.GetResults() {
				if r.GetStatus().GetCode() != 0 || r.GetSource() != request.GetEntries()[i].GetSource() {
					t.Fatalf("result %d: %+v", i, r)
				}
				if kind := request.GetEntries()[i].GetNetwork().GetKind(); (kind == "VLAN" || kind == "VLANVNI") && r.GetNetwork().GetMessage() != request.GetEntries()[i].GetNetwork().GetOwnerId() {
					t.Fatalf("the result of %s is the one of %q", r.GetSource(), r.GetNetwork().GetMessage())
				}
			}
		})
	}
}

// Outside a transaction a VLANVNI entry is written one at a time, with its
// own pending journal record; it is still observed together.
func TestApplySwitchConfigWritesVLANVNIAloneOutsideTransaction(t *testing.T) {
	t.Parallel()
	b := &vlanVNIBatchBackend{}
	s := NewProxyServer(b).(*proxyServer)
	request := switchConfigRequest([2]string{"VLANVNI", "n1"}, [2]string{"VLANVNI", "n2"})
	s.dispatchSwitchConfig(t.Context(), request)
	if want := []string{"n1", "n2"}; !slices.Equal(b.ensured, want) {
		t.Fatalf("writes %v, want %v", b.ensured, want)
	}
	verified, err := s.verifySwitchConfig(t.Context(), request)
	if err != nil || verified.GetResults()[1].GetNetwork().GetMessage() != "n2" {
		t.Fatalf("verify: %+v %v", verified, err)
	}
}

// A refused VLANVNI entry is left out of its run, which is still written
// together; whether it is refused is asked when the run is written, after
// the entries before it.
func TestApplySwitchConfigLeavesRefusedVLANVNIsOut(t *testing.T) {
	t.Parallel()
	b := &vlanVNIBatchBackend{}
	request := switchConfigRequest([2]string{"VLAN", "v1"}, [2]string{"VLANVNI", "n1"}, [2]string{"VLANVNI", "n2"}, [2]string{"VLANVNI", "n3"})
	request.Ownership = &pb.SwitchConfigOwnership{Observed: []*pb.SwitchConfigObservedTable{{Table: "VLAN_MEMBER", Keys: []string{"n2"}}}}
	out := NewProxyServer(b).(*proxyServer).dispatchSwitchConfig(txn.Within(t.Context()), request)
	if want := []string{"v1", "vni:n1+n3"}; !slices.Equal(b.ensured, want) {
		t.Fatalf("writes %v, want %v", b.ensured, want)
	}
	if out.GetResults()[2].GetReason() != agent.EntryReasonObserved || out.GetResults()[3].GetNetwork().GetMessage() != "n3" {
		t.Fatalf("results: %+v", out.GetResults())
	}
}

// cancellingVNIBackend ends the generation's context while it writes a
// VLANVNI run.
type cancellingVNIBackend struct {
	vlanVNIBatchBackend
	cancel context.CancelFunc
}

func (b *cancellingVNIBackend) NetworkVLANVNIs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
	defer b.cancel()
	return b.vlanVNIBatchBackend.NetworkVLANVNIs(ctx, requests, write)
}

// The members of a run that was written before the generation was
// interrupted are reported with the run's results, not as not attempted;
// only the entries after the run were not attempted.
func TestApplySwitchConfigReportsWrittenRunAfterInterruption(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(txn.Within(t.Context()))
	defer cancel()
	b := &cancellingVNIBackend{cancel: cancel}
	request := switchConfigRequest([2]string{"VLANVNI", "n1"}, [2]string{"VLANVNI", "n2"}, [2]string{"VLANVNI", "n3"}, [2]string{"EVPN", "e"})
	out := NewProxyServer(b).(*proxyServer).dispatchSwitchConfig(ctx, request)
	if want := []string{"vni:n1+n2+n3"}; !slices.Equal(b.ensured, want) {
		t.Fatalf("writes %v, want %v", b.ensured, want)
	}
	for i, r := range out.GetResults()[:3] {
		if !r.GetAttempted() || r.GetStatus().GetCode() != 0 || r.GetNetwork().GetMessage() != request.GetEntries()[i].GetNetwork().GetOwnerId() {
			t.Fatalf("written entry %d reported as %+v", i, r)
		}
	}
	if last := out.GetResults()[3]; last.GetAttempted() || !strings.Contains(last.GetStatus().GetMessage(), "not attempted") {
		t.Fatalf("entry after the interruption: %+v", last)
	}
}

// An entry left out of its group when the group was handled is not written
// on its own afterwards.
func TestGenerationResourcesDoesNotWriteEntryLeftOutOfItsGroup(t *testing.T) {
	t.Parallel()
	b := &vlanVNIBatchBackend{}
	s := NewProxyServer(b).(*proxyServer)
	request := switchConfigRequest([2]string{"VLANVNI", "n1"}, [2]string{"VLANVNI", "n2"})
	resource, handled := s.generationResources(txn.Within(t.Context()), request, "ensure", generationGroups(request), func(i int) bool { return i != 1 })
	if response, err := resource(0); err != nil || response.GetStatus().GetCode() != 0 {
		t.Fatalf("n1: %+v %v", response, err)
	}
	response, err := resource(1)
	if err != nil || response.GetStatus().GetCode() == 0 || !strings.Contains(response.GetStatus().GetMessage(), "left out of its group") {
		t.Fatalf("n2: %+v %v", response, err)
	}
	if want := []string{"vni:n1"}; !slices.Equal(b.ensured, want) {
		t.Fatalf("writes %v, want %v", b.ensured, want)
	}
	if !handled(0) || handled(1) {
		t.Fatalf("handled: %v %v", handled(0), handled(1))
	}
}
