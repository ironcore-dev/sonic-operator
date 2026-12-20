// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// SameNetworkTarget decides which pending record a SwitchConfig entry
// authorises the agent to complete: the same kind, owner and identity.
func TestSameNetworkTarget(t *testing.T) {
	t.Parallel()
	req := func(kind, owner, spec string) *agent.NetworkRequest {
		return &agent.NetworkRequest{Kind: kind, OwnerID: owner, Spec: json.RawMessage(spec)}
	}
	record := req("VRF", "a", `{"name":"VrfA"}`)
	for _, tc := range []struct {
		name  string
		entry *agent.NetworkRequest
		same  bool
	}{
		{"same target, other mutable fields", req("VRF", "a", `{"name":"VrfA","vni":100}`), true},
		{"other target", req("VRF", "a", `{"name":"VrfB"}`), false},
		{"other owner", req("VRF", "b", `{"name":"VrfA"}`), false},
		{"other kind", req("L3Interface", "a", `{"name":"VrfA"}`), false},
		{"invalid spec", req("VRF", "a", `{"name":`), false},
		{"nil", nil, false},
	} {
		if got := SameNetworkTarget(record, tc.entry); got != tc.same {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}
