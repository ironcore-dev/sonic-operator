// SPDX-License-Identifier: Apache-2.0

package controller

// When a failed ownership resend may leave an applied generation True, and
// when a round records attemptedGeneration.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// noOwnershipSources is a generation without entries: only its ownership is
// delivered.
var noOwnershipSources = compileResult{Outcomes: map[string]compileOutcome{}}

// appliedThenRestart applies generation 1 (no sources) with a delivery that
// runs with ownershipBefore, and returns a fresh delivery with ownership on,
// as after a manager restart.
func appliedThenRestart(t *testing.T, ownershipBefore bool) (*SwitchConfigDelivery, *reportTestAgent, client.Client) {
	t.Helper()
	d, a, c, _, _, _ := deliveryRefusalFixture(t)
	a.err = nil
	d.Ownership = ownershipBefore
	for range 2 {
		if _, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
			t.Fatal(err)
		}
	}
	sc := getLeafConfig(t, c)
	if !switchConfigHealthy(sc) {
		t.Fatalf("setup: generation not applied: %+v", sc.Status)
	}
	want := int64(0)
	if ownershipBefore {
		want = sc.Generation
	}
	if sc.Status.OwnershipAcceptedGeneration != want {
		t.Fatalf("setup: ownershipAcceptedGeneration %d, want %d", sc.Status.OwnershipAcceptedGeneration, want)
	}
	return &SwitchConfigDelivery{ConfirmInterval: d.ConfirmInterval, Ownership: true, Network: d.Network}, a, c
}

func connectRefused(d *SwitchConfigDelivery) {
	d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return nil, errors.New("dial tcp 192.0.2.10:50051: connect: connection refused")
	}
}

func configured(t *testing.T, c client.Client) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(getLeafConfig(t, c).Status.Conditions, api.SwitchConfigConditionConfigured)
}

// Generation 1 was applied by a manager without --switchconfig-ownership:
// the switch never accepted any claims and deleted nothing. The manager
// restarts with --switchconfig-ownership and its first ownership-only
// delivery cannot connect. That is not a resend of accepted claims, so the
// generation is not reported Configured True.
func TestSwitchConfigDeliveryFirstOwnershipSendAfterEnablingOwnershipIsNotAResend(t *testing.T) {
	t.Parallel()
	d2, _, c := appliedThenRestart(t, false)
	connectRefused(d2)
	report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources)
	if err != nil {
		t.Fatal(err)
	}
	if cond := configured(t, c); cond.Status == metav1.ConditionTrue || report.resendFailed != nil {
		t.Fatalf("the switch never accepted claims (ownership was off when generation 1 applied), yet Configured=%s: %q", cond.Status, cond.Message)
	}
}

// A resend after a restart that the agent answers with gRPC Unimplemented
// (it was replaced by one that predates ApplySwitchConfig) is an answer:
// reason AgentLacksSwitchConfig, not True.
func TestSwitchConfigDeliveryResendAnsweredUnimplementedIsReportedAgentLacksSwitchConfig(t *testing.T) {
	t.Parallel()
	d2, a, c := appliedThenRestart(t, true)
	a.err = grpcstatus.Error(codes.Unimplemented, "unknown method ApplySwitchConfig for service agent.SwitchAgent")
	if _, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
		t.Fatal(err)
	}
	if cond := configured(t, c); cond.Status == metav1.ConditionTrue || cond.Reason != appliedReasonAgentUnsupported {
		t.Fatalf("agent answered Unimplemented to the ownership resend; Configured=%s reason=%s message=%q", cond.Status, cond.Reason, cond.Message)
	}
}

// A resend after a restart that a switchlet refuses is an answer: reason
// SwitchletRefusesPush, which the staged rollout reads from these
// conditions, not True.
func TestSwitchConfigDeliveryResendRefusedBySwitchletIsReportedAsRefused(t *testing.T) {
	t.Parallel()
	d2, a, c := appliedThenRestart(t, true)
	a.err = switchletRefusalError()
	report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources)
	if err != nil {
		t.Fatal(err)
	}
	if cond := configured(t, c); cond.Status == metav1.ConditionTrue || cond.Reason != networkReasonSwitchletRefusesPush || report.resendFailed != nil {
		t.Fatalf("a switchlet refused the ownership resend; Configured=%s reason=%s message=%q", cond.Status, cond.Reason, cond.Message)
	}
}

// With --switchconfig-recovery-on-switch, the resend after a restart is
// answered by an agent without its transaction engine: NotTransactional
// (False), and the following rounds, which the manager stops before any send
// (notTransactionalBlock), do not flip the conditions back to True.
func TestSwitchConfigDeliveryNotTransactionalResendDoesNotFlipBackToTrue(t *testing.T) {
	t.Parallel()
	d, a, c, _, _, _ := deliveryRefusalFixture(t)
	a.err = nil
	d.Ownership = true
	d.Network.RecoveryOnSwitch = true
	a.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipKnown, Transactional: true}
	for range 2 {
		if _, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
			t.Fatal(err)
		}
	}
	if sc := getLeafConfig(t, c); !switchConfigHealthy(sc) {
		t.Fatalf("setup: %+v", sc.Status)
	}
	d2 := &SwitchConfigDelivery{ConfirmInterval: d.ConfirmInterval, Ownership: true, Network: d.Network}
	// The agent was replaced by one without --switchconfig-transactions.
	a.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipKnown, Transactional: false}
	var reasons []string
	for range 3 {
		if _, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
			t.Fatal(err)
		}
		cond := configured(t, c)
		reasons = append(reasons, string(cond.Status)+"/"+cond.Reason)
	}
	for i, r := range reasons {
		if r != string(metav1.ConditionFalse)+"/"+switchConfigReasonFailed {
			t.Fatalf("round %d after the agent was found non-transactional reports %s (all rounds: %v)", i+1, r, reasons)
		}
	}
}

// An operator confirmed the claims of the applied generation
// (sonic.k8c.io/confirm-ownership) after the switch reported its ownership
// record lost. The send of that confirmation gets no answer: the switch has
// not seen the confirmation and still deletes nothing, so it is not a
// harmless resend and the generation is not left True.
func TestSwitchConfigDeliveryUnansweredOwnershipConfirmationIsNotAResend(t *testing.T) {
	t.Parallel()
	d2, _, c := appliedThenRestart(t, true)
	sc := getLeafConfig(t, c)
	base := sc.DeepCopy()
	sc.Annotations = map[string]string{switchConfigConfirmOwnershipAnnotation: strconv.FormatInt(sc.Generation, 10)}
	if err := c.Patch(t.Context(), sc, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	connectRefused(d2)
	report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources)
	if err != nil {
		t.Fatal(err)
	}
	if cond := configured(t, c); cond.Status == metav1.ConditionTrue || report.resendFailed != nil {
		t.Fatalf("the operator's confirmation never reached the switch, yet Configured=%s: %q", cond.Status, cond.Message)
	}
}

// confirmThenLose answers the first send with CONFIRMATION_REQUIRED (applied
// and verified, awaiting confirmation over a new connection); every later
// connection fails.
func confirmThenLose(d *SwitchConfigDelivery, a *reportTestAgent) {
	connects := 0
	a.err = &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm generation 1 over a new connection"}
	d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		connects++
		if connects > 1 {
			return nil, errors.New("dial tcp 192.0.2.10:50051: connect: connection refused")
		}
		return a, nil
	}
}

// errSequence answers each send with the next error of errs (the last one
// repeats).
type errSequence struct {
	*reportTestAgent
	errs []error
}

func (a *errSequence) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	a.err = a.errs[0]
	if len(a.errs) > 1 {
		a.errs = a.errs[1:]
	}
	return a.reportTestAgent.ApplySwitchConfigReport(ctx, d)
}

// Resends that the switch answered, in ways that leave the generation not
// applied by the switch's own rule or not answered properly, are not
// treated as a resend without an answer: the generation is not left True.
func TestSwitchConfigDeliveryAnsweredResendFailuresAreReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(d *SwitchConfigDelivery, a *reportTestAgent)
	}{
		// The switch applied the resend and rolls it back unless it is
		// confirmed; the confirmation cannot be sent.
		{"confirmation required, then the connection is lost", confirmThenLose},
		// The switch applied the resend; the confirmation send gets no
		// response.
		{"confirmation required, then the confirmation gets no response", func(d *SwitchConfigDelivery, a *reportTestAgent) {
			seq := &errSequence{reportTestAgent: a, errs: []error{
				&agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm generation 1 over a new connection"},
				grpcstatus.Error(codes.Unavailable, "connection reset"),
			}}
			d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return seq, nil
			}
		}},
		// The client rejected the response: wrong generation.
		{"malformed answer (wrong generation)", func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = errors.New("ApplySwitchConfig: agent answered generation 7, want 1")
		}},
		// The client rejected the response: no status.
		{"malformed answer (no status)", func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = errors.New("ApplySwitchConfig: missing status in agent response")
		}},
		// The agent's own error, not a transport failure.
		{"gRPC error answered by the agent", func(_ *SwitchConfigDelivery, a *reportTestAgent) {
			a.err = grpcstatus.Error(codes.PermissionDenied, "client certificate does not match the switch")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d2, a, c := appliedThenRestart(t, true)
			tc.setup(d2, a)
			report, err := d2.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources)
			if err != nil {
				t.Fatal(err)
			}
			if cond := configured(t, c); cond.Status == metav1.ConditionTrue || report.resendFailed != nil || report.applied {
				t.Fatalf("Configured=%s reason=%s message=%q", cond.Status, cond.Reason, cond.Message)
			}
		})
	}
}

// A switch whose agent reports its ownership record lost has not accepted
// the claims: ownershipAcceptedGeneration is not recorded.
func TestSwitchConfigDeliveryOwnershipUnknownIsNotRecordedAsAccepted(t *testing.T) {
	t.Parallel()
	d, a, c, _, _, _ := deliveryRefusalFixture(t)
	a.err = nil
	d.Ownership = true
	a.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipUnknown}
	if _, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
		t.Fatal(err)
	}
	if sc := getLeafConfig(t, c); sc.Status.OwnershipAcceptedGeneration != 0 {
		t.Fatalf("ownershipAcceptedGeneration %d after an OwnershipUnknown report", sc.Status.OwnershipAcceptedGeneration)
	}
}

// attemptRecorder checks, at the moment the mutating call arrives, that the
// attempt is already persisted.
type attemptRecorder struct {
	*reportTestAgent
	c         client.Client
	attempted []int64
}

func (a *attemptRecorder) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	sc := &api.SwitchConfig{}
	if err := a.c.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
		return nil, nil, err
	}
	a.attempted = append(a.attempted, sc.Status.AttemptedGeneration)
	return a.reportTestAgent.ApplySwitchConfigReport(ctx, d)
}

// attemptedGeneration >= N if and only if a call for N that can change the
// switch may have been issued. A round stopped before that call (the agent
// did not answer the read-only probe, the Switch could not be read, the
// switch is blocked as not transactional, no connection) leaves it
// unchanged; a round that issues the call persists it first, also when the
// agent then refuses it.
func TestSwitchConfigDeliveryRecordsAttemptOnlyBeforeAMutatingCall(t *testing.T) {
	t.Parallel()
	stopped := []struct {
		name     string
		noAnswer bool
		setup    func(t *testing.T, d *SwitchConfigDelivery, a *reportTestAgent, c client.Client)
	}{
		{"no connection", true, func(_ *testing.T, d *SwitchConfigDelivery, _ *reportTestAgent, _ client.Client) { connectRefused(d) }},
		{"probe unanswered", true, func(_ *testing.T, _ *SwitchConfigDelivery, a *reportTestAgent, _ client.Client) {
			a.deviceErr = grpcstatus.Error(codes.Unavailable, "connection refused")
		}},
		{"Switch unreadable", true, func(t *testing.T, d *SwitchConfigDelivery, _ *reportTestAgent, c client.Client) {
			d.Network.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*api.Switch); ok {
					return errors.New("injected read failure")
				}
				return cl.Get(ctx, key, obj, opts...)
			}})
		}},
		{"blocked as not transactional", false, func(t *testing.T, d *SwitchConfigDelivery, _ *reportTestAgent, c client.Client) {
			d.Network.RecoveryOnSwitch = true
			sw := &api.Switch{}
			if err := c.Get(t.Context(), client.ObjectKey{Name: "leaf"}, sw); err != nil {
				t.Fatal(err)
			}
			d.markNotTransactional(sw)
		}},
	}
	for _, tc := range stopped {
		t.Run("stopped: "+tc.name, func(t *testing.T) {
			t.Parallel()
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			a.err = nil
			d.Ownership = true
			tc.setup(t, d, a, c)
			report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources)
			if err != nil {
				t.Fatal(err)
			}
			if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 0 || len(a.deliveries) != 0 || !report.nothingSent || report.noAnswer != tc.noAnswer {
				t.Fatalf("attemptedGeneration %d, sends %d, nothingSent %t, noAnswer %t", sc.Status.AttemptedGeneration, len(a.deliveries), report.nothingSent, report.noAnswer)
			}
			expectNotApplied(t, report, getLeafConfig(t, c), "")
		})
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"answered", nil},
		{"refused by a switchlet", switchletRefusalError()},
		{"Unimplemented", grpcstatus.Error(codes.Unimplemented, "unknown method ApplySwitchConfig")},
		{"no response", grpcstatus.Error(codes.Unavailable, "connection reset")},
		// The agent answered the probe with an error of its own: it is
		// reachable.
		{"probe answered with an agent error", nil},
	} {
		t.Run("issued: "+tc.name, func(t *testing.T) {
			t.Parallel()
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			a.err = tc.err
			if strings.HasPrefix(tc.name, "probe answered") {
				a.deviceErr = errors.New("GetDeviceInfo: agent status 404: missing or invalid MAC address")
			}
			d.Ownership = true
			r := &attemptRecorder{reportTestAgent: a, c: c}
			d.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return r, nil
			}
			if _, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err != nil {
				t.Fatal(err)
			}
			if len(r.attempted) != 1 || r.attempted[0] != 1 || a.deviceInfoCalls != 1 {
				t.Fatalf("attemptedGeneration at the mutating call: %v (probes %d)", r.attempted, a.deviceInfoCalls)
			}
			if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
				t.Fatalf("attemptedGeneration %d after the call", sc.Status.AttemptedGeneration)
			}
		})
	}
	t.Run("the record cannot be written: nothing is sent", func(t *testing.T) {
		t.Parallel()
		d, a, c, _, _, _ := deliveryRefusalFixture(t)
		a.err = nil
		d.Ownership = true
		d.Network.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return errors.New("injected status write failure")
		}})
		if _, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, noOwnershipSources); err == nil {
			t.Fatal("the failed write of the attempt was not returned")
		}
		if len(a.deliveries) != 0 {
			t.Fatalf("sent %d deliveries although the attempt was not recorded", len(a.deliveries))
		}
	})
}
