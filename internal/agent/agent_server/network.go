// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *proxyServer) GetNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return s.networkResource(ctx, request, "get")
}

func (s *proxyServer) EnsureNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return s.networkResource(ctx, request, "ensure")
}

func (s *proxyServer) RecoverNetworkResource(ctx context.Context, request *pb.NetworkRequest) (*pb.NetworkResponse, error) {
	return s.networkResource(ctx, request, "recover")
}

func (s *proxyServer) networkResource(ctx context.Context, request *pb.NetworkRequest, operation string) (*pb.NetworkResponse, error) {
	r := &agent.NetworkRequest{Kind: request.GetKind(), OwnerID: request.GetOwnerId(), Spec: request.GetSpecJson()}
	if err := agent.ValidateNetworkRequest(r, operation != "get"); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	var result *agent.NetworkResult
	var st *agent.Status
	if operation == "recover" {
		backend, ok := s.SwitchAgent.(agent.NetworkRecoveryAgent)
		if !ok {
			return nil, status.Error(codes.Unimplemented, "backend does not support network recovery")
		}
		result, st = backend.RecoverNetworkResource(ctx, r)
	} else {
		backend, ok := s.SwitchAgent.(agent.NetworkAgent)
		if !ok {
			return nil, status.Error(codes.Unimplemented, "backend does not support network resources")
		}
		if operation == "ensure" {
			result, st = backend.EnsureNetworkResource(ctx, r)
		} else {
			result, st = backend.GetNetworkResource(ctx, r)
		}
	}
	return networkResponse(result, st)
}

func networkResponse(result *agent.NetworkResult, st *agent.Status) (*pb.NetworkResponse, error) {
	out := &pb.NetworkResponse{Status: &pb.Status{}}
	if st != nil {
		out.Status.Code, out.Status.Message = st.Code, st.Message
	}
	if result == nil {
		if out.Status.Code == 0 {
			return nil, status.Error(codes.Internal, "backend returned no network result")
		}
		return out, nil
	}
	// Keep independent verification evidence even when persistence failed.
	out.Result = &pb.NetworkResult{Exists: result.Exists, ConfigurationVerified: result.ConfigurationVerified, RuntimeVerified: result.RuntimeVerified, PersistenceVerified: result.PersistenceVerified, ObservedJson: result.Observed, Message: result.Message, BufferRepairEligible: result.BufferRepairEligible}
	return out, nil
}

// networkVLANBackend observes or writes all VLANs of a generation at once.
type networkVLANBackend interface {
	NetworkVLANs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status)
}

// generationResources returns a function that runs operation on the entry
// with the given index. The VLANs in vlans (entry indices) are handled
// together when the first of them is asked for: one at a time, the hundreds
// of VLANs of an existing switch do not fit a transaction's deadline. Every
// VLAN depends only on entries before the first one (ports and LAGs), so
// that keeps the order of the entries.
func (s *proxyServer) generationResources(ctx context.Context, request *pb.ApplySwitchConfigRequest, operation string, vlans []int) func(int) (*pb.NetworkResponse, error) {
	backend, ok := s.SwitchAgent.(networkVLANBackend)
	var results []*agent.NetworkResult
	var statuses []*agent.Status
	return func(i int) (*pb.NetworkResponse, error) {
		if network := request.GetEntries()[i].GetNetwork(); agent.HostKind(network.GetKind()) {
			return s.hostResource(ctx, network, operation)
		}
		n := slices.Index(vlans, i)
		if !ok || n < 0 {
			return s.networkResource(ctx, request.GetEntries()[i].GetNetwork(), operation)
		}
		if results == nil {
			requests := make([]*agent.NetworkRequest, 0, len(vlans))
			for _, v := range vlans {
				r := request.GetEntries()[v].GetNetwork()
				requests = append(requests, &agent.NetworkRequest{Kind: r.GetKind(), OwnerID: r.GetOwnerId(), Spec: r.GetSpecJson()})
			}
			results, statuses = backend.NetworkVLANs(ctx, requests, operation == "ensure")
		}
		return networkResponse(results[n], statuses[n])
	}
}

// vlanEntries returns the indices of the VLANs of a generation.
func vlanEntries(request *pb.ApplySwitchConfigRequest) []int {
	var out []int
	for i, entry := range request.GetEntries() {
		if entry.GetNetwork().GetKind() == kindVLAN {
			out = append(out, i)
		}
	}
	return out
}

func configureNetworkJournal(backend any, dir string, allow, readOnly bool) error {
	if dir == "" {
		if allow && !readOnly {
			return fmt.Errorf("--network-journal-dir is required when network writes are enabled")
		}
		return nil
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("--network-journal-dir must be an absolute path")
	}
	j, ok := backend.(interface{ ConfigureNetworkJournal(string) error })
	if !ok {
		return fmt.Errorf("backend does not support network journals")
	}
	return j.ConfigureNetworkJournal(dir)
}
