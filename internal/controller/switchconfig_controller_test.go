// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("SwitchConfig compiler", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	newSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		return sw
	}
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	compile := func(r *SwitchConfigReconciler, sw string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
		Expect(err).NotTo(HaveOccurred())
	}
	switchConfig := func(sw string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
		return sc
	}
	condition := func(obj client.Object, conditionType string) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		return meta.FindStatusCondition(*compileSourceConditions(obj), conditionType)
	}
	newReconciler := func() *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
	}

	It("compiles the golden leaf fixture to an object the SwitchConfig schema accepts", func() {
		r := compileSwitchConfig(1, leafFixture().sources, fixtureResolver)
		sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "compiler-golden-leaf1", Namespace: api.SwitchConfigNamespace}, Spec: r.Spec}
		Expect(checkSwitchConfigLimits(&sc.Spec)).To(Succeed())
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
	})

	It("writes the SwitchConfig, the per-switch Secret, conditions and the size metric, and is idempotent", func() {
		const name = "compiler-leaf-a"
		sw := newSwitch(name)
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-snmp", Namespace: "default"},
			Data:       map[string][]byte{"community": []byte("public-ro-1"), "auth": []byte("auth-passphrase-1")},
		})).To(Succeed())
		ref := func(key string) api.HostSecretKeyReference {
			return api.HostSecretKeyReference{Namespace: "default", Name: name + "-snmp", Key: key}
		}
		system := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{
			NetworkResourceSpec: manage(name),
			SNMP: &api.SystemSNMP{Location: "rack 1", CommunitySecretRef: ptrTo(ref("community")),
				Users: []api.SystemSNMPUser{{Name: "monitor", SecurityLevel: "authNoPriv", AuthPasswordSecretRef: ref("auth")}}},
		}}
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf-a"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfA"}}
		orphanMapping := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name + "-vni"}, Spec: api.SwitchVLANVNISpec{
			NetworkResourceSpec: manage(name), Tunnel: "vtep", VLANID: 10, VNI: 10010, RouteDistinguisher: "10.0.0.1:10",
			ImportRouteTargets: []api.RouteIdentifier{"65000:10010"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10010"},
		}}
		otherSwitch := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-other-switch"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage("compiler-unrelated"), Name: "VrfB"}}
		for _, obj := range []client.Object{system, vrf, orphanMapping, otherSwitch} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}

		r := newReconciler()
		compile(r, name)

		By("writing one SwitchConfig owned by the Switch")
		sc := switchConfig(name)
		Expect(sc.Generation).To(Equal(int64(1)))
		Expect(sc.OwnerReferences).To(ConsistOf(HaveField("UID", sw.UID)))
		Expect(sc.Spec.SchemaVersion).To(Equal(int32(1)))
		Expect(sc.Spec.VRFs).To(Equal([]api.SwitchConfigVRF{{Name: "VrfA"}}))
		Expect(sc.Spec.VLANs).To(BeEmpty(), "the mapping without its tunnel is left out")
		Expect(sc.Spec.System.SNMP.CommunitySecretKey).To(Equal(api.SwitchSecretKey("snmp-community")))
		Expect(sc.Spec.System.SNMP.Users).To(ConsistOf(HaveField("AuthPasswordSecretKey", api.SwitchSecretKey("snmp-monitor-auth"))))

		By("copying referenced values into the switch's own Secret")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, secret)).To(Succeed())
		Expect(secret.Data).To(Equal(map[string][]byte{"snmp-community": []byte("public-ro-1"), "snmp-monitor-auth": []byte("auth-passphrase-1")}))
		Expect(secret.OwnerReferences).To(ConsistOf(HaveField("UID", sw.UID)))

		By("reporting Compiled and Applied on each source object")
		Expect(condition(vrf, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
		Expect(condition(vrf, ConditionApplied)).To(HaveField("Reason", appliedReasonPending))
		Expect(condition(system, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
		invalid := condition(orphanMapping, ConditionCompiled)
		Expect(invalid.Status).To(Equal(metav1.ConditionFalse))
		Expect(invalid.Reason).To(Equal(compiledReasonDependencyMissing))
		Expect(condition(orphanMapping, ConditionApplied)).To(HaveField("Reason", appliedReasonNotCompiled))
		Expect(condition(otherSwitch, ConditionCompiled)).To(BeNil(), "objects of other switches are not touched")
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))

		By("exporting the compiled size")
		size, err := encodedSize(r.desiredSwitchConfig(sw, sc.Spec))
		Expect(err).NotTo(HaveOccurred())
		Expect(testutil.ToFloat64(switchConfigSizeBytes.WithLabelValues(name))).To(Equal(float64(size)))

		By("recompiling unchanged input without touching the SwitchConfig or Secret")
		compile(r, name)
		again := switchConfig(name)
		Expect(again.Generation).To(Equal(sc.Generation))
		Expect(again.ResourceVersion).To(Equal(sc.ResourceVersion))
		secretAgain := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secretAgain)).To(Succeed())
		Expect(secretAgain.ResourceVersion).To(Equal(secret.ResourceVersion))

		By("deriving Applied from the switch's reported generation")
		again.Status.AppliedGeneration = again.Generation
		again.Status.AttemptedGeneration = again.Generation
		Expect(k8sClient.Status().Update(ctx, again)).To(Succeed())
		compile(r, name)
		Expect(condition(vrf, ConditionApplied)).To(HaveField("Status", metav1.ConditionTrue))

		By("producing a new generation only when the input changes")
		Expect(k8sClient.Create(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf-c"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfC"}})).To(Succeed())
		compile(r, name)
		changed := switchConfig(name)
		Expect(changed.Generation).To(Equal(int64(2)))
		Expect(changed.Spec.VRFs).To(Equal([]api.SwitchConfigVRF{{Name: "VrfA"}, {Name: "VrfC"}}))
		Expect(condition(vrf, ConditionApplied)).To(HaveField("Reason", appliedReasonPending))

		By("pruning Secret keys the SwitchConfig no longer refers to")
		Expect(k8sClient.Delete(ctx, system)).To(Succeed())
		compile(r, name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secretAgain)).To(Succeed())
		Expect(secretAgain.Data).To(BeEmpty())
		Expect(switchConfig(name).Spec.System).To(BeNil())
	})

	It("keeps the previous SwitchConfig and marks Compiled=False above the size budget", func() {
		const name = "compiler-leaf-budget"
		sw := newSwitch(name)
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		r := newReconciler()
		compile(r, name)
		before := switchConfig(name)

		route := &api.SwitchStaticRoute{ObjectMeta: metav1.ObjectMeta{Name: name + "-route"}, Spec: api.SwitchStaticRouteSpec{
			NetworkResourceSpec: manage(name), VRF: "VrfA", Prefix: "0.0.0.0/0", NextHops: []api.StaticRouteNextHop{{Address: "192.0.2.1"}},
		}}
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		size, err := encodedSize(r.desiredSwitchConfig(sw, before.Spec))
		Expect(err).NotTo(HaveOccurred())
		r.SizeBudget = size + 10
		compile(r, name)

		after := switchConfig(name)
		Expect(after.Generation).To(Equal(before.Generation))
		Expect(after.Spec).To(Equal(before.Spec))
		c := condition(sw, ConditionCompiled)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(compiledReasonTooLarge))
		Expect(condition(route, ConditionCompiled)).To(HaveField("Reason", compiledReasonTooLarge))
		Expect(testutil.ToFloat64(switchConfigSizeBytes.WithLabelValues(name))).To(BeNumerically(">", r.SizeBudget))

		By("compiling again once the budget allows it")
		r.SizeBudget = 0
		compile(r, name)
		Expect(switchConfig(name).Spec.StaticRoutes).To(HaveLen(1))
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
	})

	It("waits without failing while the SwitchConfig namespace is missing", func() {
		const name = "compiler-leaf-no-namespace"
		sw := newSwitch(name)
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Namespace: "compiler-missing-namespace"}
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Reason", compiledReasonNamespaceMissing))
	})

	It("never takes over a Secret it did not create", func() {
		const name = "compiler-leaf-foreign-secret"
		sw := newSwitch(name)
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
			Data:       map[string][]byte{"unrelated": []byte("keep-me")},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())

		compile(newReconciler(), name)

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
		Expect(got.OwnerReferences).To(BeEmpty())
		Expect(got.Data).To(Equal(foreign.Data))
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Reason", compiledReasonSecretConflict))
		Expect(condition(vrf, ConditionCompiled)).To(HaveField("Status", metav1.ConditionFalse))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, &api.SwitchConfig{})).NotTo(Succeed())
	})

	It("polls referenced Secrets at the HostReconciler interval", func() {
		Expect(resyncAfter(compileResult{})).To(Equal(switchConfigResync))
		Expect(resyncAfter(compileResult{Secret: map[string][]byte{"snmp-community": []byte("x")}})).To(Equal(switchConfigSecretResync))
		Expect(resyncAfter(compileResult{Outcomes: map[string]compileOutcome{"System/s": {Reason: compiledReasonSecretUnavailable}}})).To(Equal(switchConfigSecretResync))
	})

	It("never emits a schema version the switch does not support", func() {
		const name = "compiler-leaf-schema"
		sw := newSwitch(name)
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		r := newReconciler()
		compile(r, name)
		sc := switchConfig(name)
		sc.Status.SupportedSchemaVersions = []int32{api.SwitchConfigSchemaVersion + 1}
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())

		Expect(k8sClient.Create(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrf-b"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(name), Name: "VrfB"}})).To(Succeed())
		compile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(sc.Generation))
		Expect(condition(sw, ConditionCompiled)).To(HaveField("Reason", compiledReasonUnsupportedSchema))
		Expect(condition(vrf, ConditionCompiled)).To(HaveField("Status", metav1.ConditionFalse))
	})
})
