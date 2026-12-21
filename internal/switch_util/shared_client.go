// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentCli "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
)

// Shared clients are for the observation-only Switch and SwitchInterface
// reconcilers, which otherwise opened a new mTLS connection on every periodic
// reconcile of every switch and port. Write, recovery and confirmation paths
// (VLAN, breakout, network, host, artifact) must keep using
// NewAgentClientFromSwitchRef: their safety checks depend on a fresh handshake.
var sharedClients = struct {
	sync.Mutex
	entries map[types.UID]*sharedClient
}{entries: map[types.UID]*sharedClient{}}

type sharedClient struct {
	fingerprint string
	client      agentCli.SwitchAgentClient
}

// borrowedClient hides Close so callers' deferred closes keep the connection.
type borrowedClient struct {
	agentCli.SwitchAgentClient
}

func (borrowedClient) Close() error { return nil }

// tlsFingerprint changes when the endpoint or any client TLS file is replaced,
// so rotated certificates are picked up without restarting the manager.
func tlsFingerprint(address string) string {
	parts := []string{address}
	for _, env := range []string{"SONIC_AGENT_TLS_CERT_FILE", "SONIC_AGENT_TLS_KEY_FILE", "SONIC_AGENT_TLS_CA_FILE", "SONIC_AGENT_TLS_SERVER_NAME"} {
		value := os.Getenv(env)
		parts = append(parts, value)
		if env == "SONIC_AGENT_TLS_SERVER_NAME" || value == "" {
			continue
		}
		if info, err := os.Stat(value); err == nil {
			parts = append(parts, fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano()))
		}
	}
	return strings.Join(parts, "|")
}

// SharedAgentClientForSwitch returns a reused client for s. Closing it is a no-op.
func SharedAgentClientForSwitch(ctx context.Context, s *networkingv1alpha1.Switch) (agentCli.SwitchAgentClient, error) {
	if DeliveredBySwitchlet(s) {
		// A switch that became a switchlet must not keep a cached
		// connection either.
		ForgetSwitch(s.UID)
		return nil, ErrSwitchlet
	}
	// A deleting Switch must not repopulate the cache after ForgetSwitch.
	if s.UID == "" || !s.DeletionTimestamp.IsZero() {
		return NewAgentClientForSwitch(ctx, s)
	}
	address, err := AgentAddress(s)
	if err != nil {
		return nil, err
	}
	// A shared connection carries the pause gate of the Switch it was
	// opened for; a change of spec.paused opens a new one, also when no
	// pause reader is set.
	fingerprint := fmt.Sprintf("%s|paused=%t", tlsFingerprint(address), s.Spec.Paused)

	sharedClients.Lock()
	defer sharedClients.Unlock()
	if entry, ok := sharedClients.entries[s.UID]; ok {
		if entry.fingerprint == fingerprint {
			return borrowedClient{entry.client}, nil
		}
		// Endpoint or credentials changed. An in-flight call on the old
		// connection fails and is retried by its reconciler.
		closeShared(entry.client)
		delete(sharedClients.entries, s.UID)
	}
	created, err := agentCli.NewDefaultSwitchAgentClient(address, 0, pauseDialOption(s))
	if err != nil {
		return nil, err
	}
	sharedClients.entries[s.UID] = &sharedClient{fingerprint: fingerprint, client: created}
	return borrowedClient{created}, nil
}

// SharedAgentClientFromSwitchRef is the shared-client counterpart of
// NewAgentClientFromSwitchRef.
func SharedAgentClientFromSwitchRef(ctx context.Context, cli client.Reader, ref *v1.LocalObjectReference, nameSpace string) (agentCli.SwitchAgentClient, error) {
	if ref == nil {
		return nil, nil
	}
	ownerSwitch := &networkingv1alpha1.Switch{}
	if err := cli.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: nameSpace}, ownerSwitch); err != nil {
		return nil, err
	}
	return SharedAgentClientForSwitch(ctx, ownerSwitch)
}

// ForgetSwitch closes and drops the shared client of a deleted Switch.
func ForgetSwitch(uid types.UID) {
	sharedClients.Lock()
	defer sharedClients.Unlock()
	if entry, ok := sharedClients.entries[uid]; ok {
		closeShared(entry.client)
		delete(sharedClients.entries, uid)
	}
}

func closeShared(c agentCli.SwitchAgentClient) {
	if closer, ok := c.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}
