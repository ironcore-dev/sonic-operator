// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// vlanDeliveryFixture is a SwitchVLAN on a live switch, an agent that does
// not have it yet, and the delivery.
func vlanDeliveryFixture(t *testing.T, change func(*api.SwitchVLAN), more ...client.Object) (*SwitchConfigDelivery, *reportTestAgent, client.Client, *api.SwitchVLAN, compileResult) {
	t.Helper()
	v, _, scheme := vlanFixture(t)
	v.UID, v.Spec.ReconcilePolicy = "vlan-uid", api.VLANReconcilePolicyOwned
	if change != nil {
		change(v)
	}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid"}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.1", Port: "50051"}}}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", UID: "sc-uid", Generation: 1}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(v, sc).WithObjects(append(more, v, sw, sc)...).Build()
	a := &reportTestAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}}
	d := &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, Network: NetworkReconciler{Client: c, APIReader: c, AllowNetworkConfig: true,
		NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return a, nil
		}}}
	return d, a, c, v, compileResult{Outcomes: map[string]compileOutcome{sourceID(compileKindVLAN, v.Name): {Compiled: true}}}
}

func TestVLANIsDeliveredWithTheGeneration(t *testing.T) {
	t.Parallel()
	d, a, c, v, result := vlanDeliveryFixture(t, nil)
	if _, err := deliverRound(t, d, a, c, []compileSource{{Kind: compileKindVLAN, Obj: v}}, result); err != nil {
		t.Fatal(err)
	}
	e := a.deliveries[0].Entries
	if len(e) != 1 || e[0].Network == nil || e[0].Network.Kind != compileKindVLAN || e[0].Network.OwnerID != "vlan-uid" {
		t.Fatalf("entries: %+v", e)
	}
	// The agent decodes strictly: nothing but these fields.
	want := `{"vlanID":100,"reconcilePolicy":"Owned","members":[{"interfaceName":"Ethernet0","taggingMode":"untagged"}]}`
	if string(e[0].Network.Spec) != want {
		t.Fatalf("spec %s, want %s", e[0].Network.Spec, want)
	}
}

// deletionPolicy Delete under Owned goes to the switch, which removes what
// the operator added when a generation drops the claim (#138). It is not
// sent for Orphan or Additive, so that an older agent takes those as before.
func TestVLANDeliveryCarriesTheDeletionPolicy(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		reconcile api.VLANReconcilePolicy
		deletion  api.VLANDeletionPolicy
		want      string
	}{
		"owned delete":    {api.VLANReconcilePolicyOwned, api.VLANDeletionPolicyDelete, `{"vlanID":100,"reconcilePolicy":"Owned","deletionPolicy":"Delete","members":[{"interfaceName":"Ethernet0","taggingMode":"untagged"}]}`},
		"owned orphan":    {api.VLANReconcilePolicyOwned, api.VLANDeletionPolicyOrphan, `{"vlanID":100,"reconcilePolicy":"Owned","members":[{"interfaceName":"Ethernet0","taggingMode":"untagged"}]}`},
		"additive delete": {api.VLANReconcilePolicyAdditive, api.VLANDeletionPolicyDelete, `{"vlanID":100,"reconcilePolicy":"Additive","members":[{"interfaceName":"Ethernet0","taggingMode":"untagged"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, a, c, v, result := vlanDeliveryFixture(t, func(v *api.SwitchVLAN) {
				v.Spec.ReconcilePolicy, v.Spec.DeletionPolicy = tt.reconcile, tt.deletion
			})
			d.Ownership = true
			if _, err := deliverRound(t, d, a, c, []compileSource{{Kind: compileKindVLAN, Obj: v}}, result); err != nil {
				t.Fatal(err)
			}
			if e := a.deliveries[0].Entries; len(e) != 1 || string(e[0].Network.Spec) != tt.want {
				t.Fatalf("entries %+v, want spec %s", e, tt.want)
			}
		})
	}
}

func TestVLANDeliveryRefusals(t *testing.T) {
	t.Parallel()
	other := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other"}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "leaf"}, VLANID: 100}}
	for name, tt := range map[string]struct {
		change  func(*api.SwitchVLAN)
		prepare func(*SwitchConfigDelivery)
		more    []client.Object
		reason  string
	}{
		"second claim":        {more: []client.Object{other}, reason: "ConflictingClaim"},
		"authority leftovers": {change: func(v *api.SwitchVLAN) { v.Status.OwnerID = "vlan-uid" }, reason: "AuthorityHeld"},
		"writes disabled":     {prepare: func(d *SwitchConfigDelivery) { d.Network.AllowNetworkConfig = false }, reason: "WritesDisabled"},
		"observe only":        {prepare: func(d *SwitchConfigDelivery) { d.Network.ObserveOnly = true }, reason: "WritesDisabled"},
		"delete without ownership": {change: func(v *api.SwitchVLAN) {
			v.Spec.DeletionPolicy = api.VLANDeletionPolicyDelete
		}, reason: vlanReasonRequiresOwnership},
		"invalid member": {change: func(v *api.SwitchVLAN) {
			v.Spec.Members = append(v.Spec.Members, v.Spec.Members[0])
		}, reason: "InvalidConfiguration"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, a, c, v, _ := vlanDeliveryFixture(t, tt.change, tt.more...)
			if tt.prepare != nil {
				tt.prepare(d)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); err != nil {
				t.Fatal(err)
			}
			state, entry := d.stageVLAN(t.Context(), &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}}, compileSource{Kind: compileKindVLAN, Obj: v}, "id")
			if entry != nil || state.applied || state.reason != tt.reason || len(a.deliveries) != 0 {
				t.Fatalf("state %+v, entry %+v", state, entry)
			}
		})
	}
}

// What was staged is checked again right before the send.
func TestVLANRecheckBeforeTheSend(t *testing.T) {
	t.Parallel()
	d, _, c, v, _ := vlanDeliveryFixture(t, nil)
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); err != nil {
		t.Fatal(err)
	}
	_, entry := d.stageVLAN(t.Context(), &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}}, compileSource{Kind: compileKindVLAN, Obj: v}, "id")
	if entry == nil {
		t.Fatal("not staged")
	}
	if _, err := d.recheckEntry(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	sw := &api.Switch{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "leaf"}, sw); err != nil {
		t.Fatal(err)
	}
	sw.Spec.Management.Host = "192.0.2.2"
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	if reason, err := d.recheckEntry(t.Context(), entry); err == nil || reason != "TargetChanged" {
		t.Fatalf("another endpoint: %q %v", reason, err)
	}
	if err := c.Delete(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if reason, err := d.recheckEntry(t.Context(), entry); err == nil || reason != "ConflictingClaim" {
		t.Fatalf("a deleted SwitchVLAN: %q %v", reason, err)
	}
}

// With delivery the VLAN reconciler never writes, and is Ready only once the
// delivery confirmed the current generation. Without it, Owned is not written.
func TestSwitchVLANWaitsForTheDelivery(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		deliver    bool
		generation int64
		applied    metav1.ConditionStatus
		ready      bool
		reason     string
	}{
		"not applied":        {deliver: true, generation: 3, applied: metav1.ConditionFalse, reason: networkReasonAwaitingSwitchConfig},
		"earlier generation": {deliver: true, generation: 2, applied: metav1.ConditionTrue, reason: networkReasonAwaitingSwitchConfig},
		"applied":            {deliver: true, generation: 3, applied: metav1.ConditionTrue, ready: true, reason: "ConfigurationConfirmed"},
		"no delivery":        {generation: 3, applied: metav1.ConditionTrue, reason: vlanReasonRequiresDelivery},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, a, scheme := vlanFixture(t)
			a.current, v.Spec.ReconcilePolicy = a.response, api.VLANReconcilePolicyOwned
			v.Status.Conditions = []metav1.Condition{
				{Type: ConditionCompiled, Status: metav1.ConditionTrue, ObservedGeneration: 3, Reason: "Compiled"},
				{Type: ConditionApplied, Status: tt.applied, ObservedGeneration: tt.generation, Reason: "Test"},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(v).WithObjects(v).Build()
			r := vlanReconciler(c, a)
			r.DeliverThroughSwitchConfig = tt.deliver
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), v); err != nil {
				t.Fatal(err)
			}
			ready := meta.FindStatusCondition(v.Status.Conditions, "Ready")
			if len(a.writes) != 0 || ready == nil || (ready.Status == metav1.ConditionTrue) != tt.ready || ready.Reason != tt.reason {
				t.Fatalf("writes %d, Ready %+v", len(a.writes), ready)
			}
			if meta.FindStatusCondition(v.Status.Conditions, ConditionApplied) == nil {
				t.Fatal("the delivery's condition was dropped")
			}
		})
	}
}

// A port counts as gone only on complete evidence.
func TestMemberGone(t *testing.T) {
	t.Parallel()
	gone := func(change func(*api.SwitchVLAN)) bool {
		v := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Generation: 4}, Status: api.SwitchVLANStatus{ObservedGeneration: 4, Exists: ptrTo(true), Conditions: []metav1.Condition{
			{Type: ConditionCompiled, Status: metav1.ConditionTrue, ObservedGeneration: 4},
			{Type: ConditionApplied, Status: metav1.ConditionTrue, ObservedGeneration: 4},
			{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 4},
		}}}
		change(v)
		return memberGone(v, "Ethernet0")
	}
	if !gone(func(*api.SwitchVLAN) {}) || memberGone(nil, "Ethernet0") {
		t.Fatal("baseline")
	}
	for name, change := range map[string]func(*api.SwitchVLAN){
		"still asked for": func(v *api.SwitchVLAN) { v.Spec.Members = []api.SwitchVLANMember{{InterfaceName: "Ethernet0"}} },
		"still on the switch": func(v *api.SwitchVLAN) {
			v.Status.Members = []api.SwitchVLANObservedMember{{InterfaceName: "Ethernet0"}}
		},
		"observation is old":           func(v *api.SwitchVLAN) { v.Status.ObservedGeneration = 3 },
		"observation failed":           func(v *api.SwitchVLAN) { v.Status.Exists = nil },
		"not applied":                  func(v *api.SwitchVLAN) { v.Status.Conditions[1].Status = metav1.ConditionFalse },
		"older generation applied":     func(v *api.SwitchVLAN) { v.Status.Conditions[1].ObservedGeneration = 3 },
		"read before the confirmation": func(v *api.SwitchVLAN) { v.Status.Conditions[2].Status = metav1.ConditionFalse },
		"Ready is old":                 func(v *api.SwitchVLAN) { v.Status.Conditions[2].ObservedGeneration = 3 },
		"being deleted":                func(v *api.SwitchVLAN) { v.DeletionTimestamp = ptrTo(metav1.Now()) },
	} {
		if gone(change) {
			t.Errorf("%s: the port counts as gone", name)
		}
	}
}
