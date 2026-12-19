// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The rollout withdraws a release the manager has not sent while an MLAG
// peer may be changing. When the delivery has just recorded and sent the
// release and the cache still shows it unsent, the step reads the switch
// without the cache first, and does not withdraw it (#156).
func TestRolloutDoesNotWithdrawAReleaseTheCacheShowsUnsent(t *testing.T) {
	setup := func() (*stepFixture, *api.FabricRolloutStatus) {
		f := newStepFixture(t, api.FabricRollout{})
		f.converged("x", nil)
		f.converged("s", nil)
		f.mlag("x", "s")
		// x was sent its generation and has not applied it yet, so it may
		// be changing whatever the manager sends.
		f.written("x", "R1", true)
		f.written("s", "R1", false)
		for _, name := range []string{"x", "s"} {
			f.in.configs[name].Namespace = api.SwitchConfigNamespace
		}
		prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}}
		return f, prev
	}
	released := func(st *api.FabricRolloutStatus) bool {
		return slices.ContainsFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return r.Switch == "s" })
	}

	// What the cache shows is withdrawn when it is current.
	f, prev := setup()
	if st := f.step(prev); released(st) {
		t.Fatalf("an unsent release next to a changing peer was not withdrawn: %+v", st)
	}

	// The API server has the send recorded; the cache lags behind it.
	f, prev = setup()
	sent := f.in.configs["s"].DeepCopy()
	sent.Status.AttemptedGeneration = sent.Generation
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sent, f.in.members["s"].DeepCopy()).WithStatusSubresource(sent).Build()
	r := &FabricRolloutReconciler{Client: c, APIReader: c}
	if err := r.confirmUnsent(t.Context(), &f.in, prev); err != nil {
		t.Fatal(err)
	}
	if st := f.step(prev); !released(st) {
		t.Fatalf("a release that was sent was withdrawn because the cache lagged: %+v", st)
	}
}
