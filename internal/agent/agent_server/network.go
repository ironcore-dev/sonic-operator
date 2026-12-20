// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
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

// networkVLANVNIBackend observes or writes many VLANVNI entries at once. It
// writes only inside a transaction.
type networkVLANVNIBackend interface {
	NetworkVLANVNIs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status)
}

// kindVLANVNI is the network kind of a VLAN-to-VNI mapping.
const kindVLANVNI = "VLANVNI"

// entryGroup is a run of entries of one kind (indices into the generation)
// that the backend handles together.
type entryGroup struct {
	kind    string
	entries []int
}

// batchHandler returns the backend call that handles a group of kind
// together, or nil when the entries of kind go one at a time.
func (s *proxyServer) batchHandler(ctx context.Context, kind, operation string) func(context.Context, []*agent.NetworkRequest, bool) ([]*agent.NetworkResult, []*agent.Status) {
	switch kind {
	case kindVLAN:
		if b, ok := s.SwitchAgent.(networkVLANBackend); ok {
			return b.NetworkVLANs
		}
	case kindVLANVNI:
		// Outside a transaction a VLANVNI is written one at a time, with
		// its own pending journal record.
		if b, ok := s.SwitchAgent.(networkVLANVNIBackend); ok && (!networkWrite(operation) || txn.IsWithin(ctx)) {
			return b.NetworkVLANVNIs
		}
	}
	return nil
}

// generationResources returns a function that runs operation on the entry
// with the given index. The entries of a group are handled together when
// the first of them is asked for: one at a time, the hundreds of VLANs of an
// existing switch, or the VLANVNI entries next to them, do not fit a
// transaction's deadline. A group is a run of consecutive entries of one
// kind (see generationGroups), and its entries depend only on entries
// before the run (a VLAN on ports and LAGs, a VLANVNI on its VLAN and
// VXLANTunnel), so that keeps the order of the entries.
//
// keep, if set, leaves entries out of their group (a refused entry, which is
// not handled). It is asked when the group is handled, after every entry
// before the group: whether an entry is refused can depend on them (the
// planned keys of a VLANVNI need its VLAN).
//
// handled reports whether the entry was handled with its group already, so
// that its result is known without running anything more.
func (s *proxyServer) generationResources(ctx context.Context, request *pb.ApplySwitchConfigRequest, operation string, groups []entryGroup, keep func(int) bool) (resource func(int) (*pb.NetworkResponse, error), handled func(int) bool) {
	type batch struct {
		group    entryGroup
		handle   func(context.Context, []*agent.NetworkRequest, bool) ([]*agent.NetworkResult, []*agent.Status)
		results  []*agent.NetworkResult
		statuses []*agent.Status
		done     bool
	}
	member := map[int]*batch{}
	for _, g := range groups {
		handle := s.batchHandler(ctx, g.kind, operation)
		if handle == nil || len(g.entries) == 0 {
			continue
		}
		b := &batch{group: g, handle: handle}
		for _, i := range g.entries {
			member[i] = b
		}
	}
	handled = func(i int) bool {
		b := member[i]
		return b != nil && b.done && slices.Contains(b.group.entries, i)
	}
	resource = func(i int) (*pb.NetworkResponse, error) {
		if network := request.GetEntries()[i].GetNetwork(); agent.HostKind(network.GetKind()) {
			return s.hostResource(ctx, network, operation)
		}
		b := member[i]
		if b == nil {
			return s.networkResource(ctx, request.GetEntries()[i].GetNetwork(), operation)
		}
		if !b.done {
			if keep != nil {
				b.group.entries = slices.DeleteFunc(slices.Clone(b.group.entries), func(v int) bool { return v != i && !keep(v) })
			}
			requests := make([]*agent.NetworkRequest, 0, len(b.group.entries))
			for _, v := range b.group.entries {
				r := request.GetEntries()[v].GetNetwork()
				requests = append(requests, &agent.NetworkRequest{Kind: r.GetKind(), OwnerID: r.GetOwnerId(), Spec: r.GetSpecJson()})
			}
			b.results, b.statuses = b.handle(ctx, requests, networkWrite(operation))
			b.done = true
		}
		n := slices.Index(b.group.entries, i)
		if n < 0 {
			// Left out of its group when the group was handled (refused):
			// it is not written on its own after the others.
			return &pb.NetworkResponse{Status: &pb.Status{Code: agenterrors.SERVER_ERROR, Message: "not written: the entry was left out of its group when the group was handled"}}, nil
		}
		return networkResponse(b.results[n], b.statuses[n])
	}
	return resource, handled
}

// networkWrite reports whether operation writes (ensure) rather than
// observes.
func networkWrite(operation string) bool { return operation == "ensure" }

// batchedKinds are the kinds whose entries a backend may handle together.
var batchedKinds = []string{kindVLAN, kindVLANVNI}

// generationGroups returns the groups of entries of a generation that are
// handled together: each run of consecutive entries of a batched kind.
// Another entry between two entries of the kind ends the run, because a
// later entry may depend on it.
func generationGroups(request *pb.ApplySwitchConfigRequest) []entryGroup {
	var out []entryGroup
	run := false
	for i, entry := range request.GetEntries() {
		kind := entry.GetNetwork().GetKind()
		if !slices.Contains(batchedKinds, kind) {
			run = false
			continue
		}
		if !run || out[len(out)-1].kind != kind {
			out = append(out, entryGroup{kind: kind})
			run = true
		}
		out[len(out)-1].entries = append(out[len(out)-1].entries, i)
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
