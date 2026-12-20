//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// A StaticRoute that an agent from before the #159 refusal wrote without
// container access was never checked. Declared again unchanged in a
// transaction, it is resaved without a check (nothing is written for it), and
// the result says explicitly that it is kept unverified, not only that its
// runtime is not verified (kubermatic-labs/sonic-operator#209).
func TestContainerKindResaveWithoutAccessReportsKeptUnverified(t *testing.T) {
	m, db, _, _ := networkEngineFixture(t)
	m.planNetwork = nil
	for key, fields := range lagL3Fixture() {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	r := &agent.NetworkRequest{Kind: "StaticRoute", OwnerID: "route-owner", Spec: json.RawMessage(`{"prefix":"203.0.113.0/24","nextHops":[{"address":"198.51.100.1"}]}`)}

	// The entry as the older agent left it: in CONFIG_DB and in the journal.
	before, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planNetworkResource(before, r)
	if err != nil {
		t.Fatal(err)
	}
	for key, fields := range plan.Desired {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	written, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadNetworkJournal(j)
	if err != nil {
		j.close()
		t.Fatal(err)
	}
	state.Records[plan.Identity] = &networkRecord{Kind: r.Kind, OwnerID: r.OwnerID, Fields: plan.Desired, Owned: plan.Desired, Fingerprint: vlanAuthorityHash(written)}
	err = storeNetworkJournal(j, state)
	j.close()
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(txn.Within(t.Context()), programHookKey{}, func([]string) error { return nil })
	got, st := m.EnsureNetworkResource(ctx, r)
	if st != nil && st.Code != 0 {
		t.Fatalf("resave refused: %+v %+v", got, st)
	}
	if got == nil || got.RuntimeVerified || !strings.Contains(got.Message, KeptUnverifiedMessage) || !strings.Contains(got.Message, "vtysh in bgp") || !strings.Contains(got.Message, "not checked now (container access off)") {
		t.Fatalf("resave not reported as kept unverified: %+v", got)
	}
	after, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil || !equalDB(written, after) {
		t.Fatalf("resave wrote: %v", err)
	}
	// A read says the same.
	got, _ = m.GetNetworkResource(t.Context(), r)
	if got == nil || got.RuntimeVerified || !strings.Contains(got.Message, KeptUnverifiedMessage) {
		t.Fatalf("read not reported as kept unverified: %+v", got)
	}
}
