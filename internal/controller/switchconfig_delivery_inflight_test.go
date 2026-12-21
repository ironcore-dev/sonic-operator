// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A generation that awaits its confirmation on the switch is confirmed in a
// later round although one of its entries cannot be staged again, as long as
// that entry's object and the objects it depends on are unchanged and the
// switch still holds its configuration (#144). Anything else leaves it out,
// as before: the switch then rolls the generation back at its deadline.
func TestSwitchConfigDeliveryRestagesTheGenerationInFlight(t *testing.T) {
	obj, sw, _, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	request, target, err := networkDesired("VRF", obj)
	if err != nil {
		t.Fatal(err)
	}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: sw.Name, UID: "sc-uid", Generation: 5}}
	id := sourceID("VRF", obj.GetName())
	sources := []compileSource{{Kind: "VRF", Obj: obj}}
	var peerChanged error
	entry := &stagedEntry{id: id, kind: "VRF", obj: obj.DeepCopyObject().(client.Object), sw: sw.DeepCopy(), target: target, request: request, fresh: func() error { return peerChanged }}
	awaiting := &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm over a new connection"}
	answered := []agent.SwitchConfigEntryResult{{Source: id, Attempted: true}}
	confirmOnly := &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true}

	// failedRound is a round in which staging the object failed, as for an
	// MLAG peer whose agent does not answer.
	failedRound := func(onSwitch bool) *deliveryReport {
		state := failedApply("PeerNotReady", "MLAG peer preflight: unavailable")
		state.onSwitch = onSwitch
		return &deliveryReport{sources: map[string]sourceApply{id: state}}
	}
	restaged := func(d *SwitchConfigDelivery, sc *api.SwitchConfig, report *deliveryReport) bool {
		out := d.restageInFlight(t.Context(), sc, sources, nil, report)
		if len(out) > 1 || (len(out) == 1 && out[0] != entry) {
			t.Fatalf("restaged %+v", out)
		}
		return len(out) == 1
	}

	d := &SwitchConfigDelivery{Network: *r}
	if restaged(d, sc, failedRound(true)) {
		t.Fatal("restaged without a generation in flight")
	}
	// An agent that does not honour confirm-only requests would apply the
	// entry as a new transaction if it rolled the generation back (#179).
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, &agent.SwitchConfigReport{Transactional: true}, awaiting)
	if restaged(d, sc, failedRound(true)) {
		t.Fatal("restaged for an agent that does not honour confirm-only requests")
	}
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, confirmOnly, awaiting)
	report := failedRound(true)
	if report.confirmOnly([]*stagedEntry{entry}) {
		t.Fatal("a round without a restaged entry is confirm-only")
	}
	if !restaged(d, sc, report) {
		t.Fatal("the entry of the generation in flight was not sent again")
	}
	if s := report.sources[id]; s.status != metav1.ConditionUnknown {
		t.Fatalf("restaged source reported as %+v", s)
	}
	// The round that carries it is sent confirm-only, so that it never
	// starts a new transaction without the checks it skipped (#179).
	if !report.confirmOnly([]*stagedEntry{entry}) {
		t.Fatal("a round with a restaged entry is not confirm-only")
	}
	if restaged(d, sc, failedRound(false)) {
		t.Fatal("restaged although the switch does not hold its configuration (the transaction may be gone)")
	}
	pending := &deliveryReport{sources: map[string]sourceApply{id: pendingApply("The object changed after the SwitchConfig generation was compiled")}}
	if restaged(d, sc, pending) {
		t.Fatal("restaged an entry that is pending")
	}
	next := sc.DeepCopy()
	next.Generation++
	if restaged(d, next, failedRound(true)) {
		t.Fatal("restaged into another generation")
	}
	peerChanged = errors.New("MLAG peer changed")
	if restaged(d, sc, failedRound(true)) {
		t.Fatal("restaged although the peer's objects changed")
	}
	peerChanged = nil
	// The object itself changed.
	changed := obj.DeepCopyObject().(client.Object)
	changed.SetAnnotations(map[string]string{networkTargetAnnotation: "other"})
	if err := c.Update(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	if restaged(d, sc, failedRound(true)) {
		t.Fatal("restaged although the object changed")
	}
	// Any other answer forgets the generation in flight, also a
	// confirm-only send that found nothing in flight.
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, confirmOnly, nil)
	if _, ok := d.inflight[sc.Name]; ok {
		t.Fatal("an applied generation is still kept")
	}
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, confirmOnly, awaiting)
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, confirmOnly, &agentclient.SwitchConfigStatusError{Code: agenterrors.NOT_IN_FLIGHT, Message: "not in flight"})
	if _, ok := d.inflight[sc.Name]; ok {
		t.Fatal("a generation the switch no longer holds in flight is still kept")
	}
	d.rememberInFlight(sc, []*stagedEntry{entry}, &agent.SwitchConfigDelivery{}, answered, confirmOnly, awaiting)
	d.forget(sc.Name)
	if _, ok := d.inflight[sc.Name]; ok {
		t.Fatal("a deleted switch is still kept")
	}
}
