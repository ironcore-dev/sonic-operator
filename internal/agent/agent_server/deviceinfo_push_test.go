// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"testing"

	switchAgent "github.com/kubermatic-labs/sonic-operator/internal/agent/interface"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

type deviceBackend struct{ switchAgent.SwitchAgent }

func (deviceBackend) GetDeviceInfo(context.Context) (*agent.SwitchDevice, *agent.Status) {
	return &agent.SwitchDevice{LocalMacAddress: "aa:bb:cc:dd:ee:ff"}, nil
}

// GetDeviceInfo reports push_delivery only for an agent that serves push
// delivery; an agent that runs as switchlet leaves it unset, so that the
// manager clears a recorded refusal as switchlet only for a push agent
// (#120).
func TestGetDeviceInfoReportsPushDelivery(t *testing.T) {
	for _, switchlet := range []bool{false, true} {
		s := &proxyServer{SwitchAgent: deviceBackend{}, switchlet: switchlet}
		out, err := s.GetDeviceInfo(t.Context(), &pb.GetDeviceInfoRequest{})
		if err != nil || out.GetPushDelivery() == switchlet {
			t.Fatalf("switchlet %t: push_delivery %t, %v", switchlet, out.GetPushDelivery(), err)
		}
	}
}
