// SPDX-License-Identifier: Apache-2.0

package controller

// Cost of one Subnet reconcile, and of the orphan sweeper, at scale. Runs
// only with INTENT_SCALE=<subnets>x<switches>, for example
//
//	INTENT_SCALE=300x10 go test ./internal/controller/ -run TestControllers -ginkgo.focus 'Intent scale'

import (
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent scale", func() {
	It("times one Subnet reconcile", func() {
		spec := os.Getenv("INTENT_SCALE")
		if spec == "" {
			Skip("INTENT_SCALE not set")
		}
		var nSubnets, nSwitches int
		_, err := fmt.Sscanf(spec, "%dx%d", &nSubnets, &nSwitches)
		Expect(err).NotTo(HaveOccurred())
		ensureSwitchConfigNamespace()
		fast := rest.CopyConfig(cfg)
		fast.QPS, fast.Burst = 5000, 5000
		cl, err := client.New(fast, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		manage := func(sw string) api.NetworkResourceSpec {
			return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		}
		start := time.Now()
		var switches []string
		for i := range nSwitches {
			sw := fmt.Sprintf("zzs-sw%d", i)
			switches = append(switches, sw)
			Expect(cl.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzs": "y"}}})).To(Succeed())
			Expect(cl.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
				Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(fmt.Sprintf("10.250.%d.%d", i/250, i%250+1)), EVPNNVO: "nvo"}})).To(Succeed())
		}
		Expect(cl.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzs-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzs": "y"}}}})).To(Succeed())
		c := &IntentCompiler{Client: cl, APIReader: cl, VLANMin: 1000, VLANMax: 3999, VNIMin: 5000000, VNIMax: 5009999, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		_, err = (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzs-a"}})
		Expect(err).NotTo(HaveOccurred())
		// Subnets with recorded products, written directly.
		for n := range nSubnets {
			name := fmt.Sprintf("zzs-n%d", n)
			s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: "zzs-a", Prefix: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", 100+n/250, n%250))}}
			Expect(cl.Create(ctx, s)).To(Succeed())
			vlan, vni := uint32(1000+n), uint32(5000000+n)
			rt := api.RouteIdentifier(fmt.Sprintf("65000:%d", vni))
			s.Status.VLANID, s.Status.VNI, s.Status.RouteTarget, s.Status.VLANMembersRecorded = vlan, vni, rt, true
			for i, sw := range switches {
				pn := subnetProductName(name, sw)
				members := []api.SwitchVLANMember{{InterfaceName: fmt.Sprintf("Ethernet%d", 2*n%400), TaggingMode: "tagged"}, {InterfaceName: fmt.Sprintf("Ethernet%d", 2*n%400+1), TaggingMode: "tagged"}}
				v := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: pn, Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: name}},
					Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: vlan, ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members}}
				Expect(cl.Create(ctx, v)).To(Succeed())
				m := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: pn, Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: name}},
					Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(sw), Tunnel: "vtep", VLANID: vlan, VNI: vni, RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.250.%d.%d:%d", i/250, i%250+1, vlan)),
						ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
				Expect(cl.Create(ctx, m)).To(Succeed())
				s.Status.DeviceObjects = append(s.Status.DeviceObjects, api.IntentDeviceObject{Kind: "SwitchVLAN", Name: pn, Switch: sw, UID: v.UID}, api.IntentDeviceObject{Kind: "SwitchVLANVNI", Name: pn, Switch: sw, UID: m.UID})
				s.Status.VLANMembers = append(s.Status.VLANMembers, api.SubnetVLANMembers{Switch: sw, Members: members})
			}
			s.Status.Switches = switches
			Expect(cl.Status().Update(ctx, s)).To(Succeed())
		}
		GinkgoWriter.Printf("SCALE setup of %d Subnets x %d switches: %v\n", nSubnets, nSwitches, time.Since(start))
		Expect(cl.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzs-new"}, Spec: api.SubnetSpec{VPC: "zzs-a", Prefix: "10.99.0.0/24",
			Attachments: []api.SubnetAttachment{{Switch: switches[0], InterfaceName: "Ethernet500"}}}})).To(Succeed())
		for i := range 3 {
			t := time.Now()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzs-new"}})
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("SCALE reconcile %d of a new Subnet: %v\n", i, time.Since(t))
		}
		t := time.Now()
		_, err = (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzs-n0"}})
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("SCALE steady-state reconcile of an existing Subnet: %v\n", time.Since(t))
		GinkgoWriter.Printf("SCALE one Switch label event enqueues all %d Subnets: about %v serialized\n", nSubnets+1, time.Duration(nSubnets+1)*time.Since(t))
		// The orphan sweeper reconciles the events of marked objects (all
		// products) except status-only updates. A live product (here: one
		// that its Subnet's status records) is left alone after two reads,
		// without the port lock; with a cache these are cache reads.
		sweeper := &IntentOrphanReconciler{Client: cl, APIReader: cl, Kind: compileKindVLAN, Policy: NewProductPolicyState(""), Lock: c.PortLock()}
		t = time.Now()
		const n = 20
		for range n {
			_, err := sweeper.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: subnetProductName("zzs-n1", switches[0])}})
			Expect(err).NotTo(HaveOccurred())
		}
		per := time.Since(t) / n
		GinkgoWriter.Printf("SCALE one sweeper reconcile of a live product: %v; one event per product (%d products, e.g. a manager start) costs about %v\n",
			per, 2*nSubnets*nSwitches, time.Duration(2*nSubnets*nSwitches)*per)
	})
})
