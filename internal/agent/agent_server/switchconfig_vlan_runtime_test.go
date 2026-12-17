// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

type vlanRuntimeBackend struct {
	vlanBatchBackend
	message string
}

func (b *vlanRuntimeBackend) NetworkVLANs(_ context.Context, rs []*agent.NetworkRequest, _ bool) ([]*agent.NetworkResult, []*agent.Status) {
	out := make([]*agent.NetworkResult, len(rs))
	for i := range rs {
		out[i] = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: b.message == "", Message: b.message}
	}
	return out, make([]*agent.Status, len(rs))
}

// A member that was not in effect before the generation excuses only itself.
func TestVLANRuntimeProblemsBeforeTheGeneration(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		before, after string
		ok            bool
	}{
		"same problem":                   {"a is not in effect", "a is not in effect", true},
		"one of two is left":             {"a is not in effect; b is not in effect", "b is not in effect", true},
		"a removal does not take effect": {"a is not in effect", "a is not in effect; removed member b is still in effect", false},
		"an added member":                {"a is not configured", "a is not in effect", false},
		"fine before":                    {"", "a is not in effect", false},
		"no explanation":                 {"a is not in effect", "", true}, // in effect
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &vlanRuntimeBackend{message: tt.before}
			s := NewProxyServer(b).(*proxyServer)
			r := switchConfigRequest([2]string{"VLAN", "v1"})
			base := s.observeBaseline(t.Context(), r)
			b.message = tt.after
			response, err := s.verifySwitchConfig(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			if err := requireRuntime(r, response, base); (err == nil) != tt.ok {
				t.Fatalf("requireRuntime: %v, want ok %v", err, tt.ok)
			}
		})
	}
}
