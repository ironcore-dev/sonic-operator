// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// failSendConnect makes the delivery's connect to the agent fail in the
// send, after the round's per-kind checks read the agent (staging): the
// management path is down at the moment of the send, as it is while a
// switch reloads after applying configuration. newRound resets it for the
// next round.
func failSendConnect(d *SwitchConfigDelivery, a *reportTestAgent) (newRound func()) {
	read := false
	a.onRead = func() { read = true }
	newRound = func() { read = false }
	d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		if read {
			return nil, errors.New("dial tcp 192.0.2.10:50051: connect: connection refused")
		}
		return a, nil
	}
	return newRound
}

// deliverUntilSendOrNotSent runs rounds until one sends or one fails with
// nothing sent.
func deliverUntilSendOrNotSent(t *testing.T, newRound func(), d *SwitchConfigDelivery, a *reportTestAgent, c client.Client, sources []compileSource, result compileResult) *deliveryReport {
	t.Helper()
	sent := len(a.deliveries)
	for range 5 {
		sc := getLeafConfig(t, c)
		for _, s := range sources {
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(s.Obj), s.Obj); err != nil {
				t.Fatal(err)
			}
		}
		newRound()
		report, err := d.deliver(t.Context(), sc, sources, result)
		if err != nil {
			t.Fatal(err)
		}
		if report.nothingSent || len(a.deliveries) > sent {
			return report
		}
	}
	t.Fatal("no round reached the send")
	return nil
}

// A send of generation 1 may have reached the switch, but its outcome was
// never recorded. A later round of the same generation that reaches no
// handler (a connect failure, a switchlet refusal) must not take it back:
// attemptedGeneration stays 1, or the rollout treats a generation that may
// be applying on the switch as never sent.
func TestSwitchConfigDeliveryLaterRoundKeepsASendThatMayHaveReachedTheSwitch(t *testing.T) {
	t.Parallel()
	t.Run("manager stopped between the writes, then a connect failure", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, _ := deliveryRefusalFixture(t)
		a.err = nil
		// The write before the send, then the manager stopped while the
		// push agent applied generation 1 (its outcome is lost).
		sc := getLeafConfig(t, c)
		if err := d.writeStatus(t.Context(), sc, func(st *api.SwitchConfigStatus) { recordSend(st, sc.Generation) }); err != nil {
			t.Fatal(err)
		}
		newRound := failSendConnect(d, a)
		report := deliverUntilSendOrNotSent(t, newRound, d, a, c, sources, result)
		if !report.nothingSent {
			t.Fatalf("expected a round that could not connect, got %+v", report)
		}
		if got := getLeafConfig(t, c); got.Status.AttemptedGeneration != 1 {
			t.Fatalf("a connect failure took back a push that may be applying on the switch: attemptedGeneration %d, status %+v", got.Status.AttemptedGeneration, got.Status)
		}
	})
	t.Run("final status write failed after an answered send, then a connect failure", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, failFinal := deliveryRefusalFixture(t)
		a.err = nil
		// The push agent answers generation 1 and fails the entry (it ran
		// the handler); the status write of that outcome fails.
		a.failSource = sourceID("VRF", sources[0].Obj.GetName())
		*failFinal = true
		if _, err := deliverRound(t, d, a, c, sources, result); err == nil {
			t.Fatal("the injected status write failure was not returned")
		}
		if len(a.deliveries) != 1 {
			t.Fatalf("want one answered send, got %d", len(a.deliveries))
		}
		*failFinal = false
		newRound := failSendConnect(d, a)
		report := deliverUntilSendOrNotSent(t, newRound, d, a, c, sources, result)
		if !report.nothingSent {
			t.Fatalf("expected a round that could not connect, got %+v", report)
		}
		if got := getLeafConfig(t, c); got.Status.AttemptedGeneration != 1 {
			t.Fatalf("a connect failure took back a send the agent answered: attemptedGeneration %d, status %+v", got.Status.AttemptedGeneration, got.Status)
		}
	})
	t.Run("final status write failed after an answered send, then a switchlet refusal", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, failFinal := deliveryRefusalFixture(t)
		refusal := a.err
		a.err = nil
		a.failSource = sourceID("VRF", sources[0].Obj.GetName())
		*failFinal = true
		if _, err := deliverRound(t, d, a, c, sources, result); err == nil {
			t.Fatal("the injected status write failure was not returned")
		}
		*failFinal = false
		a.err = refusal // the agent was restarted as switchlet
		report, err := deliverRound(t, d, a, c, sources, result)
		if err != nil || !report.switchletRefused {
			t.Fatalf("err %v report %+v", err, report)
		}
		if got := getLeafConfig(t, c); got.Status.AttemptedGeneration != 1 {
			t.Fatalf("a refusal took back a send a push agent answered: attemptedGeneration %d", got.Status.AttemptedGeneration)
		}
	})
}

// The delivery's attemptedGeneration after a lost push and a later connect
// failure decides how the staged rollout classifies the switch. z was
// released with revision New and its push of New may be applying; then an
// operator changed z's inputs again (Newer is held). A release whose
// generation may have reached the switch stays in the batch until the
// switch applies or rolls it back (evaluateBatch "blocked"), so that a
// rollback of New is counted as a failure, and z's MLAG peer c is not
// released meanwhile.
func TestSwitchConfigDeliveryKeptAttemptKeepsTheReleaseInItsBatch(t *testing.T) {
	t.Parallel()
	d, a, c, sources, result, _ := deliveryRefusalFixture(t)
	a.err = nil
	sc := getLeafConfig(t, c)
	if err := d.writeStatus(t.Context(), sc, func(st *api.SwitchConfigStatus) { recordSend(st, sc.Generation) }); err != nil {
		t.Fatal(err)
	}
	newRound := failSendConnect(d, a)
	deliverUntilSendOrNotSent(t, newRound, d, a, c, sources, result)
	sent := switchConfigSent(getLeafConfig(t, c))
	if !sent {
		t.Fatal("a connect failure took back the send in flight")
	}

	f := newStepFixture(t, api.FabricRollout{BatchSize: 1})
	f.converged("z", nil)
	f.converged("c", nil)
	f.mlag("z", "c")
	f.written("z", "New", sent)
	f.pending("z", "Newer")
	f.pending("c", "New")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, ObservedResume: "r", BatchNumber: 1,
		Batch: []api.FabricRolloutRelease{{Switch: "z", Revision: unitRevision("New")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	st := f.step(prev)
	if slices.Contains(releaseNames(st.Batch), "c") {
		t.Fatalf("the MLAG peer c was released while z may be applying New")
	}
	if !slices.Contains(st.Batch, api.FabricRolloutRelease{Switch: "z", Revision: unitRevision("New")}) {
		t.Fatalf("z's release of New, whose push may have reached the switch, left its batch: %+v", st.Batch)
	}
}

// switchletWritesDuringSend is an agent that refuses as switchlet, and whose
// switchlet records the generation it is applying itself (it watches its
// SwitchConfig) while the manager's send is refused.
type switchletWritesDuringSend struct {
	*reportTestAgent
	c     client.Client
	write bool
}

func (a *switchletWritesDuringSend) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	if a.write {
		a.write = false
		sc := &api.SwitchConfig{}
		if err := a.c.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
			return nil, nil, err
		}
		base := sc.DeepCopy()
		sc.Status.AttemptedGeneration = d.Generation
		if err := a.c.Status().Patch(ctx, sc, client.MergeFrom(base)); err != nil {
			return nil, nil, err
		}
	}
	return a.reportTestAgent.ApplySwitchConfigReport(ctx, d)
}

// The agent runs as switchlet while the Switch still says push. The
// switchlet starts applying generation 1 and records attemptedGeneration=1
// itself between the manager's two status writes, so the manager's final
// write conflicts. The next refused round keeps what the switchlet wrote.
func TestSwitchConfigDeliveryRefusalKeepsWhatTheSwitchletWroteBetweenTheWrites(t *testing.T) {
	t.Parallel()
	d, a, c, sources, result, _ := deliveryRefusalFixture(t)
	w := &switchletWritesDuringSend{reportTestAgent: a, c: c, write: true}
	d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return w, nil
	}
	if _, err := deliverRound(t, d, a, c, sources, result); err == nil {
		t.Fatal("expected the final status write to conflict with the switchlet's write")
	}
	if got := getLeafConfig(t, c); got.Status.AttemptedGeneration != 1 {
		t.Fatalf("setup: %+v", got.Status)
	}
	report, err := deliverRound(t, d, a, c, sources, result)
	if err != nil || !report.switchletRefused {
		t.Fatalf("err %v report %+v", err, report)
	}
	if got := getLeafConfig(t, c); got.Status.AttemptedGeneration != 1 {
		t.Fatalf("a refusal took back the attemptedGeneration the switchlet wrote: %d (status %+v)", got.Status.AttemptedGeneration, got.Status)
	}
}

// The agent client returns a non-nil result slice, empty for a delivery
// without entries, together with a SwitchConfigStatusError when the agent
// answers a non-zero generation status, and no result for a gRPC error. The
// test agent does the same, so that the tests of answered rounds reach
// confirm() and recordAnswer.
func TestReportTestAgentModelsAnsweredStatusErrors(t *testing.T) {
	t.Parallel()
	d := &agent.SwitchConfigDelivery{SwitchConfigUID: "u", Generation: 1, Ownership: &agent.SwitchConfigOwnership{}}
	a := &reportTestAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{}},
		err: &agentclient.SwitchConfigStatusError{Code: 2, Message: "delete failed"}}
	results, _, err := a.ApplySwitchConfigReport(t.Context(), d)
	if err == nil || results == nil {
		t.Fatalf("an answered ownership-only delivery with a generation status: results %#v (nil: %t), err %v", results, results == nil, err)
	}
	a.err = grpcstatus.Error(codes.Unavailable, "connection reset")
	if results, _, err := a.ApplySwitchConfigReport(t.Context(), d); err == nil || results != nil {
		t.Fatalf("a gRPC error: results %#v, err %v", results, err)
	}
}

// The round shapes of a push-delivered switch. Each healthy shape reaches
// Configured=True and stops retrying. An agent that predates
// ApplySwitchConfig (gRPC Unimplemented) applies nothing: it is reported
// with reason AgentLacksSwitchConfig, not as an unknown outcome, and never
// as applied.
func TestSwitchConfigDeliveryRoundShapes(t *testing.T) {
	t.Parallel()
	type shape struct {
		name      string
		ownership bool
		sources   bool
		setup     func(d *SwitchConfigDelivery, a *reportTestAgent)
		rounds    int
		// reason is the Configured reason of a shape that is not applied.
		reason string
	}
	for _, tc := range []shape{
		{name: "entries, ownership off", sources: true, rounds: 3},
		{name: "entries, ownership on", ownership: true, sources: true, rounds: 3},
		{name: "no entries, ownership off", rounds: 2},
		{name: "no entries, ownership on (ownership-only)", ownership: true, rounds: 2},
		{name: "no entries, ownership on, observe-only manager", ownership: true, rounds: 2, setup: func(d *SwitchConfigDelivery, _ *reportTestAgent) { d.Network.ObserveOnly = true }},
		{name: "no entries, ownership on, agent predates ApplySwitchConfig (Unimplemented)", ownership: true, rounds: 3, reason: appliedReasonAgentUnsupported, setup: func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = grpcstatus.Error(codes.Unimplemented, "unknown method ApplySwitchConfig")
		}},
		{name: "entries, agent predates ApplySwitchConfig (Unimplemented)", sources: true, rounds: 3, reason: appliedReasonAgentUnsupported, setup: func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = grpcstatus.Error(codes.Unimplemented, "unknown method ApplySwitchConfig")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, a, c, sources, result, _ := deliveryRefusalFixture(t)
			a.err = nil
			d.Ownership = tc.ownership
			if !tc.sources {
				sources, result = nil, compileResult{Outcomes: map[string]compileOutcome{}}
			}
			if tc.setup != nil {
				tc.setup(d, a)
			}
			var report *deliveryReport
			for range tc.rounds {
				for _, s := range sources {
					_ = c.Get(t.Context(), client.ObjectKeyFromObject(s.Obj), s.Obj)
				}
				var err error
				if report, err = d.deliver(t.Context(), getLeafConfig(t, c), sources, result); err != nil {
					t.Fatal(err)
				}
			}
			sc := getLeafConfig(t, c)
			cond := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
			retry := d.retryAfter("leaf", sc.Generation, report.settled(), report.switchletRefused)
			if tc.reason == "" {
				if !report.settled() || sc.Status.AppliedGeneration != sc.Generation || retry != 0 {
					t.Fatalf("a healthy round shape is not applied after %d rounds: sends %d, status %+v, retry %s", tc.rounds, len(a.deliveries), sc.Status, retry)
				}
				return
			}
			expectNotApplied(t, report, sc, tc.reason)
			if retry == 0 || !strings.Contains(cond.Message, "Upgrade the agent") {
				t.Fatalf("retry %s, Configured %+v", retry, cond)
			}
		})
	}
}

// A generation applied and its ownership accepted in an earlier manager
// process (recorded in status.ownershipAcceptedGeneration). After a manager
// restart (no memory of the accepted ownership) the delivery sends the
// ownership again; that resend gets no answer (no connection, or no response
// at the transport level). The generation stays applied and healthy, the
// failure is named in the conditions' message, and the resend is retried
// until the switch answers.
func TestSwitchConfigDeliveryRestartResendFailureKeepsAnAppliedGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(d *SwitchConfigDelivery, a *reportTestAgent)
	}{
		{"unknown outcome", func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = grpcstatus.Error(codes.Unavailable, "connection reset")
		}},
		{"no connection", func(d *SwitchConfigDelivery, _ *reportTestAgent) {
			d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return nil, errors.New("dial tcp 192.0.2.10:50051: connect: connection refused")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			a.err = nil
			d.Ownership = true
			none := compileResult{Outcomes: map[string]compileOutcome{}}
			if report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, none); err != nil || !report.settled() {
				t.Fatalf("setup: err %v report %+v", err, report)
			}
			// Manager restart: a new delivery with no memory.
			d2 := &SwitchConfigDelivery{ConfirmInterval: d.ConfirmInterval, Ownership: true, Network: d.Network}
			tc.setup(d2, a)
			sends := len(a.deliveries)
			report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, none)
			if err != nil {
				t.Fatal(err)
			}
			sc := getLeafConfig(t, c)
			if !switchConfigHealthy(sc) || sc.Status.AppliedGeneration != sc.Generation {
				t.Fatalf("an applied generation became unhealthy because a resend of its ownership failed: conditions %+v", sc.Status.Conditions)
			}
			if cond := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured); !strings.Contains(cond.Message, "ownership claims after a manager restart got no answer") {
				t.Fatalf("the failed resend is not reported: %+v", cond)
			}
			if report.settled() || d2.retryAfter(sc.Name, sc.Generation, report.settled(), report.switchletRefused) == 0 || !d2.sendOwnershipOnly(sc) {
				t.Fatalf("the failed resend is not retried: %+v", report)
			}
			// The switch answers the next resend.
			a.err = nil
			d2.Network = d.Network
			report, err = d2.deliver(t.Context(), getLeafConfig(t, c), nil, none)
			if err != nil || !report.settled() || len(a.deliveries) <= sends || d2.sendOwnershipOnly(getLeafConfig(t, c)) {
				t.Fatalf("the resend is not settled once answered: err %v report %+v", err, report)
			}
			if cond := meta.FindStatusCondition(getLeafConfig(t, c).Status.Conditions, api.SwitchConfigConditionConfigured); strings.Contains(cond.Message, "manager restart") {
				t.Fatalf("the failure is still reported: %+v", cond)
			}
		})
	}
	t.Run("an answer that fails the generation is reported", func(t *testing.T) {
		t.Parallel()
		d, a, c, _, _, _ := deliveryRefusalFixture(t)
		a.err = nil
		d.Ownership = true
		none := compileResult{Outcomes: map[string]compileOutcome{}}
		if report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, none); err != nil || !report.settled() {
			t.Fatalf("setup: err %v report %+v", err, report)
		}
		d2 := &SwitchConfigDelivery{ConfirmInterval: d.ConfirmInterval, Ownership: true, Network: d.Network}
		a.err = &agentclient.SwitchConfigStatusError{Code: 2, Message: "delete failed"}
		report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, none)
		if err != nil {
			t.Fatal(err)
		}
		if report.applied || switchConfigHealthy(getLeafConfig(t, c)) {
			t.Fatalf("the switch failed the resent generation, but it is reported healthy: %+v", getLeafConfig(t, c).Status.Conditions)
		}
	})
}
