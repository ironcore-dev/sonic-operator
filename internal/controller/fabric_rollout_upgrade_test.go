// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// A batch entry stored by an earlier build carries switchGeneration. That
// build kept a release whose Switch's generation changed since in its batch
// (here spec.configDelivery Push -> Switchlet -> Push, each seen by a step:
// that build did not make switchlet sticky). The first step of this build
// converts it to switchlet, so the release stays in its batch, and clears
// the field.
func TestRolloutConvertsTheSwitchGenerationOfAStoredRelease(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.converged("t", nil)
	f.written("s", "R1", false)
	f.in.members["s"].Generation = 3 // released at generation 1, flipped twice since
	stored := fmt.Sprintf(`{"phase":"Progressing","batchNumber":1,"batchStartedAt":%q,"batch":[{"switch":"s","revision":%q,"switchGeneration":1}]}`,
		f.in.now.Format(time.RFC3339), unitRevision("R1"))
	prev := &api.FabricRolloutStatus{}
	if err := json.Unmarshal([]byte(stored), prev); err != nil {
		t.Fatal(err)
	}
	f.pending("s", "R2")
	f.pending("t", "R2")
	st := f.step(prev)
	if !containsRelease(st.Batch, "s", unitRevision("R1")) {
		t.Fatalf("the stored release recorded switchGeneration 1 and the Switch is at generation 3, so the earlier build kept it in its batch; "+
			"after the upgrade it leaves as never sent: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if r := st.Batch[0]; !r.Switchlet || r.SwitchGeneration != 0 {
		t.Fatalf("want the release converted to switchlet and switchGeneration cleared: %+v", r)
	}

	// A release whose Switch did not change since is not converted.
	f = newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.written("s", "R1", false)
	prev = &api.FabricRolloutStatus{}
	if err := json.Unmarshal([]byte(stored), prev); err != nil {
		t.Fatal(err)
	}
	f.pending("s", "R2")
	if st := f.step(prev); containsRelease(st.Batch, "s", unitRevision("R1")) {
		t.Fatalf("an unchanged Switch's never-sent release leaves its batch when superseded: %v", releaseNames(st.Batch))
	}
}

// Against the real CRD: a Fabric status stored with batch entries carrying
// switchGeneration keeps the field (the API server prunes fields the schema
// does not know on read as well as on write), and a rollout step converts
// and clears it.
func TestRolloutStoredSwitchGenerationAgainstTheRealCRD(t *testing.T) {
	env := &envtest.Environment{
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}}
	if err := c.Create(ctx, fabric); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(api.GroupVersion.WithKind("Fabric"))
	if err := c.Get(ctx, client.ObjectKey{Name: "dc1"}, u); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(u.Object, map[string]any{
		"phase": "Progressing", "batchNumber": int64(1), "batchStartedAt": time.Now().UTC().Format(time.RFC3339),
		"batch": []any{map[string]any{"switch": "s", "revision": unitRevision("R1"), "switchGeneration": int64(1)}},
	}, "status", "rollout"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, u); err != nil {
		t.Fatalf("status write with switchGeneration: %v", err)
	}
	got := &api.Fabric{}
	if err := c.Get(ctx, client.ObjectKey{Name: "dc1"}, got); err != nil {
		t.Fatal(err)
	}
	if b := got.Status.Rollout.Batch; len(b) != 1 || b[0].SwitchGeneration != 1 {
		t.Fatalf("the CRD keeps switchGeneration for the conversion: %+v", b)
	}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
	if err := c.Create(ctx, sw); err != nil {
		t.Fatal(err)
	}
	// spec.configDelivery Push -> Switchlet -> Push since the release.
	for _, d := range []api.ConfigDelivery{api.ConfigDeliverySwitchlet, api.ConfigDeliveryPush} {
		sw.Spec.ConfigDelivery = d
		if err := c.Update(ctx, sw); err != nil {
			t.Fatal(err)
		}
	}
	// The released revision waits to be written.
	sw.Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: "dc1", Since: metav1.Now()}
	if err := c.Status().Update(ctx, sw); err != nil {
		t.Fatal(err)
	}
	r := &FabricRolloutReconciler{Client: c, APIReader: c, DeliversSwitchConfig: true}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "dc1"}}); err != nil {
		t.Fatalf("rollout step: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "dc1"}, got); err != nil {
		t.Fatal(err)
	}
	b := got.Status.Rollout.Batch
	if len(b) != 1 || b[0].SwitchGeneration != 0 || !b[0].Switchlet {
		t.Fatalf("after a step, want the release of s converted (the Switch is at generation %d) and switchGeneration cleared: %+v", sw.Generation, b)
	}
}
