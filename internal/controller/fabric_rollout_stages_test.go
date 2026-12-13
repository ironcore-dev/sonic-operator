// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The compiler and the rollout end to end: an MLAG pair split across stages
// gets a fix after the later-stage member rolled back.
var _ = Describe("Fabric staged rollout across stages", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("rolls out a fix after the later-stage MLAG member rolled back", func() {
		now := time.Now().Add(time.Hour)
		const f = "xstage"
		a, b := f+"-a", f+"-b"
		compile := func(sws ...string) {
			GinkgoHelper()
			for _, sw := range sws {
				_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		step := func() *api.FabricRolloutStatus {
			GinkgoHelper()
			_, err := (&FabricRolloutReconciler{Client: k8sClient, Now: func() time.Time { return now }}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: f}})
			Expect(err).NotTo(HaveOccurred())
			fab := &api.Fabric{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: f}, fab)).To(Succeed())
			return fab.Status.Rollout
		}
		sc := func(sw string) *api.SwitchConfig {
			GinkgoHelper()
			o := &api.SwitchConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, o)).To(Succeed())
			return o
		}
		setStatus := func(sw string, ok bool) {
			GinkgoHelper()
			o := sc(sw)
			o.Status.AttemptedGeneration = o.Generation
			if ok {
				o.Status.AppliedGeneration = o.Generation
				for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
					meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: o.Generation})
				}
			} else {
				o.Status.FailedGeneration = o.Generation
				meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: api.SwitchConfigReasonRolledBack, ObservedGeneration: o.Generation})
			}
			Expect(k8sClient.Status().Update(ctx, o)).To(Succeed())
		}
		change := func(vrf string, sws ...string) {
			GinkgoHelper()
			for _, sw := range sws {
				Expect(k8sClient.Create(ctx, &api.SwitchVRF{
					ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + strings.ToLower(vrf)},
					Spec: api.SwitchVRFSpec{NetworkResourceSpec: api.NetworkResourceSpec{
						SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage,
					}, Name: "Vrf" + vrf},
				})).To(Succeed())
			}
		}

		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: f}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{
			Stages: []api.FabricRolloutStage{{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}}},
		}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: a, Labels: map[string]string{api.FabricLabel: f, "canary": "true"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: b, Labels: map[string]string{api.FabricLabel: f}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: f + "-mlag"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: a}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: b},
			LocalAddress: "10.0.0.1", PeerAddress: "10.0.0.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}})).To(Succeed())
		change("Base", a, b)
		compile(a, b)
		setStatus(a, true)
		setStatus(b, true)
		Expect(step().Phase).To(Equal(api.FabricRolloutComplete))

		By("rolling out New: canary a applies, b rolls back")
		change("New", a, b)
		compile(a, b)
		Expect(step().Batch).To(HaveLen(1))
		compile(a, b)
		setStatus(a, true)
		Expect(releaseNames(step().Batch)).To(Equal([]string{b}))
		compile(a, b)
		setStatus(b, false)
		st := step()
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonFailed))

		By("resuming and rolling out the fix for both")
		fab := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: f}, fab)).To(Succeed())
		fab.Spec.Rollout.Resume = "1"
		Expect(k8sClient.Update(ctx, fab)).To(Succeed())
		step()
		change("Fix", a, b)
		for range 5 {
			compile(a, b)
			st = step()
			if len(st.Batch) > 0 {
				return
			}
		}
		Fail("the fix is never released: " + string(st.Phase) + "/" + st.Reason + ": " + st.Message)
	})
})
