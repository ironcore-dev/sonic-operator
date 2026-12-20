//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// Without container access a StaticRoute, whose preflight needs no
// container, is refused before anything is written, like the kinds whose
// preflight does: written, it would only be reported as not verified and be
// confirmed and saved (kubermatic-labs/sonic-operator#159).
func TestContainerKindWithoutPreflightRefusedWithoutAccess(t *testing.T) {
	m, db, _, saves := networkEngineFixture(t)
	m.planNetwork = nil
	for key, fields := range lagL3Fixture() {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	before, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), programHookKey{}, func([]string) error { return nil })
	r := &agent.NetworkRequest{Kind: "StaticRoute", OwnerID: "route-owner", Spec: json.RawMessage(`{"prefix":"203.0.113.0/24","nextHops":[{"address":"198.51.100.1"}]}`)}
	got, st := m.EnsureNetworkResource(ctx, r)
	if st == nil || !strings.Contains(st.Message, "nothing written") || !strings.Contains(st.Message, "vtysh in bgp") || !strings.Contains(st.Message, "-sonic-container-socket") {
		t.Fatalf("not refused with a reason: %+v %+v", got, st)
	}
	after, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil || !equalDB(before, after) || *saves != 0 {
		t.Fatalf("refusal wrote: %v (saves %d)", err, *saves)
	}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadNetworkJournal(j)
	j.close()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 0 {
		t.Fatalf("refusal recorded %v", state.Records)
	}
	// A recovery call with nothing pending is not refused.
	if _, st := m.RecoverNetworkResource(ctx, r); st != nil {
		t.Fatalf("recovery refused: %+v", st)
	}
}
