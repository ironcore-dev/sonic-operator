// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"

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
	report := &deliveryReport{sources: map[string]sourceApply{}}
	sent := d.limitEVPNEntries(staged, report)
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
	if sent := d.limitEVPNEntries(staged[:7], report); len(sent) != 7 || report.deferred {
		t.Fatalf("a generation within the limit was cut: %d %v", len(sent), report.deferred)
	}
	report = &deliveryReport{sources: map[string]sourceApply{}}
	if sent := (&SwitchConfigDelivery{}).limitEVPNEntries(staged, report); len(sent) != 15 || !report.deferred {
		t.Fatalf("default limit: %d %v", len(sent), report.deferred)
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
