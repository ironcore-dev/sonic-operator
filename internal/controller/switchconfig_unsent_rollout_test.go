// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// z is released with revision New; the compiler writes it; the only delivery
// round of it cannot connect to the agent, so nothing left the manager and
// attemptedGeneration is not raised. Then z's inputs change and Newer is
// held. The rollout reads New as never sent and does not pause the fabric
// rollout with Superseded, which would need a manual resume.
func TestSwitchConfigConnectFailureOnlyGenerationNeedsNoManualResume(t *testing.T) {
	t.Parallel()
	d, a, c, sources, result, _ := deliveryRefusalFixture(t)
	a.err = nil
	newRound := failSendConnect(d, a)
	report := deliverUntilSendOrNotSent(t, newRound, d, a, c, sources, result)
	if !report.nothingSent || len(a.deliveries) != 0 {
		t.Fatalf("setup: want a round that never connected, deliveries %d, report %+v", len(a.deliveries), report)
	}
	sent := switchConfigSent(getLeafConfig(t, c))
	if sent {
		t.Fatalf("a round that never connected recorded the generation as attempted: %+v", getLeafConfig(t, c).Status)
	}

	f := newStepFixture(t, api.FabricRollout{BatchSize: 1})
	f.converged("z", nil)
	f.converged("c", nil)
	f.written("z", "New", sent)
	f.pending("z", "Newer")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, ObservedResume: "r", BatchNumber: 1,
		Batch: []api.FabricRolloutRelease{{Switch: "z", Revision: unitRevision("New")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	st := f.step(prev)
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("nothing of New ever reached z (connect failed, switchConfigSent=%t), yet the rollout paused %s: %s", sent, st.Reason, st.Message)
	}
}
