// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// rpcReadOnly classifies every RPC the agent serves: true for an RPC that
// only reads, false for one that changes state on the switch (configuration,
// journals, ownership records, artifacts or saved configuration). An
// observe-only agent and an agent running as switchlet serve only the
// read-only RPCs. An RPC missing here is refused by both;
// TestSwitchletClassifiesEveryRPC fails until it is classified.
var rpcReadOnly = map[string]bool{
	pb.SwitchAgentService_GetDeviceInfo_FullMethodName:           true,
	pb.SwitchAgentService_ListInterfaces_FullMethodName:          true,
	pb.SwitchAgentService_GetInterface_FullMethodName:            true,
	pb.SwitchAgentService_GetInterfaceNeighbor_FullMethodName:    true,
	pb.SwitchAgentService_ListPorts_FullMethodName:               true,
	pb.SwitchAgentService_GetVLAN_FullMethodName:                 true,
	pb.SwitchAgentService_GetVLANAuthority_FullMethodName:        true,
	pb.SwitchAgentService_GetPortBreakout_FullMethodName:         true,
	pb.SwitchAgentService_GetNetworkResource_FullMethodName:      true,
	pb.SwitchAgentService_SetInterfaceAdminStatus_FullMethodName: false,
	pb.SwitchAgentService_SetInterfaceAliasName_FullMethodName:   false,
	pb.SwitchAgentService_SaveConfig_FullMethodName:              false,
	pb.SwitchAgentService_EnsureVLAN_FullMethodName:              false,
	pb.SwitchAgentService_ReconcileVLANAuthority_FullMethodName:  false,
	pb.SwitchAgentService_ReleaseVLANAuthority_FullMethodName:    false,
	pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName:   false,
	pb.SwitchAgentService_EnsureNetworkResource_FullMethodName:   false,
	pb.SwitchAgentService_RecoverNetworkResource_FullMethodName:  false,
	pb.SwitchAgentService_ApplySwitchConfig_FullMethodName:       false,
	pb.ArtifactService_GetCapabilities_FullMethodName:            true,
	pb.ArtifactService_Observe_FullMethodName:                    true,
	pb.ArtifactService_PrepareContent_FullMethodName:             false,
	pb.ArtifactService_UploadContent_FullMethodName:              false,
	pb.ArtifactService_Bootstrap_FullMethodName:                  false,
	pb.ArtifactService_Stage_FullMethodName:                      false,
	pb.ArtifactService_Confirm_FullMethodName:                    false,
	hp.HostService_Get_FullMethodName:                            true,
	hp.HostService_Ensure_FullMethodName:                         false,
	hp.HostService_Confirm_FullMethodName:                        false,
}

// switchletRefusal is the status with which a switchlet refuses method.
func switchletRefusal(method string) error {
	return grpcstatus.Errorf(codes.FailedPrecondition, "%s (--switchlet) and takes its configuration only from kube-apiserver: %s changes state on the switch and is refused. "+
		"To deliver this switch through its switchlet, set spec.configDelivery: Switchlet on the Switch and run the manager with --enable-switchlet-delivery; to deliver it by push, run the agent without --switchlet",
		agenterrors.SwitchletRefusalMessage, method)
}

// switchletGuard serves only read-only RPCs while the agent runs as
// switchlet. Every other RPC, also one not classified in rpcReadOnly, is
// refused before any write gate or handler runs, so that a manager that
// still delivers this switch by push writes nothing next to the switchlet
// and leaves no push-delivery record on the switch. The switchlet's own
// generations do not pass through the gRPC server.
func switchletGuard(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if !rpcReadOnly[info.FullMethod] {
		return nil, switchletRefusal(info.FullMethod)
	}
	return handler(ctx, req)
}

// switchletStreamGuard refuses every streaming RPC while the agent runs as
// switchlet. The agent serves none.
func switchletStreamGuard(_ any, _ grpc.ServerStream, info *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
	return switchletRefusal(info.FullMethod)
}
