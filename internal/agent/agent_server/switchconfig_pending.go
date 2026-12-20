// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"fmt"
	"log"
	"strings"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// pendingNetworkBackend lists and completes pending network journal records.
type pendingNetworkBackend interface {
	PendingNetworkRequests(context.Context) ([]agent.NetworkRequest, error)
	agent.NetworkRecoveryAgent
}

// completePendingNetwork resolves the switch's pending network journal
// records before a generation that requires the transaction engine; the
// network table group refuses to snapshot while one exists. It returns why
// the transaction may not start, or empty.
//
// A record is completed here only when this delivery authorises it (see
// pendingNetworkUnauthorised): its kind is delivered through SwitchConfig and
// the delivery carries an entry for the same object and target. The manager
// stages an entry only after every manager and resource write gate of its
// object is open, its recovery finalizer is drained and its target and
// claims are checked, so completing that object's recorded operation needs no
// authority the manager did not give. It is the same rule as the per-kind
// Ensure, which completes the object's own pending record before anything
// else. Every other record keeps its single recovery driver: the controller's
// recovery finalizer, under the gates of recoverNetwork, or a later delivery
// that carries the object.
//
// Each record is completed with its own recorded request through
// RecoverNetworkResource, which only finishes the journaled operation: it
// never applies new desired state, deletes configuration or releases
// ownership. When any record stays pending the transaction is not started
// and the returned message names each record and why it stays.
func (s *proxyServer) completePendingNetwork(ctx context.Context, request *pb.ApplySwitchConfigRequest) string {
	b, ok := s.SwitchAgent.(pendingNetworkBackend)
	if !ok {
		return ""
	}
	pending, err := b.PendingNetworkRequests(ctx)
	if err != nil {
		return fmt.Sprintf("list pending network operations: %v; nothing was written", err)
	}
	var left []string
	for i := range pending {
		r := &pending[i]
		if why := s.pendingNetworkUnauthorised(request, r); why != "" {
			left = append(left, fmt.Sprintf("%s/%s: %s", r.Kind, r.OwnerID, why))
			continue
		}
		if _, st := b.RecoverNetworkResource(ctx, r); st != nil && st.Code != 0 {
			left = append(left, fmt.Sprintf("%s/%s: completing its recorded operation failed: %s", r.Kind, r.OwnerID, st.Message))
			continue
		}
		log.Printf("completed pending network operation %s/%s before the transaction", r.Kind, r.OwnerID)
	}
	if len(left) == 0 {
		return ""
	}
	return fmt.Sprintf("pending network operations block the transaction; nothing was written: %s", strings.Join(left, "; "))
}

// pendingNetworkUnauthorised returns why this delivery may not complete the
// pending record r, or empty when it may.
func (s *proxyServer) pendingNetworkUnauthorised(request *pb.ApplySwitchConfigRequest, r *agent.NetworkRequest) string {
	if !agent.SwitchConfigDeliveredKind(r.Kind) {
		return "its kind is not delivered through SwitchConfig; the controller's recovery of the object completes it"
	}
	if !s.writes.AllowsNetworkKind(r.Kind) {
		return fmt.Sprintf("its kind is outside the local write ceiling (%s)", s.writes)
	}
	for _, e := range request.GetEntries() {
		n := e.GetNetwork()
		if n != nil && sonic.SameNetworkTarget(r, &agent.NetworkRequest{Kind: n.GetKind(), OwnerID: n.GetOwnerId(), Spec: n.GetSpecJson()}) {
			return ""
		}
	}
	return "this delivery does not carry its object for the same target, so the manager did not authorise completing it; the object's recovery finalizer or a delivery that carries the object completes it"
}

// switchConfigOperationPending is the response to a delivery that a pending
// network operation blocks: nothing was attempted.
func switchConfigOperationPending(request *pb.ApplySwitchConfigRequest, message string) *pb.ApplySwitchConfigResponse {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: agenterrors.NETWORK_OPERATION_PENDING, Message: message}, Generation: request.GetGeneration()}
	for _, entry := range request.GetEntries() {
		out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Status: &pb.Status{Code: agenterrors.NETWORK_OPERATION_PENDING, Message: "not attempted: " + message}})
	}
	return out
}
