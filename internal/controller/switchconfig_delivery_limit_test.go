// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A generation with more EVPN entries than the switch can check one at a
// time within a transaction's deadline is sent in parts, in order (#142).
func TestSwitchConfigDeliveryLimitsEVPNEntries(t *testing.T) {
	var staged []*stagedEntry
	staged = append(staged, &stagedEntry{id: "VXLANTunnel/vtep", kind: "VXLANTunnel"})
	for i := range 10 {
		staged = append(staged, &stagedEntry{id: fmt.Sprintf("VLANVNI/v%d", i), kind: "VLANVNI"})
		staged = append(staged, &stagedEntry{id: fmt.Sprintf("VRF/r%d", i), kind: "VRF"})
	}
	d := &SwitchConfigDelivery{MaxEVPNEntries: 4}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc-uid", Generation: 2}}
	report := &deliveryReport{sources: map[string]sourceApply{}}
	sent := d.limitEVPNEntries(sc, staged, report)
	// The tunnel and three mappings, with the VRFs between them; the cut is
	// before the fifth EVPN entry.
	if len(sent) != 7 || sent[6].id != "VRF/r2" || !report.deferred {
		t.Fatalf("sent %d entries, deferred=%v", len(sent), report.deferred)
	}
	for _, e := range staged[7:] {
		if s, ok := report.sources[e.id]; !ok || s.status != metav1.ConditionUnknown {
			t.Fatalf("%s not reported deferred: %+v", e.id, s)
		}
	}
	for _, e := range sent {
		if _, ok := report.sources[e.id]; ok {
			t.Fatalf("%s sent and deferred", e.id)
		}
	}
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if sent := d.limitEVPNEntries(sc, staged[:7], report); len(sent) != 7 || report.deferred {
		t.Fatalf("a generation within the limit was cut: %d %v", len(sent), report.deferred)
	}
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if sent := (&SwitchConfigDelivery{}).limitEVPNEntries(sc, staged, report); len(sent) != 15 || !report.deferred {
		t.Fatalf("default limit: %d %v", len(sent), report.deferred)
	}
}

// The entries of the generation awaiting its confirmation are never cut
// (#180): an EVPN entry earlier in compile order that has become stageable
// since must not push one of them past the limit, or the switch would not
// receive every entry it applied, would refuse the confirmation and roll the
// generation back at its deadline.
func TestSwitchConfigDeliveryLimitKeepsTheGenerationInFlight(t *testing.T) {
	d := &SwitchConfigDelivery{MaxEVPNEntries: 2}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "sc-uid", Generation: 2}}
	entry := func(id, kind string) *stagedEntry { return &stagedEntry{id: id, kind: kind} }
	// The first round sent v1 and v2; v0 was not stageable then.
	sent := []*stagedEntry{entry("VLANVNI/v1", "VLANVNI"), entry("VLANVNI/v2", "VLANVNI")}
	awaiting := &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm"}
	answered := []agent.SwitchConfigEntryResult{{Attempted: true}, {Attempted: true}}
	d.rememberInFlight(sc, sent, &agent.SwitchConfigDelivery{}, answered, &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true}, awaiting)
	staged := []*stagedEntry{entry("VLANVNI/v0", "VLANVNI"), entry("VLANVNI/v1", "VLANVNI"), entry("VRF/r", "VRF"), entry("VLANVNI/v2", "VLANVNI"), entry("VLANVNI/v3", "VLANVNI")}
	report := &deliveryReport{sources: map[string]sourceApply{}}
	out := d.limitEVPNEntries(sc, staged, report)
	ids := map[string]bool{}
	for _, e := range out {
		ids[e.id] = true
	}
	if !ids["VLANVNI/v1"] || !ids["VLANVNI/v2"] {
		t.Fatalf("an entry of the generation in flight was cut: %v", ids)
	}
	if ids["VLANVNI/v0"] || ids["VLANVNI/v3"] || ids["VRF/r"] || !report.deferred {
		t.Fatalf("the limit does not hold for the other entries: %v deferred=%v", ids, report.deferred)
	}
	// Another generation is cut as usual.
	next := sc.DeepCopy()
	next.Generation++
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if out := d.limitEVPNEntries(next, staged, report); len(out) != 3 || out[0].id != "VLANVNI/v0" || out[1].id != "VLANVNI/v1" || out[2].id != "VRF/r" {
		t.Fatalf("generation 3: %+v", out)
	}
}

// A round that applied its part of the generation is followed soon by the
// round with the rest, without growing the backoff of unapplied rounds.
func TestSwitchConfigDeliveryContinuesDeferredRounds(t *testing.T) {
	d := &SwitchConfigDelivery{}
	for range 3 {
		if retry := d.retryAfterRound("leaf", 2, false, false, true); retry != switchConfigContinueRetry {
			t.Fatalf("continued round retried after %s", retry)
		}
	}
	if retry := d.retryAfterRound("leaf", 2, false, false, false); retry != switchConfigDeliveryRetry {
		t.Fatalf("first unapplied round retried after %s", retry)
	}
	if (&deliveryReport{deferred: true, round: &sourceApply{}}).continues() {
		t.Fatal("a failed round continues")
	}
	if !(&deliveryReport{deferred: true}).continues() {
		t.Fatal("a deferred round does not continue")
	}
}

// When the switch rolls back a part of a generation sent in parts, the
// status names the objects that an earlier part applied and that stay in
// place, instead of implying that the whole generation was undone (#180).
func TestSwitchConfigDeliveryRollbackOfAPartNamesWhatStays(t *testing.T) {
	report := &deliveryReport{sources: map[string]sourceApply{
		"VLANVNI/v1": {applied: true, configured: true, running: true, persisted: true},
		"VLANVNI/v9": failedApply(appliedReasonRolledBack, "generation 2 rolled back: verification failed"),
		// Written by the per-kind reconciler, not by a SwitchConfig part.
		"Breakout/Ethernet0": {applied: true, configured: true, running: true, persisted: true, perKind: true},
	}, rolledBack: true}
	report.failRound(nil, failedApply(appliedReasonRolledBack, "generation 2 rolled back: verification failed"))
	st := &api.SwitchConfigStatus{AppliedGeneration: 1}
	report.summarize(2, st)
	if st.FailedGeneration != 2 {
		t.Fatalf("failedGeneration %d", st.FailedGeneration)
	}
	c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured)
	if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "1 objects of the generation that an earlier part or generation applied stay in place (VLANVNI/v1)") {
		t.Fatalf("configured: %+v", c)
	}
	// A rollback with nothing left in place says nothing about it.
	report = &deliveryReport{sources: map[string]sourceApply{"VLANVNI/v9": failedApply(appliedReasonRolledBack, "rolled back")}, rolledBack: true}
	report.failRound(nil, failedApply(appliedReasonRolledBack, "rolled back"))
	st = &api.SwitchConfigStatus{}
	report.summarize(2, st)
	if c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured); strings.Contains(c.Message, "stay in place") {
		t.Fatalf("configured: %+v", c)
	}
}
