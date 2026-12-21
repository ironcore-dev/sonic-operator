// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrSwitchPaused matches every PausedError (errors.Is).
var ErrSwitchPaused = errors.New("switch paused")

// PausedError is the refusal of a write to a Switch with spec.paused set.
// Nothing was sent to the switch. It is also a gRPC status
// (FailedPrecondition), so code that inspects gRPC codes sees an answer,
// not a lost send.
type PausedError struct {
	// Message names the Switch, the field to clear and what still happens.
	Message string
}

func (e *PausedError) Error() string { return e.Message }

// Is makes errors.Is(err, ErrSwitchPaused) true.
func (e *PausedError) Is(target error) bool { return target == ErrSwitchPaused }

// GRPCStatus reports the refusal as FailedPrecondition.
func (e *PausedError) GRPCStatus() *status.Status {
	return status.New(codes.FailedPrecondition, e.Message)
}

// PauseMessage explains the pause of s: what it holds, what still happens
// and how to end it. It is the message of every hold the pause causes.
func PauseMessage(s *networkingv1alpha1.Switch) string {
	why := ""
	if s.Spec.PauseReason != "" {
		why = fmt.Sprintf(" (pauseReason: %q)", s.Spec.PauseReason)
	}
	return fmt.Sprintf("Switch %s is paused by spec.paused%s: the manager starts no new write to it. "+
		"A SwitchConfig generation, host transaction or artifact candidate the switch already applied is still confirmed, or rolled back by the switch at its deadline. "+
		"To resume, set spec.paused of Switch %s to false: kubectl patch switch %s --type merge -p '{\"spec\":{\"paused\":false}}'",
		s.Name, why, s.Name, s.Name)
}

// Paused returns the refusal for a write to s, or nil when s is not paused.
func Paused(s *networkingv1alpha1.Switch) error {
	if s == nil || !s.Spec.Paused {
		return nil
	}
	return &PausedError{Message: PauseMessage(s)}
}

// PausedNow reads the Switch name with reader and returns its refusal, nil
// when it is not paused or does not exist (a deleted Switch holds nothing),
// or the read error: a pause that cannot be read is a refusal too, so the
// caller writes nothing.
func PausedNow(ctx context.Context, reader client.Reader, name string) error {
	sw := &networkingv1alpha1.Switch{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read Switch %s to check spec.paused; nothing was sent: %w", name, err)
	}
	return Paused(sw)
}

// pauseReader, when set, is read on every call that can change a switch, so
// that a pause set after the connection was opened is honoured.
var pauseReader atomic.Pointer[client.Reader]

// SetPauseReader sets the uncached reader the agent connections read
// spec.paused with before a call that can change the switch. Without it
// they use the Switch the connection was opened for.
func SetPauseReader(r client.Reader) {
	if r == nil {
		pauseReader.Store(nil)
		return
	}
	pauseReader.Store(&r)
}

// pauseExempt are the agent calls that cannot start a change on the switch:
// reads, and the confirmations of a transaction the switch already applied
// and would otherwise roll back at its deadline. Every other call, also one
// added later, is refused while the switch is paused.
var pauseExempt = map[string]bool{
	pb.SwitchAgentService_GetDeviceInfo_FullMethodName:        true,
	pb.SwitchAgentService_ListInterfaces_FullMethodName:       true,
	pb.SwitchAgentService_GetInterface_FullMethodName:         true,
	pb.SwitchAgentService_GetInterfaceNeighbor_FullMethodName: true,
	pb.SwitchAgentService_ListPorts_FullMethodName:            true,
	pb.SwitchAgentService_GetVLAN_FullMethodName:              true,
	pb.SwitchAgentService_GetVLANAuthority_FullMethodName:     true,
	pb.SwitchAgentService_GetPortBreakout_FullMethodName:      true,
	pb.SwitchAgentService_GetNetworkResource_FullMethodName:   true,
	pb.ArtifactService_GetCapabilities_FullMethodName:         true,
	pb.ArtifactService_Observe_FullMethodName:                 true,
	// Confirms the candidate the switch reports AwaitingConfirmation.
	pb.ArtifactService_Confirm_FullMethodName: true,
	hp.HostService_Get_FullMethodName:         true,
	// Confirms the host transaction the switch applied; it carries the
	// switch's own transaction and challenge.
	hp.HostService_Confirm_FullMethodName: true,
}

// StartsChange reports whether the agent call method with request req can
// start a change on the switch. ApplySwitchConfig with confirm_only only
// confirms the transaction in flight that it matches and never starts one;
// the agent answers NOT_IN_FLIGHT, with nothing written, when there is none.
func StartsChange(method string, req any) bool {
	if method == pb.SwitchAgentService_ApplySwitchConfig_FullMethodName {
		r, ok := req.(*pb.ApplySwitchConfigRequest)
		return !ok || !r.GetConfirmOnly()
	}
	return !pauseExempt[method]
}

// pauseInterceptor refuses every call that can start a change on a paused
// switch before it leaves the manager. snapshot is the Switch the connection
// was opened for; the pause reader, when set, reads it again for each such
// call.
func pauseInterceptor(snapshot *networkingv1alpha1.Switch) grpc.UnaryClientInterceptor {
	name := snapshot.Name
	held := Paused(snapshot)
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if StartsChange(method, req) {
			err := held
			if r := pauseReader.Load(); r != nil && name != "" {
				err = PausedNow(ctx, *r, name)
			}
			if err != nil {
				return err
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// pauseDialOption installs pauseInterceptor on a connection to s.
func pauseDialOption(s *networkingv1alpha1.Switch) grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(pauseInterceptor(s.DeepCopy()))
}
