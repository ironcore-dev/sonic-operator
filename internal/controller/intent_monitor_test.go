// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestProductPolicyStateNil(t *testing.T) {
	var s *ProductPolicyState
	if s.Problem() != "" || s.InForce() {
		t.Fatalf("a nil state must report no problem and not in force")
	}
	if (&ProductPolicyState{}).InForce() {
		t.Fatalf("an unchecked state must not be in force")
	}
	s = NewProductPolicyState("")
	if !s.InForce() || s.Set("") {
		t.Fatalf("a checked state without problem is in force, and the same result is no change")
	}
	if !s.Set("gone") || s.InForce() || s.Problem() != "gone" {
		t.Fatalf("a new problem is a change and takes the policy out of force")
	}
}

// The policy is checked again while the manager runs: a policy that is
// installed, or removed, later changes the state and re-runs the intent
// objects (OnChange), and so the orphan sweeper's view.
func TestIntentPolicyMonitorFollowsThePolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	changes := 0
	state := &ProductPolicyState{}
	m := &IntentPolicyMonitor{Reader: reader, User: intentManagerUser, ReleaseGroup: DefaultIntentReleaseGroup, State: state,
		OnChange: func(context.Context) { changes++ }}
	ctx := context.Background()
	if p := m.Check(ctx); p == "" || state.InForce() || changes != 1 {
		t.Fatalf("without a policy: problem %q, in force %v, changes %d", p, state.InForce(), changes)
	}
	if m.Check(ctx); changes != 1 {
		t.Fatalf("the same result must not re-run the intent objects")
	}
	policy, binding := intentProductPolicy(t)
	if err := reader.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if err := reader.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	if p := m.Check(ctx); p != "" || !state.InForce() || changes != 2 {
		t.Fatalf("with the shipped policy: problem %q, in force %v, changes %d", p, state.InForce(), changes)
	}
	m.ReleaseGroup = "example.com:other"
	if p := m.Check(ctx); !strings.Contains(p, "example.com:other") || state.InForce() || changes != 3 {
		t.Fatalf("a policy that names another release group: problem %q, in force %v", p, state.InForce())
	}
	m.ReleaseGroup = DefaultIntentReleaseGroup
	if err := reader.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: binding.Name}}); err != nil {
		t.Fatal(err)
	}
	m.Check(ctx)
	if m.Check(ctx); state.InForce() {
		t.Fatalf("a removed binding must take the policy out of force")
	}
}

func TestReservedNameObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-mine"}},
		&api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-x-leaf1-0123456789", Labels: map[string]string{api.IntentKindLabel: intentKindSubnet}}},
		&api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-held-x", Annotations: map[string]string{IntentReleasedByAnnotation: "Subnet/x/1"}}},
		&api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "vpc-blue"}},
		&api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "blue"}},
	).Build()
	got, err := ReservedNameObjects(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "SwitchVLAN/subnet-mine,SwitchVRF/vpc-blue" {
		t.Fatalf("got %v", got)
	}
}

// A selected mapping is verified against the Subnet's recorded device
// objects (verifySubnetMapping), so a change of the record must recompile
// the switch.
func TestSubnetAllocationChangedSeesRecordedDeviceObjects(t *testing.T) {
	o := &api.Subnet{}
	n := o.DeepCopy()
	n.Status.DeviceObjects = []api.IntentDeviceObject{{Kind: "SwitchVLANVNI", Name: "m", Switch: "s", UID: "u"}}
	if !subnetAllocationChanged.Update(event.UpdateEvent{ObjectOld: o, ObjectNew: n}) {
		t.Fatalf("a new recorded SwitchVLANVNI must pass")
	}
	if subnetAllocationChanged.Update(event.UpdateEvent{ObjectOld: n, ObjectNew: n.DeepCopy()}) {
		t.Fatalf("an unchanged status must not pass")
	}
}
