// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestIntentProductChanged(t *testing.T) {
	compiled := metav1.Condition{Type: ConditionCompiled, Status: metav1.ConditionTrue, Reason: "Compiled", Message: "ok", ObservedGeneration: 1}
	base := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: "m", Generation: 1, Labels: map[string]string{"a": "b"}}}
	base.Status.Conditions = []metav1.Condition{compiled}
	vlan := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "v", Generation: 1}}
	vlan.Status.Conditions = []metav1.Condition{compiled}
	change := func(obj client.Object, f func(client.Object)) client.Object {
		out := obj.DeepCopyObject().(client.Object)
		f(out)
		return out
	}
	cases := []struct {
		name string
		old  client.Object
		new  client.Object
		want bool
	}{
		{"spec", base, change(base, func(o client.Object) { o.SetGeneration(2) }), true},
		{"labels", base, change(base, func(o client.Object) { o.SetLabels(map[string]string{"a": "c"}) }), true},
		{"annotations", base, change(base, func(o client.Object) { o.SetAnnotations(map[string]string{IntentReleasedByAnnotation: "x"}) }), true},
		{"owner references", base, change(base, func(o client.Object) { o.SetOwnerReferences([]metav1.OwnerReference{{Name: "x"}}) }), true},
		{"deletion", base, change(base, func(o client.Object) { now := metav1.Now(); o.SetDeletionTimestamp(&now) }), true},
		{"Compiled condition", base, change(base, func(o client.Object) {
			o.(*api.SwitchVLANVNI).Status.Conditions[0].Message = "other"
		}), true},
		{"Applied condition added", base, change(base, func(o client.Object) {
			o.(*api.SwitchVLANVNI).Status.Conditions = append(o.(*api.SwitchVLANVNI).Status.Conditions, metav1.Condition{Type: ConditionApplied, Status: metav1.ConditionTrue})
		}), true},
		{"SwitchVLAN Applied condition", vlan, change(vlan, func(o client.Object) {
			o.(*api.SwitchVLAN).Status.Conditions = append(o.(*api.SwitchVLAN).Status.Conditions, metav1.Condition{Type: ConditionApplied, Status: metav1.ConditionFalse})
		}), true},
		{"other status only", base, change(base, func(o client.Object) {
			s := &o.(*api.SwitchVLANVNI).Status
			s.Exists, s.ConfigurationVerified, s.ObservedGeneration = true, true, 1
		}), false},
		{"transition time only", base, change(base, func(o client.Object) {
			o.(*api.SwitchVLANVNI).Status.Conditions[0].LastTransitionTime = metav1.Now()
		}), false},
		{"another condition", base, change(base, func(o client.Object) {
			o.(*api.SwitchVLANVNI).Status.Conditions = append(o.(*api.SwitchVLANVNI).Status.Conditions, metav1.Condition{Type: "Synced", Status: metav1.ConditionTrue})
		}), false},
		{"resource version only", vlan, change(vlan, func(o client.Object) { o.SetResourceVersion("9") }), false},
	}
	for _, c := range cases {
		if got := intentProductChanged.Update(event.UpdateEvent{ObjectOld: c.old, ObjectNew: c.new}); got != c.want {
			t.Errorf("%s: got %t, want %t", c.name, got, c.want)
		}
	}
	if !intentProductChanged.Create(event.CreateEvent{Object: base}) || !intentProductChanged.Delete(event.DeleteEvent{Object: base}) {
		t.Errorf("creation and deletion must pass")
	}
}

// TestFinalizing: a deleted Subnet is finalized while it carries the intent
// finalizer, or records device objects and has not been finalized.
func TestFinalizing(t *testing.T) {
	now := metav1.Now()
	deleted := func(finalizers []string, devices bool, finalized bool) *api.Subnet {
		s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "s", DeletionTimestamp: &now, Finalizers: finalizers}}
		if devices {
			s.Status.DeviceObjects = []api.IntentDeviceObject{{Kind: "SwitchVLAN", Name: "v", UID: "u"}}
		}
		if finalized {
			s.Status.Conditions = []metav1.Condition{{Type: api.SubnetConditionFinalized, Status: metav1.ConditionTrue, Reason: api.SubnetConditionFinalized}}
		}
		return s
	}
	cases := []struct {
		name string
		s    *api.Subnet
		want bool
	}{
		{"live", &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "s", Finalizers: []string{intentSubnetFinalizer}}}, false},
		{"intent finalizer", deleted([]string{intentSubnetFinalizer}, true, true), true},
		{"device objects", deleted([]string{"tenant.example.com/keep"}, true, false), true},
		{"finalized", deleted([]string{"tenant.example.com/keep"}, true, true), false},
		{"nothing", deleted([]string{"tenant.example.com/keep"}, false, false), false},
	}
	for _, c := range cases {
		if got := finalizing(c.s); got != c.want {
			t.Errorf("%s: got %t, want %t", c.name, got, c.want)
		}
	}
}
