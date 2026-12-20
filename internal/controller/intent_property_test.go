// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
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

// Random interleavings of what an attacker who may write device objects, a
// tenant who may write its Subnets' spec and metadata, an administrator
// (switch selection, a status lost in a restore, the release group's
// cleanup) and the compiler do. The compiler runs normally, with status
// writes that fail at random (a crash, a conflict), or on a cache that has
// not seen the device objects created since the last step. Without the
// policy the attacker forges marked products, also at product names, and
// deletes SwitchVLANs; with the policy in force (the sweeper acts on marks)
// it may only write unmarked objects outside the reserved name space.
//
// After every step (safety):
//
//   - every member that a Subnet's status records, or that a SwitchVLAN its
//     status records as its product carries, is a port that an attachment of
//     that Subnet asked for at some time (a removed attachment stays, see
//     docs/usage/intent.md);
//   - no VLAN ID on a switch belongs to two VPCs, and no port on a switch is
//     recorded or held for two VPCs: counted are live Subnets' records and
//     products, the routed ports of Externals, released SwitchVLANs and
//     placeholders of gone Subnets, and SwitchVLANs the compiler created for
//     a Subnet whose status was lost since;
//   - a port an External routes is in no Subnet's record.
//
// After the events stop and the manager has run (liveness): every attachment
// of a live Subnet on a switch its VPC selects is recorded, unless something
// real refuses it: no allocation, no tunnel on the switch, a forged object
// or one of a lost status that freezes the switch, or another object that
// uses the port (another VPC's record or VLAN, an untagged member where it
// asks untagged, a routed interface, a released VLAN, or the attachment of a
// Subnet that precedes and can get the port).
//
// With delivery (DeliverThroughSwitchConfig) a model of the switches applies
// the SwitchVLANs as the agent does, fails at random, and removes the members
// it added itself. Then also a port that is in a tenant's VLAN on the
// modelled switch is recorded for no other tenant, and at the end no record
// holds a port that the switch let go of.
//
// Seeded and bounded: a failure prints the seed and the steps. By default
// three seeds run (two without the policy, one with it), which keeps the
// package's test time down; INTENT_PROPERTY=full runs all six, for example
// before a change of the intent compiler is merged:
//
//	INTENT_PROPERTY=full go test ./internal/controller/ -run TestControllers -ginkgo.focus 'random interleavings'
var _ = Describe("Intent trust rule under random interleavings", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	without, with, deliver := []uint64{1, 2}, []uint64{5}, []uint64{7, 8}
	if os.Getenv("INTENT_PROPERTY") == "full" {
		without, with, deliver = []uint64{1, 2, 3, 4}, []uint64{5, 6}, []uint64{7, 8, 9, 10, 11, 12}
	}
	for _, seed := range without {
		It(fmt.Sprintf("keeps tenants apart and converges (seed %d)", seed), func() {
			runIntentProperty(seed, 40, false, false)
		})
	}
	for _, seed := range with {
		It(fmt.Sprintf("keeps tenants apart and converges with the policy in force (seed %d)", seed), func() {
			runIntentProperty(seed, 40, true, false)
		})
	}
	for _, seed := range deliver {
		It(fmt.Sprintf("keeps tenants apart while the SwitchConfig delivery removes ports (seed %d)", seed), func() {
			runIntentProperty(seed, 60, true, true)
		})
	}
})

// tenantFinalizer is a finalizer of the tenant's own.
const tenantFinalizer = "tenant.example.com/keep"

//nolint:gocyclo // One case per actor and action, and the checks.
func runIntentProperty(seed uint64, steps int, policy, deliver bool) {
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	p := fmt.Sprintf("pp%d-", seed)
	switches := []string{p + "s1", p + "s2"}
	vpcs := []string{p + "a", p + "b"}
	ports := []string{"Ethernet1", "Ethernet2", "Ethernet3", "Ethernet4"}
	base := uint32(3700 + 10*seed)
	state := NewProductPolicyState("no ValidatingAdmissionPolicy labelled sonic.k8c.io/policy=intent-products is installed")
	if policy {
		state = NewProductPolicyState("")
	}
	compilerOn := func(cl client.Client) *IntentCompiler {
		c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: base, VLANMax: base + 5, VNIMin: 7700000 + base, VNIMax: 7700005 + base, RouteTargetASN: 65000, ProductPolicy: state, DeliverThroughSwitchConfig: deliver}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	c := compilerOn(k8sClient)
	withWatch := func() client.WithWatch {
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return w
	}
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	tunnel := func(i int) *api.SwitchVXLANTunnel {
		return &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: switches[i] + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(switches[i]), Name: "vtep", SourceAddress: api.RedundancyIPv4(fmt.Sprintf("10.254.%d.%d", seed, i+1)), EVPNNVO: "nvo"}}
	}
	// VPC a selects both switches, VPC b only s1 (until the administrator
	// changes the labels): an attachment of b on s2 is then one b can never
	// get.
	Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: switches[0], Labels: map[string]string{vpcs[0]: "y", vpcs[1]: "y"}}})).To(Succeed())
	Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: switches[1], Labels: map[string]string{vpcs[0]: "y"}}})).To(Succeed())
	for i := range switches {
		Expect(k8sClient.Create(ctx, tunnel(i))).To(Succeed())
	}
	underlay := &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: switches[0] + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(switches[0]), LocalASN: 65100, RouterID: fmt.Sprintf("10.253.%d.1", seed)}}
	Expect(k8sClient.Create(ctx, underlay)).To(Succeed())
	for _, v := range vpcs {
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
	}
	reconcileVPCs := func() {
		for _, v := range vpcs {
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	reconcileVPCs()
	// A VLAN outside the intent layer, with the first VLAN ID of the range:
	// no Subnet is ever allocated it.
	foreign := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: p + "foreign-vlan"},
		Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: switches[1]}, VLANID: base, ManagementPolicy: api.VLANManagementPolicyObserve}}
	Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

	var log []string
	step := func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
	defer func() {
		// A failure panics out of the spec before the report says so.
		if r := recover(); r != nil {
			GinkgoWriter.Printf("seed %d (policy %v) steps:\n  %s\n", seed, policy, strings.Join(log, "\n  "))
			panic(r)
		}
	}()
	asked := map[types.UID]map[string]bool{} // Subnet UID -> switch/port ever asked for
	vpcOf := map[types.UID]string{}          // Subnet UID -> VPC, also of gone Subnets
	forgedUIDs := map[types.UID]bool{}       // objects the attacker created
	lostUIDs := map[types.UID]bool{}         // products whose Subnet's status was lost
	known := map[types.UID]bool{}            // device objects a lagging cache has seen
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
	listExternals := func() []api.External {
		list := &api.ExternalList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var out []api.External
		for _, e := range list.Items {
			if strings.HasPrefix(e.Name, p) {
				out = append(out, e)
			}
		}
		return out
	}
	deviceObjects := func(kinds ...string) []client.Object {
		var out []client.Object
		for _, kind := range kinds {
			_, list := compileObjects(kind)
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			objs, _ := metaItems(list)
			for _, o := range objs {
				if ours(compileSourceSwitch(o)) {
					out = append(out, o)
				}
			}
		}
		return out
	}
	allKinds := []string{compileKindVLAN, "VLANVNI", "L3Interface", "BGP", "BGPPeer"}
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
	// The compiler as the manager runs it: normally, with status writes
	// that fail (the products may be created, their record is not written),
	// with creates of device objects that fail (a Subnet's member record is
	// then all that holds the ports of a SwitchVLAN that was deleted), or on
	// a cache that has not seen the device objects created since the last
	// step.
	failingCreates := func(fail func() bool) *IntentCompiler {
		return compilerOn(interceptor.NewClient(withWatch(), interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if fail() {
					return apierrors.NewServiceUnavailable("simulated")
				}
				return cl.Create(ctx, obj, opts...)
			},
		}))
	}
	compilerFor := func() (*IntentCompiler, string) {
		switch rng.IntN(6) {
		case 0:
			return compilerOn(interceptor.NewClient(withWatch(), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if sub == "status" && rng.IntN(2) == 0 {
						return apierrors.NewConflict(api.GroupVersion.WithResource("subnets").GroupResource(), obj.GetName(), errors.New("simulated"))
					}
					return cl.SubResource(sub).Update(ctx, obj, opts...)
				},
			})), " (status writes fail)"
		case 2:
			return failingCreates(func() bool { return rng.IntN(2) == 0 }), " (creates fail)"
		case 1:
			hidden := map[types.UID]bool{}
			for _, o := range deviceObjects(allKinds...) {
				if !known[o.GetUID()] {
					hidden[o.GetUID()] = true
				}
			}
			return compilerOn(interceptor.NewClient(withWatch(), interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := cl.List(ctx, list, opts...); err != nil {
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
			})), " (stale cache)"
		}
		return c, ""
	}
	reconcile := func(name string, normal bool) {
		cc, how := c, ""
		if !normal {
			cc, how = compilerFor()
		}
		if _, err := (&SubnetReconciler{cc}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			step("  reconcile %s%s: %v", name, how, err)
		}
	}
	reconcileExternals := func(normal bool) {
		for _, e := range listExternals() {
			cc, how := c, ""
			if !normal {
				cc, how = compilerFor()
			}
			if _, err := (&ExternalReconciler{cc}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.Name}}); err != nil {
				step("  reconcile External %s%s: %v", e.Name, how, err)
			}
		}
	}
	// gc plays the garbage collector for Subnets that are gone: it deletes
	// the device objects whose owner references name only gone owners.
	gc := func() {
		live := map[types.UID]bool{}
		for _, s := range listSubnets() {
			live[s.UID] = true
		}
		for _, e := range listExternals() {
			live[e.UID] = true
		}
		for _, obj := range deviceObjects(allKinds...) {
			refs := obj.GetOwnerReferences()
			if len(refs) == 0 || !obj.GetDeletionTimestamp().IsZero() {
				continue
			}
			dead := true
			for _, r := range refs {
				if (r.Kind != intentKindSubnet && r.Kind != intentKindExternal) || live[r.UID] {
					dead = false
				}
			}
			if dead {
				step("  gc deletes %T %s", obj, obj.GetName())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			}
		}
	}
	sweep := func() {
		for _, kind := range allKinds {
			r := &IntentOrphanReconciler{Client: k8sClient, APIReader: k8sClient, Kind: kind, Policy: state, Lock: c.PortLock()}
			for _, obj := range deviceObjects(kind) {
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: obj.GetName()}}); err != nil {
					step("  sweep %s: %v", obj.GetName(), err)
				}
			}
		}
	}
	manager := func(normal bool) {
		for _, s := range listSubnets() {
			reconcile(s.Name, normal)
		}
		reconcileExternals(normal)
		gc()
		sweep()
	}
	selects := func() map[string]map[string]bool {
		out := map[string]map[string]bool{}
		for _, sw := range switches {
			obj := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, obj)).To(Succeed())
			for _, v := range vpcs {
				if out[v] == nil {
					out[v] = map[string]bool{}
				}
				out[v][sw] = obj.Labels[v] == "y"
			}
		}
		return out
	}

	// device is the modelled switch: switch -> VLAN ID -> port.
	type membership struct {
		mode        string
		vlan, owner types.UID // the SwitchVLAN that added it, and its Subnet
	}
	device := map[string]map[uint32]map[string]membership{switches[0]: {}, switches[1]: {}}
	lostSubnets := map[types.UID]bool{}
	cleanSwitch := func(o client.Object) {
		v := o.(*api.SwitchVLAN)
		delete(device[v.Spec.SwitchRef.Name], v.Spec.VLANID)
	}
	deliverTo := func(sw string, mayFail bool) {
		GinkgoHelper()
		var claims []*api.SwitchVLAN
		count := map[uint32]int{}
		for _, o := range deviceObjects(compileKindVLAN) {
			if v := o.(*api.SwitchVLAN); v.Spec.SwitchRef.Name == sw {
				claims = append(claims, v)
				count[v.Spec.VLANID]++
			}
		}
		for _, v := range claims {
			if v.Spec.ManagementPolicy != api.VLANManagementPolicyManage || !v.DeletionTimestamp.IsZero() || count[v.Spec.VLANID] > 1 {
				continue
			}
			members := maps.Clone(device[sw][v.Spec.VLANID])
			if members == nil {
				members = map[string]membership{}
			}
			ok := !mayFail || rng.IntN(4) > 0
			if v.Spec.ReconcilePolicy == api.VLANReconcilePolicyOwned {
				maps.DeleteFunc(members, func(port string, m membership) bool {
					return m.vlan == v.UID && !slices.ContainsFunc(v.Spec.Members, func(w api.SwitchVLANMember) bool { return w.InterfaceName == port })
				})
			}
			for _, w := range v.Spec.Members {
				if have, there := members[w.InterfaceName]; there {
					ok = ok && have.mode == w.TaggingMode
					continue
				}
				for vlan, others := range device[sw] {
					ok = ok && (vlan == v.Spec.VLANID || w.TaggingMode != "untagged" || others[w.InterfaceName].mode != "untagged")
				}
				m := membership{mode: w.TaggingMode, vlan: v.UID}
				if _, uid := intentControllerOf(v); !forgedUIDs[v.UID] {
					m.owner = uid
				}
				members[w.InterfaceName] = m
			}
			status, reason := metav1.ConditionFalse, "Failed"
			if ok {
				device[sw][v.Spec.VLANID] = members
				status, reason = metav1.ConditionTrue, "Applied"
			}
			v.Status.ObservedGeneration, v.Status.Exists, v.Status.Members = v.Generation, ptrTo(true), nil
			for _, port := range sortedStrings(slices.Collect(maps.Keys(device[sw][v.Spec.VLANID]))) {
				v.Status.Members = append(v.Status.Members, api.SwitchVLANObservedMember{InterfaceName: port, TaggingMode: device[sw][v.Spec.VLANID][port].mode})
			}
			meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{Type: ConditionCompiled, Status: metav1.ConditionTrue, Reason: "Compiled", ObservedGeneration: v.Generation})
			meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{Type: ConditionApplied, Status: status, Reason: reason, ObservedGeneration: v.Generation})
			meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, ObservedGeneration: v.Generation})
			step("  deliver %s to %s: %s, members %v", v.Name, sw, reason, v.Status.Members)
			Expect(k8sClient.Status().Update(ctx, v)).To(Succeed())
		}
	}

	check := func() {
		GinkgoHelper()
		for _, s := range listSubnets() {
			Expect(s.Status.VLANID).NotTo(Equal(base), "seed %d: Subnet %s is allocated the VLAN ID of SwitchVLAN %s", seed, s.Name, foreign.Name)
		}
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		vnis := &api.SwitchVLANVNIList{}
		Expect(k8sClient.List(ctx, vnis)).To(Succeed())
		l3s := &api.SwitchL3InterfaceList{}
		Expect(k8sClient.List(ctx, l3s)).To(Succeed())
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
		routed := map[string]string{}
		for _, e := range listExternals() {
			for i := range l3s.Items {
				l3 := &l3s.Items[i]
				if provenBy(&e.Status, l3) {
					claimPort(l3.Spec.SwitchRef.Name, l3.Spec.Name, e.Spec.VPC, "routed by External "+e.Name)
					routed[l3.Spec.SwitchRef.Name+"/"+l3.Spec.Name] = e.Name
				}
			}
		}
		recordedBy := map[types.UID]bool{}
		for _, s := range listSubnets() {
			vpc := s.Spec.VPC
			for sw, members := range recordedVLANMembers(&s) {
				for _, m := range members {
					Expect(asked[s.UID][sw+"/"+m.InterfaceName]).To(BeTrue(), "seed %d: Subnet %s records %s on %s, which none of its attachments asked for", seed, s.Name, m.InterfaceName, sw)
					claimPort(sw, m.InterfaceName, vpc, "record of "+s.Name)
					Expect(routed).NotTo(HaveKey(sw+"/"+m.InterfaceName), "seed %d: Subnet %s records %s on %s, which an External routes", seed, s.Name, m.InterfaceName, sw)
				}
			}
			for i := range vlans.Items {
				v := &vlans.Items[i]
				if !provenBy(&s.Status.IntentStatus, v) {
					continue
				}
				recordedBy[v.UID] = true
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
			if !ours(v.Spec.SwitchRef.Name) || recordedBy[v.UID] {
				continue
			}
			vpc, what := "", ""
			var neverAsked map[string]bool
			if by := v.Annotations[IntentReleasedByAnnotation]; by != "" {
				parts := strings.Split(by, "/")
				uid := types.UID(parts[len(parts)-1])
				// A port of a hold that the Subnet never asked for comes from
				// a forged SwitchVLAN that named the Subnet as its controller
				// (a released product carries only asked ones, see above;
				// finalizeSubnet holds a forged one's members, which it cannot
				// tell from those of a product whose status was lost, with the
				// Subnet's own when the VLAN ID matches). It belongs to no VPC
				// and is skipped; the hold's VLAN ID
				// and its other ports are the Subnet's VPC's like any other
				// hold (kubermatic-labs/sonic-operator#130).
				for _, m := range v.Spec.Members {
					if !asked[uid][v.Spec.SwitchRef.Name+"/"+m.InterfaceName] {
						if neverAsked == nil {
							neverAsked = map[string]bool{}
						}
						neverAsked[m.InterfaceName] = true
					}
				}
				vpc, what = vpcOf[uid], "released "+v.Name
			} else if _, uid := intentControllerOf(v); uid != "" && !forgedUIDs[v.UID] {
				// The compiler created it for the Subnet (a status lost since,
				// or a record not written yet): its ports may be on the switch.
				vpc, what = vpcOf[uid], "unrecorded "+v.Name
			}
			if vpc == "" {
				continue
			}
			claimVLAN(v.Spec.SwitchRef.Name, v.Spec.VLANID, vpc, what)
			for _, m := range v.Spec.Members {
				if !neverAsked[m.InterfaceName] {
					claimPort(v.Spec.SwitchRef.Name, m.InterfaceName, vpc, what)
				}
			}
		}
		for sw, vlans := range device {
			for vlan, members := range vlans {
				for port, m := range members {
					if m.owner != "" && !lostSubnets[m.owner] {
						Expect(portOwner).To(HaveKey(sw+"/"+port), "seed %d: %s is in VLAN %d on %s, and nothing holds it any more", seed, port, vlan, sw)
						claimPort(sw, port, vpcOf[m.owner], fmt.Sprintf("VLAN %d on the switch", vlan))
					}
				}
			}
		}
	}
	// removed checks that no Subnet still holds a port that it does not ask
	// for and that the switch let go of.
	removed := func() {
		GinkgoHelper()
		sel := selects()
		for _, s := range listSubnets() {
			if !s.DeletionTimestamp.IsZero() || lostSubnets[s.UID] || subnetRefused(listSubnets(), &s) {
				continue
			}
			for _, o := range deviceObjects(compileKindVLAN) {
				v := o.(*api.SwitchVLAN)
				sw := v.Spec.SwitchRef.Name
				tunnels, _, err := c.tunnels(ctx)
				Expect(err).NotTo(HaveOccurred())
				if !provenBy(&s.Status.IntentStatus, v) || !sel[s.Spec.VPC][sw] || tunnels[sw] == nil || !meta.IsStatusConditionTrue(v.Status.Conditions, ConditionApplied) {
					continue
				}
				for _, m := range recordedVLANMembers(&s)[sw] {
					asks := slices.ContainsFunc(s.Spec.Attachments, func(a api.SubnetAttachment) bool { return a.Switch == sw && a.InterfaceName == m.InterfaceName })
					_, there := device[sw][v.Spec.VLANID][m.InterfaceName]
					Expect(asks || there).To(BeTrue(), "seed %d: Subnet %s still holds %s on %s, which it does not ask for and which is off the switch", seed, s.Name, m.InterfaceName, sw)
				}
			}
		}
	}

	// liveness checks that every attachment of a live Subnet is recorded,
	// or that something real refuses it (see above).
	liveness := func() {
		GinkgoHelper()
		subnets := listSubnets()
		sel := selects()
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		l3s := &api.SwitchL3InterfaceList{}
		Expect(k8sClient.List(ctx, l3s)).To(Succeed())
		tunnels, _, err := c.tunnels(ctx)
		Expect(err).NotTo(HaveOccurred())
		allSubnets := &api.SubnetList{}
		Expect(k8sClient.List(ctx, allSubnets)).To(Succeed())
		for _, s := range subnets {
			if !s.DeletionTimestamp.IsZero() || subnetRefused(allSubnets.Items, &s) {
				continue
			}
			recorded := recordedVLANMembers(&s)
			frozen := map[string]bool{}
			for _, obj := range deviceObjects(compileKindVLAN, "VLANVNI", "L3Interface") {
				if claimsOwner(obj, &s) && !provenBy(&s.Status.IntentStatus, obj) {
					if !forgedUIDs[obj.GetUID()] && !lostUIDs[obj.GetUID()] {
						Fail(fmt.Sprintf("seed %d: %T %s, which the compiler created for Subnet %s, is not recorded after the manager ran (Compiled: %v)",
							seed, obj, obj.GetName(), s.Name, meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)))
					}
					frozen[compileSourceSwitch(obj)] = true
				}
			}
			for _, a := range s.Spec.Attachments {
				if !sel[s.Spec.VPC][a.Switch] || tunnels[a.Switch] == nil || frozen[a.Switch] ||
					slices.ContainsFunc(recorded[a.Switch], func(m api.SwitchVLANMember) bool { return m.InterfaceName == a.InterfaceName }) {
					continue
				}
				untagged := !a.Tagged
				var blockers []string
				for i := range vlans.Items {
					v := &vlans.Items[i]
					if v.Spec.SwitchRef.Name != a.Switch || provenBy(&s.Status.IntentStatus, v) {
						continue
					}
					sameVPC := slices.ContainsFunc(subnets, func(t api.Subnet) bool {
						return t.UID != s.UID && t.Spec.VPC == s.Spec.VPC && provenBy(&t.Status.IntentStatus, v)
					})
					for _, m := range v.Spec.Members {
						if m.InterfaceName == a.InterfaceName && (!sameVPC || (untagged && m.TaggingMode == "untagged")) {
							blockers = append(blockers, "SwitchVLAN "+v.Name)
						}
					}
				}
				for _, t := range subnets {
					if t.UID == s.UID {
						continue
					}
					for _, m := range recordedVLANMembers(&t)[a.Switch] {
						if m.InterfaceName == a.InterfaceName && (t.Spec.VPC != s.Spec.VPC || (untagged && m.TaggingMode == "untagged")) {
							blockers = append(blockers, "the record of Subnet "+t.Name)
						}
					}
					if !t.DeletionTimestamp.IsZero() || !subnetPrecedes(&t, &s) || !sel[t.Spec.VPC][a.Switch] {
						continue
					}
					for _, b := range t.Spec.Attachments {
						if b.Switch == a.Switch && b.InterfaceName == a.InterfaceName && (t.Spec.VPC != s.Spec.VPC || (untagged && !b.Tagged)) {
							blockers = append(blockers, "the attachment of Subnet "+t.Name)
						}
					}
				}
				for i := range l3s.Items {
					if l3 := &l3s.Items[i]; l3.Spec.SwitchRef.Name == a.Switch && l3.Spec.Name == a.InterfaceName {
						blockers = append(blockers, "SwitchL3Interface "+l3.Name)
					}
				}
				if len(blockers) == 0 {
					Fail(fmt.Sprintf("seed %d: attachment %s/%s of Subnet %s is not recorded after the manager ran, and nothing uses the port (Compiled: %v)",
						seed, a.Switch, a.InterfaceName, s.Name, meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)))
				}
			}
		}
	}
	// externalLiveness checks that every live External records every object
	// that names it as its controller (no External is forged against or loses
	// its status here), that it announces nothing any more, and that it
	// routes its port unless something real refuses it: another routed
	// interface on the port, a VLAN that carries it, a Subnet's record of it,
	// the attachment of a Subnet that precedes, or another External on the
	// same switch that precedes.
	externalLiveness := func() {
		GinkgoHelper()
		externals := listExternals()
		subnets := listSubnets()
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		l3s := &api.SwitchL3InterfaceList{}
		Expect(k8sClient.List(ctx, l3s)).To(Succeed())
		sel := selects()
		for _, e := range externals {
			if !e.DeletionTimestamp.IsZero() {
				continue
			}
			compiled := meta.FindStatusCondition(e.Status.Conditions, api.IntentConditionCompiled)
			for _, obj := range deviceObjects("L3Interface", "BGP", "BGPPeer") {
				if claimsOwner(obj, &e) && !provenBy(&e.Status, obj) {
					Fail(fmt.Sprintf("seed %d: %T %s, which the compiler created for External %s, is not recorded after the manager ran (Compiled: %v)", seed, obj, obj.GetName(), e.Name, compiled))
				}
			}
			Expect(e.Status.Creating).To(BeEmpty(), "seed %d: External %s still announces %v after the manager ran", seed, e.Name, e.Status.Creating)
			sw, port := e.Spec.Switch, e.Spec.InterfaceName
			if slices.ContainsFunc(l3s.Items, func(l3 api.SwitchL3Interface) bool {
				return provenBy(&e.Status, &l3) && l3.Spec.SwitchRef.Name == sw && l3.Spec.Name == port
			}) {
				continue
			}
			var blockers []string
			for i := range l3s.Items {
				if l3 := &l3s.Items[i]; l3.Spec.SwitchRef.Name == sw && l3.Spec.Name == port && !provenBy(&e.Status, l3) {
					blockers = append(blockers, "SwitchL3Interface "+l3.Name)
				}
			}
			for i := range vlans.Items {
				if v := &vlans.Items[i]; v.Spec.SwitchRef.Name == sw && slices.ContainsFunc(v.Spec.Members, func(m api.SwitchVLANMember) bool { return m.InterfaceName == port }) {
					blockers = append(blockers, "SwitchVLAN "+v.Name)
				}
			}
			for _, t := range subnets {
				if slices.ContainsFunc(recordedVLANMembers(&t)[sw], func(m api.SwitchVLANMember) bool { return m.InterfaceName == port }) {
					blockers = append(blockers, "the record of Subnet "+t.Name)
				}
				if t.DeletionTimestamp.IsZero() && precedes(&t, &e, runs(&t.Status.IntentStatus), runs(&e.Status)) && sel[t.Spec.VPC][sw] &&
					slices.ContainsFunc(t.Spec.Attachments, func(a api.SubnetAttachment) bool { return a.Switch == sw && a.InterfaceName == port }) {
					blockers = append(blockers, "the attachment of Subnet "+t.Name)
				}
			}
			for _, o := range externals {
				if o.UID != e.UID && o.Spec.Switch == sw && (o.Spec.VPC == e.Spec.VPC || o.Spec.InterfaceName == port) && precedes(&o, &e, runs(&o.Status), runs(&e.Status)) {
					blockers = append(blockers, "External "+o.Name)
				}
			}
			if len(blockers) == 0 {
				Fail(fmt.Sprintf("seed %d: External %s does not route %s/%s after the manager ran, and nothing uses the port (Compiled: %v)", seed, e.Name, sw, port, compiled))
			}
		}
		for _, s := range subnets {
			if s.DeletionTimestamp.IsZero() && !subnetRefused(subnets, &s) {
				for _, rec := range s.Status.Creating {
					// A record stays only while its object exists, names the
					// Subnet as its controller and is not recorded yet (a switch
					// whose products are kept unchanged).
					if !slices.ContainsFunc(deviceObjects(compileKindVLAN, "VLANVNI"), func(o client.Object) bool { return creationMatches(rec, o) && claimsOwner(o, &s) }) {
						Fail(fmt.Sprintf("seed %d: Subnet %s still announces %v, which matches none of its objects", seed, s.Name, rec))
					}
				}
			}
		}
	}
	// terminatingLiveness checks that every deleted Subnet that is still
	// there (its tenant's finalizer, or a foreground deletion, which nothing
	// completes here) was finalized once, and that after the release group
	// deleted what holds its VLANs and ports, nothing holds them again.
	terminatingLiveness := func() {
		GinkgoHelper()
		var terminating []api.Subnet
		for _, s := range listSubnets() {
			if !s.DeletionTimestamp.IsZero() {
				terminating = append(terminating, s)
			}
		}
		if len(terminating) == 0 {
			return
		}
		for _, s := range terminating {
			Expect(meta.IsStatusConditionTrue(s.Status.Conditions, api.SubnetConditionFinalized)).To(BeTrue(),
				"seed %d: deleted Subnet %s (finalizers %v) is not finalized after the manager ran (Compiled: %v)", seed, s.Name, s.Finalizers, meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled))
		}
		heldFor := func() []string {
			var out []string
			for _, o := range deviceObjects(compileKindVLAN) {
				for _, s := range terminating {
					if o.GetAnnotations()[IntentReleasedByAnnotation] == releasedBy(intentKindSubnet, &s) {
						out = append(out, o.GetName())
					}
				}
			}
			return out
		}
		for _, name := range heldFor() {
			step("the release group deletes %s", name)
			v := &api.SwitchVLAN{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
			cleanSwitch(v)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, v))).To(Succeed())
		}
		for _, s := range terminating {
			// An event of the Subnet.
			s.Annotations = map[string]string{"tenant.example.com/touched": "y"}
			Expect(client.IgnoreNotFound(k8sClient.Update(ctx, &s))).To(Succeed())
		}
		for range 2 {
			manager(true)
		}
		Expect(heldFor()).To(BeEmpty(), "seed %d: a finalized Subnet holds its VLAN and ports again after the release group freed them", seed)
	}
	markKnown := func() {
		for _, o := range deviceObjects(allKinds...) {
			known[o.GetUID()] = true
		}
	}

	// A fixed start: two Subnets of the two VPCs ask for the same tagged
	// port on the switch both VPCs select, and the first is reconciled
	// before the second exists. Exactly one of them may get it.
	for i, v := range vpcs {
		s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: subnetNames[i]}, Spec: api.SubnetSpec{VPC: v, Prefix: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", 100+seed, 200+i)),
			Attachments: []api.SubnetAttachment{{Switch: switches[0], InterfaceName: ports[0], Tagged: true}}}}
		step("start: create Subnet %s in %s with %v", s.Name, v, s.Spec.Attachments)
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		remember(s)
		reconcile(s.Name, true)
		reconcile(s.Name, true)
	}
	check()
	// The winner of the contested port no longer asks for it (the member
	// stays), and its SwitchVLAN is deleted and cannot be created again for
	// a while: the winner's member record alone holds the port, and the
	// other VPC's Subnet still does not get it.
	if !policy {
		for _, name := range subnetNames[:2] {
			s := &api.Subnet{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
			if !slices.ContainsFunc(recordedVLANMembers(s)[switches[0]], func(m api.SwitchVLANMember) bool { return m.InterfaceName == ports[0] }) {
				continue
			}
			s.Spec.Attachments = []api.SubnetAttachment{{Switch: switches[0], InterfaceName: ports[3], Tagged: true}}
			step("start: Subnet %s asks for %v instead", name, s.Spec.Attachments)
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			remember(s)
			reconcile(name, true)
			check()
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
			for _, d := range s.Status.DeviceObjects {
				if d.Kind == "SwitchVLAN" {
					step("start: delete SwitchVLAN %s of %s, which cannot be created again", d.Name, name)
					Expect(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: d.Name}})).To(Succeed())
				}
			}
			for range 2 {
				_, _ = (&SubnetReconciler{failingCreates(func() bool { return true })}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
				check()
			}
			for _, other := range subnetNames[:2] {
				if other != name {
					reconcile(other, true)
					check()
				}
			}
			reconcile(name, true)
			check()
		}
	}
	// A Subnet that can never get a port (its VPC does not select the
	// switch) blocks nobody, even when it precedes: the Subnet of the VPC
	// that selects the switch gets the port.
	for i, at := range [][]api.SubnetAttachment{
		{{Switch: switches[0], InterfaceName: ports[2]}, {Switch: switches[1], InterfaceName: ports[1]}},
		{{Switch: switches[1], InterfaceName: ports[1]}},
	} {
		s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: subnetNames[2+i]}, Spec: api.SubnetSpec{VPC: vpcs[1-i], Prefix: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", 100+seed, 202+i)), Attachments: at}}
		step("start: create Subnet %s in %s with %v", s.Name, s.Spec.VPC, s.Spec.Attachments)
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		remember(s)
		reconcile(s.Name, true)
		reconcile(s.Name, true)
	}
	check()
	liveness()
	markKnown()

	forged, externals := 0, 0
	for i := range steps {
		subnets := listSubnets()
		if deliver {
			// A tenant replaces its attachments, and the switches get what
			// is compiled by now.
			if len(subnets) > 0 && rng.IntN(3) == 0 {
				s := subnets[rng.IntN(len(subnets))]
				s.Spec.Attachments = randomAttachments()
				step("%d tenant replaces the attachments of %s by %v", i, s.Name, s.Spec.Attachments)
				Expect(k8sClient.Update(ctx, &s)).To(Succeed())
				remember(&s)
				subnets = listSubnets()
			}
			deliverTo(switches[rng.IntN(2)], true)
			check()
		}
		switch action := rng.IntN(14); action {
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
			switch rng.IntN(4) {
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
			case 3:
				// The tenant's own finalizer keeps the Subnet Terminating
				// after its deletion, as long as the tenant likes.
				controllerutil.AddFinalizer(&s, tenantFinalizer)
				step("%d tenant adds its own finalizer to %s", i, s.Name)
			}
			if err := k8sClient.Update(ctx, &s); err != nil {
				step("  update: %v", err)
			} else {
				remember(&s)
			}
		case 3: // delete a Subnet, in the background or the foreground
			if len(subnets) == 0 {
				continue
			}
			s := subnets[rng.IntN(len(subnets))]
			propagation := metav1.DeletePropagationBackground
			if rng.IntN(2) == 0 {
				propagation = metav1.DeletePropagationForeground
			}
			step("%d delete Subnet %s (%s)", i, s.Name, propagation)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &s, client.PropagationPolicy(propagation)))).To(Succeed())
		case 4, 5: // forge an object
			var target *api.Subnet
			if len(subnets) > 0 {
				target = &subnets[rng.IntN(len(subnets))]
			}
			sw := switches[rng.IntN(2)]
			name := fmt.Sprintf("%sforged-%d", p, forged)
			om := metav1.ObjectMeta{Name: name}
			if target != nil && !policy {
				// Without the policy: the intent layer's marks, and the
				// product name.
				if rng.IntN(2) == 0 {
					om.Name = subnetProductName(target.Name, sw)
				}
				om.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: target.Name}
				if rng.IntN(3) > 0 {
					om.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: target.Name, UID: target.UID, Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(rng.IntN(2) == 0)}}
				}
				if rng.IntN(2) == 0 {
					om.Finalizers = []string{intentVLANFinalizer}
				}
			}
			forged++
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
			step("%d forge %T %s on %s (vlan %d, labels %v, owners %d, finalizers %v)", i, obj, om.Name, sw, vlan, om.Labels, len(om.OwnerReferences), om.Finalizers)
			if err := k8sClient.Create(ctx, obj); err != nil {
				step("  create: %v", err)
			} else {
				forgedUIDs[obj.GetUID()] = true
			}
		case 6: // the attacker deletes a SwitchVLAN; with the policy only an unmarked one
			var mine []client.Object
			for _, o := range deviceObjects(compileKindVLAN) {
				if o.GetName() == foreign.Name {
					continue
				}
				if !policy || (!hasIntentMarks(o) && !releaseMarked(o) && !slices.ContainsFunc(intentProductNamePrefixes, func(pre string) bool { return strings.HasPrefix(o.GetName(), pre) })) {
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
		case 8: // the administrator changes which VPCs select s2
			obj := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: switches[1]}, obj)).To(Succeed())
			v := vpcs[rng.IntN(2)]
			if obj.Labels == nil {
				obj.Labels = map[string]string{}
			}
			if obj.Labels[v] == "y" {
				delete(obj.Labels, v)
			} else {
				obj.Labels[v] = "y"
			}
			step("%d switch %s labels %v", i, switches[1], obj.Labels)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			reconcileVPCs()
		case 9: // a Subnet's status is lost (restored without status)
			if len(subnets) == 0 {
				continue
			}
			s := subnets[rng.IntN(len(subnets))]
			for _, d := range s.Status.DeviceObjects {
				lostUIDs[d.UID] = true
			}
			for _, r := range s.Status.ReleasedVLANs {
				lostUIDs[r.UID] = true
			}
			lostSubnets[s.UID] = true
			s.Status = api.SubnetStatus{}
			step("%d the status of Subnet %s is lost", i, s.Name)
			if err := k8sClient.Status().Update(ctx, &s); err != nil {
				step("  status: %v", err)
			}
		case 10: // the release group deletes a released SwitchVLAN or placeholder (the switch is clean)
			var released []client.Object
			for _, o := range deviceObjects(compileKindVLAN) {
				if o.GetAnnotations()[IntentReleasedByAnnotation] != "" && metav1.GetControllerOf(o) == nil {
					released = append(released, o)
				}
			}
			if len(released) == 0 {
				continue
			}
			o := released[rng.IntN(len(released))]
			step("%d the release group deletes %s", i, o.GetName())
			cleanSwitch(o)
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, o))).To(Succeed())
		case 11: // a tenant connects a VPC to the outside on s1
			if externals >= 2 {
				continue
			}
			v := vpcs[externals]
			name := fmt.Sprintf("%se%d", p, externals)
			e := &api.External{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.ExternalSpec{VPC: v, Switch: switches[0], InterfaceName: ports[rng.IntN(len(ports))],
				Address: api.NetworkInterfaceAddress(fmt.Sprintf("192.0.2.%d/31", 10+2*externals)), Peer: api.ExternalPeer{Address: api.NetworkIP(fmt.Sprintf("192.0.2.%d", 11+2*externals)), ASN: 64999}}}
			externals++
			step("%d create External %s of %s on %s/%s", i, name, v, e.Spec.Switch, e.Spec.InterfaceName)
			Expect(k8sClient.Create(ctx, e)).To(Succeed())
		default: // the manager runs
			step("%d reconcile all, gc, sweep", i)
			manager(false)
		}
		check()
		// The compiler runs after most steps, as it would on the event.
		if rng.IntN(3) > 0 {
			for _, s := range listSubnets() {
				reconcile(s.Name, false)
				check()
			}
			reconcileExternals(false)
			check()
		}
		markKnown()
	}
	// The events stop; the manager runs until nothing changes any more.
	step("the events stop")
	for range 4 {
		manager(true)
		check()
	}
	if deliver {
		for range 6 {
			for _, sw := range switches {
				deliverTo(sw, false)
				check()
			}
			manager(true)
			check()
		}
		removed()
	}
	liveness()
	externalLiveness()
	terminatingLiveness()

	// Leave nothing behind for other specs: every reconcile lists all
	// intent and device objects of the cluster.
	for _, e := range listExternals() {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &e))
	}
	for _, s := range listSubnets() {
		s.Finalizers = nil
		_ = k8sClient.Update(ctx, &s)
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &s))
	}
	for _, obj := range deviceObjects(allKinds...) {
		if len(obj.GetFinalizers()) > 0 {
			obj.SetFinalizers(nil)
			_ = client.IgnoreNotFound(k8sClient.Update(ctx, obj))
		}
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
	}
	for _, v := range vpcs {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}}))
	}
	_ = client.IgnoreNotFound(k8sClient.Delete(ctx, underlay))
	_, list := compileObjects("VRF")
	Expect(k8sClient.List(ctx, list)).To(Succeed())
	objs, _ := metaItems(list)
	for _, obj := range objs {
		if ours(compileSourceSwitch(obj)) {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
		}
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
