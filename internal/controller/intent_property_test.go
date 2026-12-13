// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Random interleavings of what an attacker who may write device objects (no
// policy), a tenant who may write its Subnets' spec and metadata, and the
// compiler do. After every step:
//
//   - every member that a Subnet's status records, or that a SwitchVLAN its
//     status records as its product carries, is a port that an attachment of
//     that Subnet asked for at some time (a removed attachment stays, see
//     docs/usage/intent.md);
//   - no VLAN ID on a switch belongs to two VPCs: neither two live Subnets'
//     products, nor a live Subnet's product and a released SwitchVLAN or
//     placeholder of a gone Subnet of another VPC;
//   - no port on a switch is recorded or held for two VPCs.
//
// Seeded and bounded: a failure prints the seed and the steps.
var _ = Describe("Intent trust rule under random interleavings", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	for _, seed := range []uint64{1, 2, 3, 4} {
		It(fmt.Sprintf("keeps tenants apart (seed %d)", seed), func() {
			runIntentProperty(seed, 30)
		})
	}
})

func runIntentProperty(seed uint64, steps int) {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	p := fmt.Sprintf("pp%d-", seed)
	switches := []string{p + "s1", p + "s2"}
	vpcs := []string{p + "a", p + "b"}
	ports := []string{"Ethernet1", "Ethernet2", "Ethernet3", "Ethernet4"}
	base := uint32(3700 + 10*seed)
	c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: base, VLANMax: base + 5, VNIMin: 7700000 + base, VNIMax: 7700005 + base, RouteTargetASN: 65000}
	Expect(c.Validate()).To(Succeed())
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	tunnel := func(i int) *api.SwitchVXLANTunnel {
		return &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: switches[i] + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(switches[i]), Name: "vtep", SourceAddress: api.RedundancyIPv4(fmt.Sprintf("10.254.%d.%d", seed, i+1)), EVPNNVO: "nvo"}}
	}
	// VPC a selects both switches, VPC b only s1: an attachment of b on s2
	// is one b can never get.
	Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: switches[0], Labels: map[string]string{vpcs[0]: "y", vpcs[1]: "y"}}})).To(Succeed())
	Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: switches[1], Labels: map[string]string{vpcs[0]: "y"}}})).To(Succeed())
	for i := range switches {
		Expect(k8sClient.Create(ctx, tunnel(i))).To(Succeed())
	}
	for _, v := range vpcs {
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
		Expect(err).NotTo(HaveOccurred())
	}

	var log []string
	step := func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
	defer func() {
		if CurrentSpecReport().Failed() {
			GinkgoWriter.Printf("seed %d steps:\n  %s\n", seed, strings.Join(log, "\n  "))
		}
	}()
	asked := map[types.UID]map[string]bool{} // Subnet UID -> switch/port ever asked for
	vpcOf := map[types.UID]string{}          // Subnet UID -> VPC, also of gone Subnets
	subnetNames := []string{p + "n1", p + "n2", p + "n3", p + "n4"}
	ours := func(sw string) bool { return slices.Contains(switches, sw) }

	listSubnets := func() []api.Subnet {
		list := &api.SubnetList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var out []api.Subnet
		for _, s := range list.Items {
			if strings.HasPrefix(s.Name, p) {
				out = append(out, s)
			}
		}
		return out
	}
	remember := func(s *api.Subnet) {
		if asked[s.UID] == nil {
			asked[s.UID] = map[string]bool{}
		}
		vpcOf[s.UID] = s.Spec.VPC
		for _, a := range s.Spec.Attachments {
			asked[s.UID][a.Switch+"/"+a.InterfaceName] = true
		}
	}
	randomAttachments := func() []api.SubnetAttachment {
		var out []api.SubnetAttachment
		for range 1 + rng.IntN(2) {
			a := api.SubnetAttachment{Switch: switches[rng.IntN(2)], InterfaceName: ports[rng.IntN(len(ports))], Tagged: rng.IntN(3) == 0}
			if !slices.ContainsFunc(out, func(o api.SubnetAttachment) bool { return o.Switch == a.Switch && o.InterfaceName == a.InterfaceName }) {
				out = append(out, a)
			}
		}
		return out
	}
	reconcile := func(name string) {
		if _, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			step("  reconcile %s: %v", name, err)
		}
	}
	// gc plays the garbage collector for Subnets that are gone: it deletes
	// the device objects whose owner references name only gone owners.
	gc := func() {
		live := map[types.UID]bool{}
		for _, s := range listSubnets() {
			live[s.UID] = true
		}
		for _, kind := range []string{compileKindVLAN, "VLANVNI", "L3Interface"} {
			_, list := compileObjects(kind)
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			objs, _ := metaItems(list)
			for _, obj := range objs {
				refs := obj.GetOwnerReferences()
				if len(refs) == 0 || !ours(compileSourceSwitch(obj)) || !obj.GetDeletionTimestamp().IsZero() {
					continue
				}
				dead := true
				for _, r := range refs {
					if r.Kind != intentKindSubnet || live[r.UID] {
						dead = false
					}
				}
				if dead {
					step("  gc deletes %s %s", productDeviceKind(kind), obj.GetName())
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
				}
			}
		}
	}
	sweep := func() {
		for _, kind := range []string{compileKindVLAN, "VLANVNI", "L3Interface"} {
			_, list := compileObjects(kind)
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			objs, _ := metaItems(list)
			r := &IntentOrphanReconciler{Client: k8sClient, APIReader: k8sClient, Kind: kind, Lock: c.PortLock()}
			for _, obj := range objs {
				if ours(compileSourceSwitch(obj)) {
					if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: obj.GetName()}}); err != nil {
						step("  sweep %s: %v", obj.GetName(), err)
					}
				}
			}
		}
	}

	check := func() {
		GinkgoHelper()
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		vnis := &api.SwitchVLANVNIList{}
		Expect(k8sClient.List(ctx, vnis)).To(Succeed())
		type key struct {
			sw   string
			vlan uint32
		}
		vlanOwner := map[key]string{}
		portOwner := map[string]string{}
		claimVLAN := func(sw string, vlan uint32, vpc, what string) {
			GinkgoHelper()
			k := key{sw, vlan}
			if o, ok := vlanOwner[k]; ok && o != vpc {
				Fail(fmt.Sprintf("seed %d: VLAN %d on %s belongs to VPC %s and VPC %s (%s)", seed, vlan, sw, o, vpc, what))
			}
			vlanOwner[k] = vpc
		}
		claimPort := func(sw, port, vpc, what string) {
			GinkgoHelper()
			k := sw + "/" + port
			if o, ok := portOwner[k]; ok && o != vpc {
				Fail(fmt.Sprintf("seed %d: port %s is held for VPC %s and VPC %s (%s)", seed, k, o, vpc, what))
			}
			portOwner[k] = vpc
		}
		for _, s := range listSubnets() {
			vpc := s.Spec.VPC
			for sw, members := range recordedVLANMembers(&s) {
				for _, m := range members {
					Expect(asked[s.UID][sw+"/"+m.InterfaceName]).To(BeTrue(), "seed %d: Subnet %s records %s on %s, which none of its attachments asked for", seed, s.Name, m.InterfaceName, sw)
					claimPort(sw, m.InterfaceName, vpc, "record of "+s.Name)
				}
			}
			for i := range vlans.Items {
				v := &vlans.Items[i]
				if !provenBy(&s.Status.IntentStatus, v) {
					continue
				}
				for _, m := range v.Spec.Members {
					Expect(asked[s.UID][v.Spec.SwitchRef.Name+"/"+m.InterfaceName]).To(BeTrue(), "seed %d: product %s of Subnet %s carries %s, which none of its attachments asked for", seed, v.Name, s.Name, m.InterfaceName)
					claimPort(v.Spec.SwitchRef.Name, m.InterfaceName, vpc, "product "+v.Name)
				}
				claimVLAN(v.Spec.SwitchRef.Name, v.Spec.VLANID, vpc, "SwitchVLAN "+v.Name)
			}
			for i := range vnis.Items {
				m := &vnis.Items[i]
				if provenBy(&s.Status.IntentStatus, m) {
					claimVLAN(m.Spec.SwitchRef.Name, m.Spec.VLANID, vpc, "SwitchVLANVNI "+m.Name)
					Expect(m.Spec.VLANID).To(Equal(s.Status.VLANID))
				}
			}
		}
		for i := range vlans.Items {
			v := &vlans.Items[i]
			by := v.Annotations[IntentReleasedByAnnotation]
			if by == "" || !ours(v.Spec.SwitchRef.Name) {
				continue
			}
			parts := strings.Split(by, "/")
			vpc, known := vpcOf[types.UID(parts[len(parts)-1])]
			if !known {
				continue
			}
			claimVLAN(v.Spec.SwitchRef.Name, v.Spec.VLANID, vpc, "released "+v.Name)
			for _, m := range v.Spec.Members {
				claimPort(v.Spec.SwitchRef.Name, m.InterfaceName, vpc, "released "+v.Name)
			}
		}
	}

	forged := 0
	for i := range steps {
		subnets := listSubnets()
		switch action := rng.IntN(10); action {
		case 0, 1: // create a Subnet
			name := subnetNames[rng.IntN(len(subnetNames))]
			if slices.ContainsFunc(subnets, func(s api.Subnet) bool { return s.Name == name }) {
				continue
			}
			vpc := vpcs[rng.IntN(2)]
			s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: vpc, Prefix: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", 100+seed, i)), Attachments: randomAttachments()}}
			step("%d create Subnet %s in %s with %v", i, name, vpc, s.Spec.Attachments)
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
			remember(s)
		case 2: // tenant edits its Subnet: attachments, finalizer, labels
			if len(subnets) == 0 {
				continue
			}
			s := subnets[rng.IntN(len(subnets))]
			switch rng.IntN(3) {
			case 0:
				s.Spec.Attachments = append(s.Spec.Attachments, randomAttachments()...)
				slices.SortFunc(s.Spec.Attachments, func(a, b api.SubnetAttachment) int {
					return strings.Compare(a.Switch+a.InterfaceName, b.Switch+b.InterfaceName)
				})
				s.Spec.Attachments = slices.CompactFunc(s.Spec.Attachments, func(a, b api.SubnetAttachment) bool {
					return a.Switch == b.Switch && a.InterfaceName == b.InterfaceName
				})
				step("%d tenant sets attachments of %s to %v", i, s.Name, s.Spec.Attachments)
			case 1:
				if controllerutil.ContainsFinalizer(&s, intentSubnetFinalizer) {
					controllerutil.RemoveFinalizer(&s, intentSubnetFinalizer)
				} else {
					controllerutil.AddFinalizer(&s, intentSubnetFinalizer)
				}
				step("%d tenant toggles the finalizer of %s", i, s.Name)
			case 2:
				s.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: s.Name}
				step("%d tenant labels %s", i, s.Name)
			}
			if err := k8sClient.Update(ctx, &s); err != nil {
				step("  update: %v", err)
			} else {
				remember(&s)
			}
		case 3: // delete a Subnet
			if len(subnets) == 0 {
				continue
			}
			s := subnets[rng.IntN(len(subnets))]
			step("%d delete Subnet %s", i, s.Name)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &s))).To(Succeed())
		case 4, 5: // forge a product
			var target *api.Subnet
			if len(subnets) > 0 {
				target = &subnets[rng.IntN(len(subnets))]
			}
			sw := switches[rng.IntN(2)]
			name := fmt.Sprintf("%sforged-%d", p, forged)
			if target != nil && rng.IntN(2) == 0 {
				name = subnetProductName(target.Name, sw)
			}
			forged++
			om := metav1.ObjectMeta{Name: name}
			if target != nil {
				om.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: target.Name}
				if rng.IntN(3) > 0 {
					om.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: target.Name, UID: target.UID, Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(rng.IntN(2) == 0)}}
				}
				if rng.IntN(2) == 0 {
					om.Finalizers = []string{intentVLANFinalizer}
				}
			}
			vlan := base + uint32(rng.IntN(6))
			var obj client.Object
			switch rng.IntN(3) {
			case 0:
				obj = &api.SwitchVLAN{ObjectMeta: om, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: vlan,
					ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
					Members: []api.SwitchVLANMember{{InterfaceName: ports[rng.IntN(len(ports))], TaggingMode: "untagged"}}}}
			case 1:
				om.Finalizers = nil
				rt := api.RouteIdentifier(fmt.Sprintf("65000:%d", 7700000+vlan))
				obj = &api.SwitchVLANVNI{ObjectMeta: om, Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(sw), Tunnel: "vtep", VLANID: vlan, VNI: 7700000 + vlan,
					RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.254.%d.1:%d", seed, vlan)), ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
			case 2:
				om.Finalizers = nil
				obj = &api.SwitchL3Interface{ObjectMeta: om, Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage(sw), Name: ports[rng.IntN(len(ports))],
					Addresses: []api.NetworkInterfaceAddress{"192.0.2.9/31"}}}
			}
			step("%d forge %T %s on %s (vlan %d, labels %v, owners %d, finalizers %v)", i, obj, name, sw, vlan, om.Labels, len(om.OwnerReferences), om.Finalizers)
			if err := k8sClient.Create(ctx, obj); err != nil {
				step("  create: %v", err)
			}
		case 6: // the attacker deletes a device object
			_, list := compileObjects(compileKindVLAN)
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			objs, _ := metaItems(list)
			var mine []client.Object
			for _, o := range objs {
				if ours(compileSourceSwitch(o)) {
					mine = append(mine, o)
				}
			}
			if len(mine) == 0 {
				continue
			}
			o := mine[rng.IntN(len(mine))]
			step("%d delete SwitchVLAN %s", i, o.GetName())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, o))).To(Succeed())
		case 7: // a tunnel disappears or appears
			t := rng.IntN(2)
			err := k8sClient.Delete(ctx, tunnel(t))
			if apierrors.IsNotFound(err) {
				step("%d tunnel of %s appears", i, switches[t])
				Expect(k8sClient.Create(ctx, tunnel(t))).To(Succeed())
			} else {
				step("%d tunnel of %s disappears", i, switches[t])
				Expect(err).NotTo(HaveOccurred())
			}
		default: // the manager runs
			step("%d reconcile all, gc, sweep", i)
			for _, s := range subnets {
				reconcile(s.Name)
			}
			gc()
			sweep()
		}
		check()
		// The compiler runs after most steps, as it would on the event.
		if rng.IntN(3) > 0 {
			for _, s := range listSubnets() {
				reconcile(s.Name)
				check()
			}
		}
	}
	// Leave nothing behind for other specs: every reconcile lists all
	// intent and device objects of the cluster.
	for _, s := range listSubnets() {
		controllerutil.RemoveFinalizer(&s, intentSubnetFinalizer)
		_ = k8sClient.Update(ctx, &s)
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &s))
	}
	for _, kind := range []string{compileKindVLAN, "VLANVNI", "L3Interface"} {
		_, list := compileObjects(kind)
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		objs, _ := metaItems(list)
		for _, obj := range objs {
			if !ours(compileSourceSwitch(obj)) {
				continue
			}
			if len(obj.GetFinalizers()) > 0 {
				obj.SetFinalizers(nil)
				_ = client.IgnoreNotFound(k8sClient.Update(ctx, obj))
			}
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
		}
	}
	for _, v := range vpcs {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}}))
	}
	for i := range switches {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, tunnel(i)))
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: switches[i]}}))
	}
}

// metaItems returns the items of a list as client objects.
func metaItems(list client.ObjectList) ([]client.Object, error) {
	var out []client.Object
	err := meta.EachListItem(list, func(item runtime.Object) error {
		out = append(out, item.(client.Object))
		return nil
	})
	return out, err
}
