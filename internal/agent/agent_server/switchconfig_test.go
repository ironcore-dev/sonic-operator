// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"encoding/json"
	"testing"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// switchConfigBackend records Ensure calls and fails the configured owner.
type switchConfigBackend struct {
	switchAgent.SwitchAgent
	ensured []string
	failOwn string
}

func (b *switchConfigBackend) GetNetworkResource(context.Context, *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	return &agent.NetworkResult{}, nil
}

func (b *switchConfigBackend) EnsureNetworkResource(_ context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, *agent.Status) {
	b.ensured = append(b.ensured, r.OwnerID)
	if r.OwnerID == b.failOwn {
		return &agent.NetworkResult{Message: "conflict"}, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, "network identity owned by a different UID or kind")
	}
	return &agent.NetworkResult{Exists: true, ConfigurationVerified: true, PersistenceVerified: true, Observed: json.RawMessage(`{}`)}, nil
}

func switchConfigRequest(entries ...[2]string) *pb.ApplySwitchConfigRequest {
	r := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc-uid", Generation: 3}
	for _, e := range entries {
		r.Entries = append(r.Entries, &pb.SwitchConfigEntry{Source: e[0] + "/" + e[1], Network: &pb.NetworkRequest{Kind: e[0], OwnerId: e[1], SpecJson: []byte(`{"name":"Vrf` + e[1] + `"}`)}})
	}
	return r
}

// A failing entry does not hold back the entries after it: each is applied
// independently, as on the per-kind write path.
func TestApplySwitchConfigDispatchesInOrderAndIsolatesFailures(t *testing.T) {
	t.Parallel()
	b := &switchConfigBackend{failOwn: "b"}
	s := NewProxyServer(b)
	out, err := s.ApplySwitchConfig(t.Context(), switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"}, [2]string{"VRF", "c"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ensured) != 3 || b.ensured[0] != "a" || b.ensured[1] != "b" || b.ensured[2] != "c" {
		t.Fatalf("dispatch order: %v", b.ensured)
	}
	if out.GetGeneration() != 3 || out.GetStatus().GetCode() != agenterrors.ALREADY_EXISTS || len(out.GetResults()) != 3 {
		t.Fatalf("response: %+v", out)
	}
	if r := out.GetResults()[0]; !r.GetAttempted() || r.GetStatus().GetCode() != 0 || !r.GetNetwork().GetConfigurationVerified() {
		t.Fatalf("first entry: %+v", r)
	}
	if r := out.GetResults()[1]; !r.GetAttempted() || r.GetStatus().GetCode() != agenterrors.ALREADY_EXISTS || r.GetNetwork() == nil {
		t.Fatalf("failed entry must keep its evidence: %+v", r)
	}
	if r := out.GetResults()[2]; !r.GetAttempted() || r.GetStatus().GetCode() != 0 || !r.GetNetwork().GetConfigurationVerified() {
		t.Fatalf("entry after a failure must still be applied: %+v", r)
	}
}

// A cancelled request dispatches nothing more and reports the rest as not
// attempted.
func TestApplySwitchConfigStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	b := &switchConfigBackend{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := NewProxyServer(b).ApplySwitchConfig(ctx, switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "b"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ensured) != 0 || out.GetStatus().GetCode() == 0 {
		t.Fatalf("cancelled request dispatched %v, status %+v", b.ensured, out.GetStatus())
	}
	for _, r := range out.GetResults() {
		if r.GetAttempted() || r.GetStatus().GetCode() == 0 {
			t.Fatalf("entry of a cancelled request: %+v", r)
		}
	}
}

func TestApplySwitchConfigRejectsInvalidGenerationsBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	for name, request := range map[string]*pb.ApplySwitchConfigRequest{
		"no generation":    {SwitchConfigUid: "sc", Entries: switchConfigRequest([2]string{"VRF", "a"}).Entries},
		"no uid":           {Generation: 1, Entries: switchConfigRequest([2]string{"VRF", "a"}).Entries},
		"duplicate source": switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", "a"}),
		"unknown kind":     switchConfigRequest([2]string{"VRF", "a"}, [2]string{"Unknown", "b"}),
		"missing owner":    switchConfigRequest([2]string{"VRF", "a"}, [2]string{"VRF", ""}),
		"missing request":  {SwitchConfigUid: "sc", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "VRF/a"}}},
	} {
		t.Run(name, func(t *testing.T) {
			b := &switchConfigBackend{}
			_, err := NewProxyServer(b).ApplySwitchConfig(t.Context(), request)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("want InvalidArgument, got %v", err)
			}
			if len(b.ensured) != 0 {
				t.Fatalf("invalid generation dispatched %v", b.ensured)
			}
		})
	}
}

func TestWriteGateAppliesPerKindGatesToEverySwitchConfigEntry(t *testing.T) {
	t.Parallel()
	type gates struct{ readOnly, network, migration, traffic, redundancy bool }
	all := gates{network: true, migration: true, traffic: true, redundancy: true}
	for _, tc := range []struct {
		name    string
		gates   gates
		kinds   []string
		allowed bool
	}{
		{"all allowed", all, []string{"VRF", "ACLPolicy", "VLANVNI"}, true},
		{"read-only", gates{readOnly: true, network: true, migration: true, traffic: true, redundancy: true}, []string{"VRF"}, false},
		{"network disabled", gates{traffic: true, redundancy: true}, []string{"VRF"}, false},
		{"traffic entry without traffic gate", gates{network: true, redundancy: true}, []string{"VRF", "ACLPolicy"}, false},
		{"redundancy entry without redundancy gate", gates{network: true, traffic: true}, []string{"VRF", "VLANVNI"}, false},
		{"migration entry without migration gate", gates{network: true, traffic: true, redundancy: true}, []string{"FRRMigration"}, false},
		{"plain network kinds", gates{network: true}, []string{"VRF", "BGPPeer"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "sc", Generation: 1}
			for i, k := range tc.kinds {
				request.Entries = append(request.Entries, &pb.SwitchConfigEntry{Source: k + "/x", Network: &pb.NetworkRequest{Kind: k, OwnerId: string(rune('a' + i))}})
			}
			called := false
			gate := writeGateInterceptor(tc.gates.readOnly, false, false, tc.gates.network, tc.gates.migration, tc.gates.traffic, tc.gates.redundancy)
			_, err := gate(t.Context(), request, &grpc.UnaryServerInfo{FullMethod: pb.SwitchAgentService_ApplySwitchConfig_FullMethodName}, func(context.Context, any) (any, error) {
				called = true
				return nil, nil
			})
			if tc.allowed != (err == nil) || called != tc.allowed {
				t.Fatalf("allowed=%v err=%v called=%v", tc.allowed, err, called)
			}
			if !tc.allowed && status.Code(err) != codes.PermissionDenied {
				t.Fatalf("want PermissionDenied, got %v", err)
			}
		})
	}
}

func TestWriteGateKeepsSingleNetworkGates(t *testing.T) {
	t.Parallel()
	gate := writeGateInterceptor(false, false, false, true, false, false, false)
	for kind, allowed := range map[string]bool{"VRF": true, "ACLPolicy": false, "MLAG": false, "FRRMigration": false} {
		for _, method := range []string{pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, pb.SwitchAgentService_RecoverNetworkResource_FullMethodName} {
			_, err := gate(t.Context(), &pb.NetworkRequest{Kind: kind}, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) { return nil, nil })
			if allowed != (err == nil) {
				t.Fatalf("%s %s: allowed=%v err=%v", method, kind, allowed, err)
			}
		}
	}
}

func TestReadOnlyRejectsSwitchConfigDelivery(t *testing.T) {
	t.Parallel()
	_, err := readOnlyInterceptor(t.Context(), switchConfigRequest([2]string{"VRF", "a"}), &grpc.UnaryServerInfo{FullMethod: pb.SwitchAgentService_ApplySwitchConfig_FullMethodName}, func(context.Context, any) (any, error) {
		t.Fatal("handler called in read-only mode")
		return nil, nil
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
}
