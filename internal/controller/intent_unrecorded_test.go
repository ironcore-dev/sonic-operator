// SPDX-License-Identifier: Apache-2.0

package controller

// A product the compiler created but could not record (a crash, a failed
// status write, a conflict) was once only taken back while takeable() held: no
// finalizer but sonic.k8c.io/intent-vlan, and a spec exactly equal to what the
// compiler would write now. Other controllers of the same manager change the
// object within seconds (the per-kind NetworkReconciler adds the finalizer
// sonic.k8c.io/network-recovery and its annotations, network_controller.go
// "TargetBound"), and the desired spec changes with inputs that are not the
// object's (tunnel source address -> route distinguisher, VPC prefixes ->
// SwitchBGP prefixes, External importPrefixes/address). The object then
// froze its switch for its own intent object, forever. Now the compiler
// announces each creation in the owner's status first (status.creating) and
// takes an announced object back (ownCreation), and the manager's own
// finalizers do not keep an object from being taken.

import (
	"context"
	"errors"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// failingRecordClient returns a client that fails, once, the status write of
// a Subnet or External that records device objects: the write at the end of
// a reconcile, after the products were created (a crash, a conflict with a
// concurrent edit of the intent object, an API server hiccup).
func failingRecordClient(base client.WithWatch) client.Client {
	failed := false
	return interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !failed && sub == "status" {
				var records bool
				switch o := obj.(type) {
				case *api.Subnet:
					records = len(o.Status.DeviceObjects) > 0
				case *api.External:
					records = len(o.Status.DeviceObjects) > 0
				}
				if records {
					failed = true
					return apierrors.NewConflict(api.GroupVersion.WithResource("subnets").GroupResource(), obj.GetName(), errors.New("the object has been modified (simulated)"))
				}
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
}

var _ = Describe("Intent: an unrecorded product of the compiler itself", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	fabric := func(sw, ip string, vpcs ...string) {
		GinkgoHelper()
		labels := map[string]string{}
		for _, v := range vpcs {
			labels[v] = "y"
		}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(ip), EVPNNVO: "nvo"}})).To(Succeed())
	}
	compiler := func(cl client.Client, vlanMin uint32) *IntentCompiler {
		GinkgoHelper()
		c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: vlanMin, VLANMax: vlanMin + 9, VNIMin: 7800000 + vlanMin, VNIMax: 7800009 + vlanMin, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	withWatch := func() client.WithWatch {
		GinkgoHelper()
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return w
	}
	getSubnet := func(name string) *api.Subnet {
		GinkgoHelper()
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
		return s
	}
	// setup creates a VPC and a Subnet with one attachment and runs the first
	// reconcile with a status write that fails after the products exist.
	setup := func(prefix, sw, ip string, vlanMin uint32) (*IntentCompiler, string) {
		GinkgoHelper()
		fabric(sw, ip, prefix+"-a")
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{prefix + "-a": "y"}}}})).To(Succeed())
		good := compiler(k8sClient, vlanMin)
		_, err := (&VPCReconciler{good}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: prefix + "-a"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-a1"}, Spec: api.SubnetSpec{VPC: prefix + "-a", Prefix: "10.231.1.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		crashing := compiler(failingRecordClient(withWatch()), vlanMin)
		_, err = (&SubnetReconciler{crashing}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: prefix + "-a1"}})
		Expect(err).To(HaveOccurred(), "the simulated failure of the final status write")
		name := subnetProductName(prefix+"-a1", sw)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).To(Succeed())
		Expect(getSubnet(prefix + "-a1").Status.DeviceObjects).To(BeEmpty())
		return good, name
	}
	expectRecovered := func(c *IntentCompiler, subnet, sw, name string) {
		GinkgoHelper()
		By("the tenant adds a second port on the switch")
		s := getSubnet(subnet)
		s.Spec.Attachments = append(s.Spec.Attachments, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet2"})
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		for range 3 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: subnet}})
			Expect(err).NotTo(HaveOccurred())
		}
		s = getSubnet(subnet)
		cond := meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)
		vni := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, vni)).To(Succeed())
		ok, err := verifySubnetMapping(ctx, k8sClient, sw, vni)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue(), "the Subnet's own SwitchVLANVNI is never verified, so no mappingSelector selects it (condition: %v)", cond)
		Expect(s.Status.DeviceObjects).To(ContainElement(HaveField("UID", vni.UID)),
			"the compiler's own SwitchVLANVNI is never recorded; switch %s is frozen for the Subnet: %v", sw, cond)
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
		Expect(v.Spec.Members).To(ContainElement(HaveField("InterfaceName", "Ethernet2")), "the new attachment never reaches the switch")
	}

	It("is taken back after the per-kind NetworkReconciler bound it (finalizer sonic.k8c.io/network-recovery)", func() {
		const sw = "zzf1-leaf"
		c, name := setup("zzf1", sw, "10.255.231.1", 3610)
		By("the manager's NetworkReconciler binds the SwitchVLANVNI, as network_controller.go does before its first write")
		vni := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, vni)).To(Succeed())
		if vni.Annotations == nil {
			vni.Annotations = map[string]string{}
		}
		vni.Annotations[networkTargetAnnotation] = "bound"
		vni.Annotations[networkRequestAnnotation] = "{}"
		controllerutil.AddFinalizer(vni, networkRecoveryFinalizer)
		Expect(k8sClient.Update(ctx, vni)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, vni))).To(Succeed())
			controllerutil.RemoveFinalizer(vni, networkRecoveryFinalizer)
			_ = k8sClient.Update(ctx, vni)
		})
		expectRecovered(c, "zzf1-a1", sw, name)
	})

	It("is taken back after the switch's VTEP address changed (route distinguisher)", func() {
		const sw = "zzf2-leaf"
		c, name := setup("zzf2", sw, "10.255.232.1", 3620)
		By("the underlay's VTEP is re-addressed while the product is unrecorded")
		t := &api.SwitchVXLANTunnel{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw + "-vtep"}, t)).To(Succeed())
		t.Spec.SourceAddress = "10.255.232.9"
		Expect(k8sClient.Update(ctx, t)).To(Succeed())
		expectRecovered(c, "zzf2-a1", sw, name)
	})
})

// With the shipped policy nobody but the manager can remove an unrecorded
// product, so the compiler must take it back itself.
var _ = Describe("Intent: an unrecorded product with the shipped policy", Ordered, func() {
	var manager client.Client
	var managerCfg *rest.Config
	var policyObjs []client.Object
	probe := func() *api.SwitchVLAN {
		return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-zzp-probe"},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "zzp-probe"}, VLANID: 4092, ManagementPolicy: api.VLANManagementPolicyObserve}}
	}
	BeforeAll(func() {
		ensureSwitchConfigNamespace()
		u, err := testEnv.AddUser(envtest.User{Name: intentManagerUser, Groups: []string{"system:masters"}}, cfg)
		Expect(err).NotTo(HaveOccurred())
		managerCfg = u.Config()
		manager, err = client.New(managerCfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		policy, binding := intentProductPolicy(GinkgoT())
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		policyObjs = []client.Object{binding, policy}
		Eventually(func() error {
			err := k8sClient.Create(ctx, probe())
			if err == nil {
				_ = manager.Delete(ctx, probe())
				return errNotYet
			}
			return nil
		}, 30*time.Second).Should(Succeed())
	})
	AfterAll(func() {
		for _, obj := range policyObjs {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
		Eventually(func() error {
			if err := k8sClient.Create(ctx, probe()); err != nil {
				return err
			}
			return k8sClient.Delete(ctx, probe())
		}, 30*time.Second).Should(Succeed())
	})

	It("can be cleaned up without deleting the tenant's Subnet", func() {
		const sw = "zzp1-leaf"
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzp1-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.233.1", EVPNNVO: "nvo"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzp1-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzp1-a": "y"}}}})).To(Succeed())
		mk := func(cl client.Client) *IntentCompiler {
			c := &IntentCompiler{Client: cl, APIReader: manager, VLANMin: 3630, VLANMax: 3639, VNIMin: 7803630, VNIMax: 7803639, RouteTargetASN: 65000, ProductPolicy: NewProductPolicyState("")}
			Expect(c.Validate()).To(Succeed())
			return c
		}
		good := mk(manager)
		_, err := (&VPCReconciler{good}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzp1-a"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzp1-a1"}, Spec: api.SubnetSpec{VPC: "zzp1-a", Prefix: "10.233.1.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		mw, err := client.NewWithWatch(managerCfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		_, err = (&SubnetReconciler{mk(failingRecordClient(mw))}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzp1-a1"}})
		Expect(err).To(HaveOccurred())
		name := subnetProductName("zzp1-a1", sw)
		vni := &api.SwitchVLANVNI{}
		Expect(manager.Get(ctx, client.ObjectKey{Name: name}, vni)).To(Succeed())
		By("the manager's NetworkReconciler binds it")
		vni.Annotations = map[string]string{networkTargetAnnotation: "bound", networkRequestAnnotation: "{}"}
		controllerutil.AddFinalizer(vni, networkRecoveryFinalizer)
		Expect(manager.Update(ctx, vni)).To(Succeed())
		for range 3 {
			_, err := (&SubnetReconciler{good}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzp1-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		By("the orphan sweeper leaves it (its owner is live)")
		sweeper := &IntentOrphanReconciler{Client: manager, APIReader: manager, Kind: "VLANVNI", Policy: good.ProductPolicy, Lock: good.PortLock()}
		_, err = sweeper.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzp1-a1"}, s)).To(Succeed())
		Expect(manager.Get(ctx, client.ObjectKey{Name: name}, vni)).To(Succeed())
		recorded := slices.ContainsFunc(s.Status.DeviceObjects, func(d api.IntentDeviceObject) bool { return d.UID == vni.UID })
		adminDelete := k8sClient.Delete(ctx, vni)
		Expect(recorded || adminDelete == nil).To(BeTrue(),
			"the Subnet's switch is frozen by its own unrecorded SwitchVLANVNI (condition %v) and an administrator may not delete it: %v",
			meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled), adminDelete)
	})
})
