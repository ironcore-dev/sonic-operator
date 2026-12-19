// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// switchConfigDeliveryFromProto converts the wire request. It does not
// validate; ValidateSwitchConfigDelivery does.
func switchConfigDeliveryFromProto(request *pb.ApplySwitchConfigRequest) *agent.SwitchConfigDelivery {
	d := &agent.SwitchConfigDelivery{SwitchConfigUID: request.GetSwitchConfigUid(), Generation: request.GetGeneration(), Ownership: client.SwitchConfigOwnershipFromProto(request.GetOwnership()), RequireTransaction: request.GetRequireTransaction(), ConfirmOnly: request.GetConfirmOnly()}
	for _, e := range request.GetEntries() {
		entry := agent.SwitchConfigEntry{Source: e.GetSource()}
		if n := e.GetNetwork(); n != nil {
			entry.Network = &agent.NetworkRequest{Kind: n.GetKind(), OwnerID: n.GetOwnerId(), Spec: n.GetSpecJson()}
		}
		d.Entries = append(d.Entries, entry)
	}
	return d
}

// ApplySwitchConfig applies one SwitchConfig generation. Every entry goes
// through the same handler, backend and journal as EnsureNetworkResource; the
// write gates of each entry's kind are enforced by the interceptor before
// this handler runs. Entries are dispatched in order, and each is applied
// independently of the others' results, as on the per-kind write path: one
// entry that keeps failing does not hold back the rest of the generation. An
// entry that depends on one that failed fails in its own backend checks.
// Only a cancelled request stops dispatching; the remaining entries are then
// reported as not attempted. The response status names the first failure.
func (s *proxyServer) ApplySwitchConfig(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, error) {
	if s.switchlet && !isLocalApply(ctx) {
		return nil, status.Error(codes.FailedPrecondition, errSwitchletDelivery.Error())
	}
	if request == nil {
		return nil, status.Error(codes.InvalidArgument, "switch config request required")
	}
	if err := agent.ValidateSwitchConfigDelivery(switchConfigDeliveryFromProto(request)); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.transactions != nil {
		// A latched generation is answered ROLLED_BACK by the engine before
		// anything else: no pending record is completed for it, and the
		// manager learns the rollback even while a record is pending.
		latched, err := s.transactions.Latched(ctx, txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration()})
		if err != nil {
			out := switchConfigNotAttempted(request, "transaction: "+err.Error())
			out.Transactional, out.ConfirmOnlySupported = true, true
			return out, nil
		}
		// A confirm-only request writes nothing but the confirmation, so
		// it completes no pending record either.
		if request.GetRequireTransaction() && latched == nil && !request.GetConfirmOnly() {
			if message := s.completePendingNetwork(ctx, request); message != "" {
				out := switchConfigOperationPending(request, message)
				out.Transactional, out.ConfirmOnlySupported = true, true
				return out, nil
			}
		}
		out := s.applySwitchConfigTransaction(ctx, request)
		out.Transactional, out.ConfirmOnlySupported = true, true
		return out, nil
	}
	if request.GetRequireTransaction() {
		// The manager no longer drives recovery of these entries; without
		// the engine nothing would complete or roll back a half-applied
		// generation.
		message := "the manager requires the transaction engine for SwitchConfig generations; start the agent with --switchconfig-transactions"
		out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: agenterrors.TRANSACTION_REQUIRED, Message: message}, Generation: request.GetGeneration()}
		for _, entry := range request.GetEntries() {
			out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Status: &pb.Status{Code: agenterrors.TRANSACTION_REQUIRED, Message: "not attempted: " + message}})
		}
		return out, nil
	}
	if request.GetConfirmOnly() {
		// Without the engine no transaction is ever in flight.
		return switchConfigNotInFlight(request, "the agent runs without --switchconfig-transactions, so no transaction is in flight to confirm"), nil
	}
	return s.dispatchSwitchConfig(ctx, request), nil
}

// dispatchSwitchConfig dispatches every entry of a validated request.
func (s *proxyServer) dispatchSwitchConfig(ctx context.Context, request *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	out, _ := s.dispatchSwitchConfigTimed(ctx, request)
	return out
}

// dispatchSwitchConfigTimed is dispatchSwitchConfig that also returns how
// long the backend took for each entry, in request order (zero for an entry
// it was not called for).
func (s *proxyServer) dispatchSwitchConfigTimed(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, []time.Duration) {
	took := make([]time.Duration, len(request.GetEntries()))
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: request.GetGeneration()}
	var failure, interrupted *pb.Status
	failures := 0
	type refusal struct{ reason, message string }
	refused := map[int]refusal{}
	refuse := func(i int) refusal {
		r, known := refused[i]
		if !known {
			r.reason, r.message = s.ownershipRefusal(ctx, request.GetOwnership(), request.GetEntries()[i].GetNetwork())
			refused[i] = r
		}
		return r
	}
	// A refused VLAN is not written with the others.
	vlans := slices.DeleteFunc(vlanEntries(request), func(i int) bool { return refuse(i).reason != "" })
	resource := s.generationResources(ctx, request, "ensure", vlans)
	for i, entry := range request.GetEntries() {
		result := &pb.SwitchConfigEntryResult{Source: entry.GetSource()}
		out.Results = append(out.Results, result)
		if interrupted == nil {
			if err := ctx.Err(); err != nil {
				interrupted = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: fmt.Sprintf("generation interrupted before %s: %v", entry.GetSource(), err)}
			}
		}
		if interrupted != nil {
			result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: "not attempted: " + interrupted.GetMessage()}
			continue
		}
		if reason, message := refuse(i).reason, refuse(i).message; reason != "" {
			result.Attempted, result.Reason = true, reason
			result.Status = &pb.Status{Code: agenterrors.OWNERSHIP_REFUSED, Message: message}
			failures++
			if failure == nil {
				failure = &pb.Status{Code: agenterrors.OWNERSHIP_REFUSED, Message: fmt.Sprintf("%s refused: %s", entry.GetSource(), message)}
			}
			continue
		}
		result.Attempted = true
		began := time.Now()
		response, err := resource(i)
		took[i] = time.Since(began)
		switch {
		case err != nil:
			result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: err.Error()}
		case response.GetStatus() == nil:
			result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: "backend returned no status"}
		default:
			result.Status = response.GetStatus()
			result.Network = response.GetResult()
		}
		if result.Status.GetCode() != 0 || result.Network == nil {
			if result.Status.GetCode() == 0 {
				result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: "backend returned no network result"}
			}
			result.Reason = entryReason(result.Status)
			failures++
			if failure == nil {
				failure = &pb.Status{Code: result.Status.GetCode(), Message: fmt.Sprintf("%s failed: %s", entry.GetSource(), result.Status.GetMessage())}
			}
		}
	}
	switch {
	case failure != nil:
		if failures > 1 {
			failure.Message = fmt.Sprintf("%s (and %d more entries failed)", failure.GetMessage(), failures-1)
		}
		out.Status = failure
	case interrupted != nil:
		out.Status = interrupted
	}
	return out, took
}
