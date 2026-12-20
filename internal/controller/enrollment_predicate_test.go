// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// A status wipe or forge, or a dropped window annotation, must be restored
// at once: until then /ztp answers 503, /enroll is refused, and a pending
// enrollment request reconciled meanwhile is denied. Neither changes the
// generation, so the enrollment controller also reconciles on a change of
// status.enrollment or of the window annotation, and on nothing else that
// its own condition writes change.
func TestEnrollmentReconcilesOnWindowChanges(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	base := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", Generation: 1}, Spec: api.SwitchSpec{ProvisioningGeneration: 1}}
	w := enrollment.NewWindowRecord(base, now, enrollment.DefaultWindow)
	w.Annotate(base)
	base.Status.Enrollment = w.Status()

	p := enrollmentPredicate()
	for _, tc := range []struct {
		name   string
		mutate func(*api.Switch)
		want   bool
	}{
		{"status wiped", func(sw *api.Switch) { sw.Status = api.SwitchStatus{} }, true},
		{"window extended in status", func(sw *api.Switch) {
			sw.Status.Enrollment.WindowExpiresAt = &metav1.Time{Time: now.Add(time.Hour)}
		}, true},
		{"annotation dropped", func(sw *api.Switch) { delete(sw.Annotations, enrollment.WindowAnnotation) }, true},
		{"annotation rewritten", func(sw *api.Switch) {
			enrollment.NewWindowRecord(sw, now.Add(time.Hour), enrollment.DefaultWindow).Annotate(sw)
		}, true},
		{"spec changed", func(sw *api.Switch) { sw.Generation++ }, true},
		{"condition written", func(sw *api.Switch) {
			meta.SetStatusCondition(&sw.Status.Conditions, metav1.Condition{Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionFalse, Reason: "Expired"})
		}, false},
		{"other annotation", func(sw *api.Switch) { sw.Annotations["example.com/note"] = "x" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := base.DeepCopy()
			tc.mutate(n)
			if got := p.Update(event.UpdateEvent{ObjectOld: base.DeepCopy(), ObjectNew: n}); got != tc.want {
				t.Errorf("reconcile = %v, want %v", got, tc.want)
			}
		})
	}
}
