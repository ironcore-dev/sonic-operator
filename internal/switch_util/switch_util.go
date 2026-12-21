// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentCli "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
)

// AgentAddress returns the gRPC target for a Switch. An empty host and port
// select the client default. net.JoinHostPort brackets IPv6 literals.
func AgentAddress(s *networkingv1alpha1.Switch) (string, error) {
	host, port := s.Spec.Management.Host, s.Spec.Management.Port
	if host == "" && port == "" {
		return "", nil
	}
	if host == "" || port == "" {
		return "", fmt.Errorf("switch %q management endpoint requires both host and port", s.Name)
	}
	return net.JoinHostPort(host, port), nil
}

// ErrSwitchlet is returned instead of an agent client for a Switch in
// ConfigDelivery Switchlet while the manager runs with
// --enable-switchlet-delivery: the manager never dials such a switch.
var ErrSwitchlet = errors.New("the switch receives its configuration as a switchlet (spec.configDelivery: Switchlet); the manager opens no connection to it")

// switchletDelivery is the manager flag --enable-switchlet-delivery.
var switchletDelivery atomic.Bool

// EnableSwitchletDelivery sets whether the manager honours
// spec.configDelivery: Switchlet. Off (the default), every Switch is
// delivered by push as before, whatever the field says.
func EnableSwitchletDelivery(on bool) { switchletDelivery.Store(on) }

// SwitchletDeliveryEnabled reports whether the manager honours
// spec.configDelivery: Switchlet.
func SwitchletDeliveryEnabled() bool { return switchletDelivery.Load() }

// DeliveredBySwitchlet reports whether the manager treats s as a switchlet:
// it asks for it in spec.configDelivery and the manager runs with
// --enable-switchlet-delivery. The manager then never dials s, skips its
// SwitchConfig delivery and mirrors the status the switchlet writes.
func DeliveredBySwitchlet(s *networkingv1alpha1.Switch) bool {
	return switchletDelivery.Load() && s.UsesSwitchlet()
}

func NewAgentClientForSwitch(ctx context.Context, s *networkingv1alpha1.Switch) (agentCli.SwitchAgentClient, error) {
	if DeliveredBySwitchlet(s) {
		return nil, ErrSwitchlet
	}
	address, err := AgentAddress(s)
	if err != nil {
		return nil, err
	}
	// Every connection the manager opens carries the pause gate: while
	// spec.paused is set, no call that can start a change leaves the manager.
	return agentCli.NewDefaultSwitchAgentClient(address, 0, pauseDialOption(s))
}

func NewAgentClientFromSwitchRef(ctx context.Context, cli client.Reader, ref *v1.LocalObjectReference, nameSpace string) (agentCli.SwitchAgentClient, error) {
	if ref == nil {
		return nil, nil
	}

	ownerSwitch := &networkingv1alpha1.Switch{}
	err := cli.Get(ctx, types.NamespacedName{
		Name:      ref.Name,
		Namespace: nameSpace,
	}, ownerSwitch)

	if err != nil {
		return nil, err
	}

	return NewAgentClientForSwitch(ctx, ownerSwitch)
}
