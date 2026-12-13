// SPDX-License-Identifier: Apache-2.0

package controller

// Liveness of the intent compiler after failed status writes, stale caches
// and a foreground deletion without the intent finalizer.

import (
	"context"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// laggingCache returns a client whose List does not yet show the objects
// with the given UIDs: an informer cache that has not delivered their create
// events (writeProducts and frozenSwitches list device objects from the
// cache).
func laggingCache(base client.WithWatch, hidden map[types.UID]bool) client.Client {
	return interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				return err
			}
			var keep []runtime.Object
			for _, it := range items {
				if !hidden[it.(client.Object).GetUID()] {
					keep = append(keep, it)
				}
			}
			return meta.SetList(list, keep)
		},
	})
}

var _ = Describe("Intent liveness", func() {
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
		c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: vlanMin, VLANMax: vlanMin + 9, VNIMin: 7800000 + vlanMin, VNIMax: 7800009 + vlanMin, RouteTargetASN: 65000,
			ProductPolicy: NewProductPolicyState("")}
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
	vpcAndSubnet := func(prefix, sw, ip, cidr string, c *IntentCompiler) {
		GinkgoHelper()
		fabric(sw, ip, prefix+"-a")
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{prefix + "-a": "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: prefix + "-a"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-a1"}, Spec: api.SubnetSpec{VPC: prefix + "-a", Prefix: api.NetworkPrefix(cidr),
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
	}

	// A tenant may remove its Subnet's finalizer (the trust rule says so),
	// then deletes the Subnet in the foreground. The garbage collector
	// deletes the SwitchVLAN, whose intent-vlan finalizer keeps it; it waits
	// for it (blockOwnerDeletion). finalizeSubnet returns at once without the
	// Subnet finalizer, and the orphan sweeper skips the SwitchVLAN because
	// the Subnet still exists and records it. Nobody ever drops the
	// SwitchVLAN's finalizer: the Subnet and the SwitchVLAN hang in
	// Terminating forever (with the policy an administrator may not touch the
	// SwitchVLAN either).
	It("finishes a foreground deletion of a Subnet whose tenant removed the intent finalizer", func() {
		const sw = "zzg1-leaf"
		c := compiler(k8sClient, 3650)
		vpcAndSubnet("zzg1", sw, "10.255.241.1", "10.241.1.0/24", c)
		for range 2 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg1-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		s := getSubnet("zzg1-a1")
		Expect(recordedVLANMembers(s)[sw]).To(HaveLen(1))
		By("the tenant removes the finalizer and deletes its Subnet in the foreground")
		controllerutil.RemoveFinalizer(s, intentSubnetFinalizer)
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		Expect(k8sClient.Delete(ctx, s, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		By("the garbage collector deletes the dependents first")
		name := subnetProductName("zzg1-a1", sw)
		Expect(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		Expect(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		sweeper := &IntentOrphanReconciler{Client: k8sClient, APIReader: k8sClient, Kind: compileKindVLAN, Policy: c.ProductPolicy, Lock: c.PortLock()}
		for range 3 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg1-a1"}})
			Expect(err).NotTo(HaveOccurred())
			_, err = sweeper.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		v := &api.SwitchVLAN{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)
		if err == nil {
			DeferCleanup(func() {
				if k8sClient.Get(ctx, client.ObjectKey{Name: name}, v) == nil {
					controllerutil.RemoveFinalizer(v, intentVLANFinalizer)
					_ = k8sClient.Update(ctx, v)
				}
			})
			Expect(v.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(v.Finalizers).NotTo(ContainElement(intentVLANFinalizer),
				"the deleted SwitchVLAN keeps its intent finalizer forever, so the foreground deletion of Subnet zzg1-a1 never completes (Subnet finalizers %v)", getSubnet("zzg1-a1").Finalizers)
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
		}
		By("the Subnet's VLAN and recorded port stay held by a placeholder")
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		Expect(slices.ContainsFunc(vlans.Items, func(h api.SwitchVLAN) bool {
			return holdsVLAN(s, sw, s.Status.VLANID, recordedVLANMembers(s)[sw], &h)
		})).To(BeTrue(), "no SwitchVLAN holds VLAN %d with Ethernet1 on %s", s.Status.VLANID, sw)
	})

	// With a squatted product name the product is created under
	// generateName. When the final status write fails and the next reconcile
	// lists device objects from a cache that has not seen the create yet, a
	// second SwitchVLAN with the same VLAN ID is created for the same Subnet
	// on the same switch (a deterministic name would have failed with
	// AlreadyExists). From then on both unrecorded claimants are "takeable",
	// so the switch is not frozen; writeProducts takes one and the other
	// blocks it as a foreign claim of the same VLAN ID: the Subnet never
	// records a SwitchVLAN on the switch, and nobody removes the extra one
	// (the orphan sweeper skips it because its owner is live; with the policy
	// nobody else may delete it).
	It("never creates two SwitchVLANs for one Subnet on one switch under generateName", func() {
		const sw = "zzg2-leaf"
		c := compiler(k8sClient, 3660)
		vpcAndSubnet("zzg2", sw, "10.255.242.1", "10.242.1.0/24", c)
		By("somebody else's object has the product name (without the policy anybody; with it: the predecessor's released SwitchVLAN, see R8)")
		name := subnetProductName("zzg2-a1", sw)
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "zzg2-elsewhere"}, VLANID: 4001, ManagementPolicy: api.VLANManagementPolicyObserve}})).To(Succeed())
		_, err := (&SubnetReconciler{compiler(failingRecordClient(withWatch()), 3660)}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg2-a1"}})
		Expect(err).To(HaveOccurred())
		s := getSubnet("zzg2-a1")
		hidden := map[types.UID]bool{}
		mine := func() []api.SwitchVLAN {
			list := &api.SwitchVLANList{}
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			var out []api.SwitchVLAN
			for _, v := range list.Items {
				if v.Spec.SwitchRef.Name == sw && v.Spec.VLANID == s.Status.VLANID {
					out = append(out, v)
				}
			}
			return out
		}
		for _, v := range mine() {
			hidden[v.UID] = true
		}
		vnis := &api.SwitchVLANVNIList{}
		Expect(k8sClient.List(ctx, vnis)).To(Succeed())
		for _, m := range vnis.Items {
			if m.Spec.SwitchRef.Name == sw {
				hidden[m.UID] = true
			}
		}
		Expect(hidden).To(HaveLen(2))
		By("the retry runs on a cache that has not seen the creates yet")
		_, _ = (&SubnetReconciler{compiler(laggingCache(withWatch(), hidden), 3660)}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg2-a1"}})
		By("then the cache catches up")
		for range 3 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg2-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		s = getSubnet("zzg2-a1")
		var names []string
		for _, v := range mine() {
			names = append(names, v.Name)
		}
		cond := meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)
		Expect(names).To(HaveLen(1), "Subnet zzg2-a1 has %d SwitchVLANs with VLAN %d on %s: %s; status.deviceObjects %v; Compiled %v", len(names), s.Status.VLANID, sw, strings.Join(names, ", "), s.Status.DeviceObjects, cond)
		Expect(s.Status.DeviceObjects).To(ContainElement(HaveField("Kind", "SwitchVLAN")), "the Subnet never records a SwitchVLAN on %s: %v", sw, cond)
	})

	// After a VPC's status is lost, the VPC gets a new VRF name, and the
	// switch where its old SwitchVRF still is is frozen for it: no new VRF
	// there. An External on that switch must not move its interface, BGP
	// instance and peer into the new VRF, which does not exist on the switch.
	It("keeps an External as it is while its VPC records no SwitchVRF on its switch", func() {
		const sw = "zzg3-leaf"
		c := compiler(k8sClient, 3670)
		fabric(sw, "10.255.243.1", "zzg3-a")
		Expect(k8sClient.Create(ctx, &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65100, RouterID: "10.253.243.1"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzg3-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzg3-a": "y"}}}})).To(Succeed())
		reconcileVPC := func() {
			GinkgoHelper()
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg3-a"}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileExternal := func() {
			GinkgoHelper()
			_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzg3-e"}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileVPC()
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "zzg3-e"}, Spec: api.ExternalSpec{VPC: "zzg3-a", Switch: sw, InterfaceName: "Ethernet9",
			Address: "192.0.2.40/31", Peer: api.ExternalPeer{Address: "192.0.2.41", ASN: 64999}}})).To(Succeed())
		for range 2 {
			reconcileExternal()
		}
		ext := &api.External{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzg3-e"}, ext)).To(Succeed())
		Expect(ext.Status.DeviceObjects).NotTo(BeEmpty())
		versions := map[string]string{}
		for _, obj := range deviceObjectsOf(&ext.Status) {
			versions[obj.GetObjectKind().GroupVersionKind().Kind+"/"+obj.GetName()] = obj.GetResourceVersion()
		}

		By("the VPC's status is lost: the switch is frozen for it, its new VRF is not created")
		vpc := &api.VPC{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzg3-a"}, vpc)).To(Succeed())
		vpc.Status = api.VPCStatus{}
		Expect(k8sClient.Status().Update(ctx, vpc)).To(Succeed())
		reconcileVPC()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzg3-a"}, vpc)).To(Succeed())
		Expect(vpcRecordsVRF(vpc, sw)).To(BeFalse())

		reconcileExternal()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzg3-e"}, ext)).To(Succeed())
		cond := meta.FindStatusCondition(ext.Status.Conditions, api.IntentConditionCompiled)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(intentReasonPending), "%v", cond)
		for _, obj := range deviceObjectsOf(&ext.Status) {
			key := obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
			Expect(obj.GetResourceVersion()).To(Equal(versions[key]), "%s was changed while its VPC has no VRF on %s", key, sw)
		}
	})

})

// deviceObjectsOf reads the device objects an intent status records, with
// their kind set.
func deviceObjectsOf(status *api.IntentStatus) []client.Object {
	GinkgoHelper()
	var out []client.Object
	for _, d := range status.DeviceObjects {
		obj, _ := compileObjects(strings.TrimPrefix(d.Kind, "Switch"))
		Expect(obj).NotTo(BeNil(), "kind %s", d.Kind)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: d.Name}, obj)).To(Succeed())
		obj.GetObjectKind().SetGroupVersionKind(api.GroupVersion.WithKind(d.Kind))
		out = append(out, obj)
	}
	return out
}
