// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// scriptedAnswer is one answer of scriptedConfirmAgent.
type scriptedAnswer struct {
	report *agent.SwitchConfigReport
	code   uint32
}

// scriptedConfirmAgent answers each send with the next answer of answers
// (the last one repeats) and records every send.
type scriptedConfirmAgent struct {
	answers []scriptedAnswer
	sent    []agent.SwitchConfigDelivery
}

func (a *scriptedConfirmAgent) ApplySwitchConfig(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	results, _, err := a.ApplySwitchConfigReport(ctx, d)
	return results, err
}

func (a *scriptedConfirmAgent) ApplySwitchConfigReport(_ context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	a.sent = append(a.sent, *d)
	answer := a.answers[0]
	if len(a.answers) > 1 {
		a.answers = a.answers[1:]
	}
	results := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
	for _, e := range d.Entries {
		results = append(results, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: true, Status: &agent.Status{Code: answer.code}})
	}
	var err error
	if answer.code != 0 {
		err = &agentclient.SwitchConfigStatusError{Code: answer.code, Message: "scripted"}
	}
	return results, answer.report, err
}

func runConfirm(t *testing.T, a *scriptedConfirmAgent, delivery *agent.SwitchConfigDelivery) (string, error) {
	t.Helper()
	d := &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, ConfirmTimeout: 5 * time.Second}
	connect := func() (agentclient.SwitchConfigClient, string) { return a, "" }
	results, report, err := applySwitchConfig(t.Context(), a, delivery)
	_, _, problem, err := d.confirm(t.Context(), connect, delivery, results, report, err)
	return problem, err
}

var (
	honoursConfirmOnly = &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true}
	ignoresConfirmOnly = &agent.SwitchConfigReport{Transactional: true}
)

// A confirm-only send that the agent answers CONFIRMATION_REQUIRED without
// confirm_only_supported was applied as a new transaction by an agent that
// does not know the flag: it is never confirmed (#194, item 1).
func TestSwitchConfigConfirmOnlyIgnoredByTheAgentIsNotConfirmed(t *testing.T) {
	t.Parallel()
	a := &scriptedConfirmAgent{answers: []scriptedAnswer{
		{report: ignoresConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: ignoresConfirmOnly},
	}}
	delivery := &agent.SwitchConfigDelivery{SwitchConfigUID: "sc-uid", Generation: 3, ConfirmOnly: true, Entries: []agent.SwitchConfigEntry{{Source: "VRF/a"}}}
	problem, err := runConfirm(t, a, delivery)
	if len(a.sent) != 1 {
		t.Fatalf("the agent ignored confirm-only, but the manager sent %d times (a re-send confirms its new transaction)", len(a.sent))
	}
	if !strings.Contains(problem, "does not honour confirm-only") || agentclient.SwitchConfigStatusCode(err) != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("problem %q err %v", problem, err)
	}

	// The same holds when the agent is replaced within the confirmation loop
	// of a confirm-only send.
	a = &scriptedConfirmAgent{answers: []scriptedAnswer{
		{report: honoursConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: ignoresConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: ignoresConfirmOnly},
	}}
	problem, _ = runConfirm(t, a, delivery)
	if len(a.sent) != 2 || !strings.Contains(problem, "does not honour confirm-only") {
		t.Fatalf("sent %d times, problem %q", len(a.sent), problem)
	}
}

// Once the agent reported confirm-only support, every re-send of an
// ordinary confirmation loop is confirm-only, so that an agent that lost the
// transaction in between answers NOT_IN_FLIGHT instead of starting a new
// one that the loop would then confirm (#194, item 2).
func TestSwitchConfigConfirmationResendsAreConfirmOnly(t *testing.T) {
	t.Parallel()
	a := &scriptedConfirmAgent{answers: []scriptedAnswer{
		{report: honoursConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: honoursConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: honoursConfirmOnly, code: agenterrors.NOT_IN_FLIGHT},
	}}
	delivery := &agent.SwitchConfigDelivery{SwitchConfigUID: "sc-uid", Generation: 3, Entries: []agent.SwitchConfigEntry{{Source: "VRF/a"}}}
	problem, err := runConfirm(t, a, delivery)
	if problem != "" || agentclient.SwitchConfigStatusCode(err) != agenterrors.NOT_IN_FLIGHT {
		t.Fatalf("problem %q err %v", problem, err)
	}
	if len(a.sent) != 3 || a.sent[0].ConfirmOnly || !a.sent[1].ConfirmOnly || !a.sent[2].ConfirmOnly {
		t.Fatalf("sends: %+v", a.sent)
	}
	if delivery.ConfirmOnly {
		t.Fatal("the round's delivery was changed")
	}

	// An agent that does not report confirm-only support gets the ordinary
	// re-send, which it treats as the confirmation.
	a = &scriptedConfirmAgent{answers: []scriptedAnswer{
		{report: ignoresConfirmOnly, code: agenterrors.CONFIRMATION_REQUIRED},
		{report: ignoresConfirmOnly},
	}}
	if problem, err := runConfirm(t, a, delivery); problem != "" || err != nil {
		t.Fatalf("problem %q err %v", problem, err)
	}
	if len(a.sent) != 2 || a.sent[1].ConfirmOnly {
		t.Fatalf("sends: %+v", a.sent)
	}
}
