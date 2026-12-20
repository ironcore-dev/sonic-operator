// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var errNotYet = errors.New("the policy is not in force yet")

const (
	intentProductPolicyFile = "policy.yaml"
	// The user names the policy exempts.
	intentManagerUser = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"
	garbageCollector  = "system:serviceaccount:kube-system:generic-garbage-collector"
)

// intentProductPolicy reads the shipped policy and its binding.
func intentProductPolicy(t interface{ Fatalf(string, ...any) }) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "intent-products", intentProductPolicyFile))
	if err != nil {
		t.Fatalf("read the policy: %v", err)
	}
	var policy *admissionregistrationv1.ValidatingAdmissionPolicy
	var binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, part := range strings.Split(string(data), "\n---") {
		kind := &metav1.TypeMeta{}
		if err := yaml.Unmarshal([]byte(part), kind); err != nil {
			t.Fatalf("parse the policy: %v", err)
		}
		switch kind.Kind {
		case "ValidatingAdmissionPolicy":
			policy = &admissionregistrationv1.ValidatingAdmissionPolicy{}
			if err := yaml.UnmarshalStrict([]byte(part), policy); err != nil {
				t.Fatalf("parse the policy: %v", err)
			}
		case "ValidatingAdmissionPolicyBinding":
			binding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			if err := yaml.UnmarshalStrict([]byte(part), binding); err != nil {
				t.Fatalf("parse the binding: %v", err)
			}
		default:
			t.Fatalf("unexpected object in the policy file: %s", kind.Kind)
		}
	}
	if policy == nil || binding == nil {
		t.Fatalf("the policy file holds no policy or no binding")
	}
	return policy, binding
}

// TestIntentProductNamesAreReserved keeps the policy's reserved name prefixes
// and the names the intent compiler generates in step: one source of truth,
// intentProductNamePrefixes.
func TestIntentProductNamesAreReserved(t *testing.T) {
	policy, _ := intentProductPolicy(t)
	var reserved []string
	for _, v := range policy.Spec.Variables {
		if v.Name == "reservedPrefixes" {
			for _, m := range regexp.MustCompile(`'([^']*)'`).FindAllStringSubmatch(v.Expression, -1) {
				reserved = append(reserved, m[1])
			}
		}
	}
	slices.Sort(reserved)
	want := slices.Sorted(slices.Values(intentProductNamePrefixes))
	if !slices.Equal(reserved, want) {
		t.Fatalf("the policy reserves %v, the compiler's product names start with %v", reserved, want)
	}
	isReserved := func(name string) bool {
		return slices.ContainsFunc(intentProductNamePrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	}
	long := strings.Repeat("a", 250)
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "s", UID: types.UID("00000000-0000-0000-0000-000000000001")}}
	longSubnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: long, UID: subnet.UID}}
	names := []string{
		vpcProductName("v", "leaf1"), vpcProductName(long, long),
		subnetProductName("s", "leaf1"), subnetProductName(long, long),
		externalProductName("e"), externalProductName(long),
		heldVLANName(subnet, "leaf1"), heldVLANName(longSubnet, long),
		heldVLANGenerateName(subnet, "leaf1") + "abcde", heldVLANGenerateName(longSubnet, long) + "abcde",
		heldVLANNameFor(subnet, "leaf1", 3001), heldVLANNameFor(longSubnet, long, 3001),
		productGenerateName(vpcProductName(long, long)) + "abcde", productGenerateName(subnetProductName("s", "leaf1")) + "abcde",
		productGenerateName(externalProductName("e")) + "abcde",
	}
	if g := productGenerateName(subnetProductName(long, long)); len(g) > 58 {
		t.Errorf("generateName %q is longer than the 58 characters the API server keeps", g)
	}
	for _, name := range names {
		if !isReserved(name) || len(name) > 253 {
			t.Errorf("product name %q is not in the reserved name space %v", name, intentProductNamePrefixes)
		}
	}
	if g := heldVLANGenerateName(longSubnet, long); len(g) > 58 {
		t.Errorf("generateName %q is longer than the API server keeps", g)
	}

	// Documented examples of device objects that users write must not be in
	// the reserved name space.
	device := map[string]bool{"SwitchVRF": true, "SwitchVLAN": true, "SwitchVLANVNI": true, "SwitchL3Interface": true, "SwitchBGP": true, "SwitchBGPPeer": true}
	var files []string
	for _, pattern := range []string{"docs/*.md", "docs/*/*.md", "docs/*/*/*.md", "config/samples/*.yaml", "README.md"} {
		matches, err := filepath.Glob(filepath.Join("..", "..", pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	block := regexp.MustCompile("(?s)```ya?ml\n(.*?)```")
	checked := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		docs := []string{string(data)}
		if strings.HasSuffix(f, ".md") {
			docs = nil
			for _, m := range block.FindAllStringSubmatch(string(data), -1) {
				docs = append(docs, m[1])
			}
		}
		for _, doc := range docs {
			for _, part := range strings.Split(doc, "\n---") {
				obj := struct {
					Kind     string `json:"kind"`
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				}{}
				if yaml.Unmarshal([]byte(part), &obj) != nil || !device[obj.Kind] {
					continue
				}
				checked++
				if isReserved(obj.Metadata.Name) {
					t.Errorf("%s: the documented %s %s is in the intent layer's reserved name space", f, obj.Kind, obj.Metadata.Name)
				}
			}
		}
	}
	if checked < 5 {
		t.Fatalf("only %d documented device objects found; the scan is broken", checked)
	}
}

// TestIntentProductPolicyExemptsTheShippedManager checks that the policy
// exempts exactly the manager's ServiceAccount as config/default deploys it
// and the garbage collector, and fails closed.
func TestIntentProductPolicyExemptsTheShippedManager(t *testing.T) {
	policy, binding := intentProductPolicy(t)
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("the policy does not fail closed")
	}
	if binding.Spec.PolicyName != policy.Name || !slices.Equal(binding.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) || binding.Spec.MatchResources != nil {
		t.Fatalf("the binding does not deny for every object: %+v", binding.Spec)
	}
	read := func(path string, out any) {
		data, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}
	kustomization := struct {
		Namespace  string   `json:"namespace"`
		NamePrefix string   `json:"namePrefix"`
		Resources  []string `json:"resources"`
	}{}
	read("config/default/kustomization.yaml", &kustomization)
	sa := &corev1.ServiceAccount{}
	read("config/rbac/service_account.yaml", sa)
	user := "system:serviceaccount:" + kustomization.Namespace + ":" + kustomization.NamePrefix + sa.Name
	if user != intentManagerUser {
		t.Fatalf("config/default deploys the manager as %s, the tests assume %s", user, intentManagerUser)
	}
	if !slices.Contains(kustomization.Resources, "../intent-products") {
		t.Fatalf("config/default does not include the policy")
	}
	if problem := intentProductPolicyProblem(policy, []admissionregistrationv1.ValidatingAdmissionPolicyBinding{*binding}, user, DefaultIntentReleaseGroup); problem != "" {
		t.Fatalf("the shipped policy does not exempt the shipped manager: %s", problem)
	}
	conditions := map[string]string{}
	for _, mc := range policy.Spec.MatchConditions {
		conditions[mc.Name] = mc.Expression
	}
	if len(conditions) != 2 || conditions[intentProductPolicyManagerCondition] != "request.userInfo.username != '"+user+"'" ||
		conditions[intentProductPolicyGCCondition] != "!(request.userInfo.username in ['"+garbageCollectorServiceAccount+"', '"+kubeControllerManagerUser+"'])" {
		t.Fatalf("the policy exempts more or other users than the manager and the garbage collector (under both its user names): %v", conditions)
	}
	if garbageCollectorServiceAccount != garbageCollector {
		t.Fatalf("the garbage collector's ServiceAccount is %s, the tests assume %s", garbageCollectorServiceAccount, garbageCollector)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(policy, binding).Build()
	if w := IntentProductPolicyWarnings(context.Background(), reader); len(w) != 0 {
		t.Fatalf("the shipped policy draws warnings: %v", w)
	}
	narrow := policy.DeepCopy()
	narrow.ResourceVersion = ""
	for i := range narrow.Spec.MatchConditions {
		if narrow.Spec.MatchConditions[i].Name == intentProductPolicyGCCondition {
			narrow.Spec.MatchConditions[i].Expression = "request.userInfo.username != '" + garbageCollector + "'"
		}
	}
	reader = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(narrow).Build()
	if w := IntentProductPolicyWarnings(context.Background(), reader); len(w) != 1 || !strings.Contains(w[0], kubeControllerManagerUser) {
		t.Fatalf("a policy that exempts only the garbage collector's ServiceAccount must draw one warning naming %s: %v", kubeControllerManagerUser, w)
	}
	if problem := intentProductPolicyProblem(narrow, []admissionregistrationv1.ValidatingAdmissionPolicyBinding{*binding}, user, DefaultIntentReleaseGroup); problem != "" {
		t.Fatalf("the garbage collector's exemption does not decide whether the policy is in force: %s", problem)
	}
}

// The admission policy config/intent-products, applied as shipped. It is
// cluster-wide, so this container removes it again when it is done: the
// other intent specs test the compiler's own checks, which must hold without
// it. The compiler runs here as the manager's ServiceAccount, through every
// step of the intent lifecycle, so that a policy that refused one of the
// manager's own writes fails here.
var _ = Describe("Intent product admission policy", Ordered, func() {
	var (
		manager, gc, releaser client.Client
		cleanup               []client.Object
		policyObjs            []client.Object
	)
	// refused is a denial by one of the policy's validations, not an
	// evaluation error (which failurePolicy Fail turns into a denial too).
	refused := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "(config/intent-products)") && !strings.Contains(err.Error(), "resulted in error")
	}
	newClient := func(user string, groups ...string) client.Client {
		GinkgoHelper()
		u, err := testEnv.AddUser(envtest.User{Name: user, Groups: append([]string{"system:masters"}, groups...)}, cfg)
		Expect(err).NotTo(HaveOccurred())
		c, err := client.New(u.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	probe := func() *api.SwitchVLAN {
		return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-policy-probe"},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "pol-probe"}, VLANID: 4090, ManagementPolicy: api.VLANManagementPolicyObserve}}
	}
	compiler := func() *IntentCompiler {
		GinkgoHelper()
		c := &IntentCompiler{Client: manager, APIReader: manager, VLANMin: 3780, VLANMax: 3789, VNIMin: 7880000, VNIMax: 7880009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	reconcile := func(r intentReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred(), "the policy refuses a write of the manager")
	}
	get := func(obj client.Object, name string) client.Object {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj)).To(Succeed())
		return obj
	}
	gone := func(obj client.Object, name string) bool {
		return client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj)) == nil && k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj) != nil
	}
	setLabels := func(sw string, labels map[string]string) {
		GinkgoHelper()
		s := get(&api.Switch{}, sw).(*api.Switch)
		s.Labels = labels
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
	}

	BeforeAll(func() {
		ensureSwitchConfigNamespace()
		manager, gc = newClient(intentManagerUser), newClient(garbageCollector)
		releaser = newClient("pol-switch-cleaner", DefaultIntentReleaseGroup)
		policy, binding := intentProductPolicy(GinkgoT())
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		policyObjs = []client.Object{binding, policy}
		// A policy that does not compile refuses everything it matches
		// (failurePolicy Fail); the manager's writes below show that it
		// compiles.
		Eventually(func() error {
			err := k8sClient.Create(ctx, probe())
			if err == nil {
				// The garbage collector is exempt whether or not the policy
				// is in force by now.
				Expect(gc.Delete(ctx, probe())).To(Succeed())
				return errNotYet
			}
			if !refused(err) {
				return err
			}
			return nil
		}, 30*time.Second).Should(Succeed())
	})

	AfterAll(func() {
		for _, obj := range policyObjs {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
		// Wait until the policy is out of force, so that no other container
		// sees it.
		Eventually(func() error {
			if err := k8sClient.Create(ctx, probe()); err != nil {
				return err
			}
			return k8sClient.Delete(ctx, probe())
		}, 30*time.Second).Should(Succeed())
		for _, obj := range cleanup {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})

	It("is found in force by the manager's startup check, for the manager's own user name only", func() {
		user, err := ManagerUserName(ctx, manager)
		Expect(err).NotTo(HaveOccurred())
		Expect(user).To(Equal(intentManagerUser))
		Expect(CheckIntentProductPolicy(ctx, k8sClient, user, DefaultIntentReleaseGroup)).To(BeEmpty())
		Expect(CheckIntentProductPolicy(ctx, k8sClient, "system:serviceaccount:other:sonic-operator-controller-manager", DefaultIntentReleaseGroup)).To(ContainSubstring("does not exempt the manager's user name"))
		Expect(CheckIntentProductPolicy(ctx, k8sClient, user, "example.com:network-admins")).To(ContainSubstring("does not name the release group example.com:network-admins"))
	})

	It("admits the garbage collector also under kube-controller-manager's own user name", func() {
		kcm := newClient(kubeControllerManagerUser)
		other := newClient("pol-not-the-gc")
		live := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "pol-gc-live", Labels: map[string]string{api.IntentKindLabel: intentKindSubnet}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "pol-probe"}, VLANID: 4089, ManagementPolicy: api.VLANManagementPolicyObserve}}
		Expect(manager.Create(ctx, live)).To(Succeed())
		Expect(refused(other.Delete(ctx, live))).To(BeTrue(), "a live product is deleted only by the manager and the garbage collector")
		Expect(kcm.Delete(ctx, live)).To(Succeed())
	})

	It("refuses every forged product a user who may write device objects can create, and admits the same writes of the manager", func() {
		owner := func(kind, name string, uid types.UID) []metav1.OwnerReference {
			return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: kind, Name: name, UID: uid, Controller: ptrTo(true)}}
		}
		uid := types.UID("00000000-0000-0000-0000-00000000f00d")
		vlan := func(name string, mutate func(*api.SwitchVLAN)) client.Object {
			v := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "pol-leaf"}, VLANID: 4000, ManagementPolicy: api.VLANManagementPolicyManage,
					ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
					Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet5", TaggingMode: "untagged"}}}}
			if mutate != nil {
				mutate(v)
			}
			return v
		}
		rt := api.RouteIdentifier("65000:7803735")
		forged := map[string]client.Object{
			// The forged products of the review findings: a product with the
			// product name, labels and controller reference (A, B, C); a
			// dependent under another name with a controller reference (D); an
			// object with the placeholder's name (E).
			"product name, labels and controller reference": vlan(subnetProductName("pol-a1", "pol-leaf"), func(v *api.SwitchVLAN) {
				v.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: "pol-a1"}
				v.OwnerReferences = owner(intentKindSubnet, "pol-a1", uid)
			}),
			"another name with a controller reference and a finalizer": vlan("zz-pol-forged", func(v *api.SwitchVLAN) {
				v.OwnerReferences = owner(intentKindSubnet, "pol-a1", uid)
				v.Finalizers = []string{"example.com/hold"}
			}),
			"the placeholder's name": vlan(heldVLANName(&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "pol-a1", UID: uid}}, "pol-leaf"), func(v *api.SwitchVLAN) {
				v.Spec.ManagementPolicy, v.Spec.Members = api.VLANManagementPolicyObserve, nil
			}),
			"a generated name in the reserved name space": vlan("", func(v *api.SwitchVLAN) { v.GenerateName = "subnet-" }),
			"only an intent label":                        vlan("pol-label", func(v *api.SwitchVLAN) { v.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet} }),
			"only the intent name label":                  vlan("pol-name-label", func(v *api.SwitchVLAN) { v.Labels = map[string]string{api.IntentNameLabel: "pol-a1"} }),
			"only a non-controller owner reference": vlan("pol-owner", func(v *api.SwitchVLAN) {
				v.OwnerReferences = owner(intentKindVPC, "pol-a", uid)
				v.OwnerReferences[0].Controller = nil
			}),
			"only the intent finalizer": vlan("pol-finalizer", func(v *api.SwitchVLAN) { v.Finalizers = []string{intentVLANFinalizer} }),
			"only a release annotation": vlan("pol-released", func(v *api.SwitchVLAN) {
				v.Annotations = map[string]string{IntentReleasedByAnnotation: "Subnet/pol-a1/" + string(uid)}
			}),
			"a SwitchVLANVNI product": &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: subnetProductName("pol-a1", "pol-leaf"), OwnerReferences: owner(intentKindSubnet, "pol-a1", uid)},
				Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage("pol-leaf"), Tunnel: "vtep", VLANID: 3735, VNI: 7803735,
					RouteDistinguisher: "10.255.93.1:3735", ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}},
			"a SwitchVRF product": &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: vpcProductName("pol-a", "pol-leaf")},
				Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage("pol-leaf"), Name: "VrfVpc9"}},
			"a SwitchL3Interface product": &api.SwitchL3Interface{ObjectMeta: metav1.ObjectMeta{Name: externalProductName("pol-e")},
				Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage("pol-leaf"), Name: "Ethernet48", Addresses: []api.NetworkInterfaceAddress{"192.0.2.1/31"}}},
			"a SwitchBGP product": &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: "pol-bgp", Labels: map[string]string{api.IntentKindLabel: intentKindExternal}},
				Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage("pol-leaf"), LocalASN: 65001, RouterID: "10.0.0.1"}},
			"a SwitchBGPPeer product": &api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: "pol-peer", OwnerReferences: owner(intentKindExternal, "pol-e", uid)},
				Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage("pol-leaf"), Address: "192.0.2.0", RemoteASN: 64999, LocalAddress: "192.0.2.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}},
		}
		for what, obj := range forged {
			Expect(k8sClient.Create(ctx, obj.DeepCopyObject().(client.Object))).To(Satisfy(refused), what)
		}
		By("the manager may write them")
		for what, obj := range forged {
			obj = obj.DeepCopyObject().(client.Object)
			Expect(manager.Create(ctx, obj)).To(Succeed(), what)
			obj.SetFinalizers(nil)
			Expect(manager.Update(ctx, obj)).To(Succeed(), what)
			Expect(manager.Delete(ctx, obj)).To(Succeed(), what)
		}

		By("device objects outside the intent layer stay the platform team's")
		own := vlan("pol-leaf-vlan100", nil)
		Expect(k8sClient.Create(ctx, own)).To(Succeed())
		own.(*api.SwitchVLAN).Spec.Members = append(own.(*api.SwitchVLAN).Spec.Members, api.SwitchVLANMember{InterfaceName: "Ethernet6", TaggingMode: "tagged"})
		Expect(k8sClient.Update(ctx, own)).To(Succeed())
		By("but cannot be laundered into the intent layer")
		own.SetLabels(map[string]string{api.IntentKindLabel: intentKindSubnet})
		Expect(k8sClient.Update(ctx, own)).To(Satisfy(refused))
		Expect(k8sClient.Delete(ctx, own)).To(Succeed())
	})

	It("admits every write of the manager through the intent lifecycle, refuses everybody else's changes to it, and lets only the release group delete a released VLAN", func() {
		const sw = "pol-leaf1"
		labels := map[string]string{"pol-a": "y", "pol-b": "y"}
		for _, obj := range []client.Object{
			&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}},
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.78.1", EVPNNVO: "nvo"}},
			&api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65178, RouterID: "10.255.78.1"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "pol-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"pol-a": "y"}}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "pol-b"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"pol-b": "y"}}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "pol-a1"}, Spec: api.SubnetSpec{VPC: "pol-a", Prefix: "10.78.1.0/24", Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "pol-a2"}, Spec: api.SubnetSpec{VPC: "pol-a", Prefix: "10.78.2.0/24", Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet2"}}}},
			&api.External{ObjectMeta: metav1.ObjectMeta{Name: "pol-e"}, Spec: api.ExternalSpec{VPC: "pol-a", Switch: sw, InterfaceName: "Ethernet48",
				Address: "192.0.2.41/31", Peer: api.ExternalPeer{Address: "192.0.2.40", ASN: 64999}}},
			&api.VPCPeering{ObjectMeta: metav1.ObjectMeta{Name: "pol-ab"}, Spec: api.VPCPeeringSpec{VPCs: []string{"pol-a", "pol-b"}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			cleanup = append(cleanup, obj)
		}
		c := compiler()
		all := func() {
			GinkgoHelper()
			reconcile(&VPCReconciler{c}, "pol-a")
			reconcile(&VPCReconciler{c}, "pol-b")
			for _, s := range []string{"pol-a1", "pol-a2"} {
				reconcile(&SubnetReconciler{c}, s)
			}
			reconcile(&ExternalReconciler{c}, "pol-e")
			reconcile(&VPCPeeringReconciler{c}, "pol-ab")
		}
		By("creating every product kind")
		all()
		all()
		a1 := get(&api.Subnet{}, "pol-a1").(*api.Subnet)
		vlanName := subnetProductName("pol-a1", sw)
		product := get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN)
		Expect(product.Spec.Members).To(ConsistOf(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
		Expect(product.Finalizers).To(ContainElement(intentVLANFinalizer))
		get(&api.SwitchVLANVNI{}, vlanName)
		get(&api.SwitchVRF{}, vpcProductName("pol-a", sw))
		for _, obj := range []client.Object{&api.SwitchL3Interface{}, &api.SwitchBGP{}, &api.SwitchBGPPeer{}} {
			get(obj, externalProductName("pol-e"))
		}

		By("updating products: a new attachment")
		a1.Spec.Attachments = append(a1.Spec.Attachments, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet3", Tagged: true})
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		all()
		Expect(get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN).Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet3", TaggingMode: "tagged"}))

		By("nobody else changes, launders or deletes a product, or writes an intent object's status")
		product = get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN)
		for what, mutate := range map[string]func(*api.SwitchVLAN){
			"add a member": func(v *api.SwitchVLAN) {
				v.Spec.Members = append(v.Spec.Members, api.SwitchVLANMember{InterfaceName: "Ethernet9", TaggingMode: "tagged"})
			},
			"remove the labels":    func(v *api.SwitchVLAN) { v.Labels = nil },
			"remove the owner":     func(v *api.SwitchVLAN) { v.OwnerReferences = nil },
			"remove the finalizer": func(v *api.SwitchVLAN) { v.Finalizers = nil },
			"annotate":             func(v *api.SwitchVLAN) { v.Annotations = map[string]string{"example.com/x": "y"} },
		} {
			v := product.DeepCopy()
			mutate(v)
			Expect(k8sClient.Update(ctx, v)).To(Satisfy(refused), what)
		}
		Expect(k8sClient.Delete(ctx, product)).To(Satisfy(refused))
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVRF{}, vpcProductName("pol-a", sw)))).To(Satisfy(refused))
		for name, obj := range map[string]client.Object{"pol-a": &api.VPC{}, "pol-a1": &api.Subnet{}, "pol-e": &api.External{}, "pol-ab": &api.VPCPeering{}} {
			get(obj, name)
			Expect(k8sClient.Status().Update(ctx, obj)).To(Satisfy(refused), "status of %s", name)
		}
		a1 = get(&api.Subnet{}, "pol-a1").(*api.Subnet)
		a1.Status.VLANMembers = nil
		Expect(k8sClient.Status().Update(ctx, a1)).To(Satisfy(refused))

		By("releasing a SwitchVLAN when its switch leaves the VPC, deleting the other products")
		setLabels(sw, map[string]string{"pol-b": "y"})
		all()
		released := get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN)
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(gone(&api.SwitchVLANVNI{}, vlanName)).To(BeTrue())
		Expect(gone(&api.SwitchVRF{}, vpcProductName("pol-a", sw))).To(BeTrue())
		By("nobody else edits a released SwitchVLAN")
		edited := released.DeepCopy()
		edited.Spec.Members = nil
		Expect(k8sClient.Update(ctx, edited)).To(Satisfy(refused))

		By("taking it back when the switch is in the VPC again")
		setLabels(sw, labels)
		all()
		back := get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN)
		Expect(metav1.GetControllerOf(back).UID).To(Equal(a1.UID))
		Expect(back.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyManage))

		By("the garbage collector deletes the products of a deleted External")
		ext := get(&api.External{}, "pol-e")
		Expect(k8sClient.Delete(ctx, ext)).To(Succeed())
		for _, obj := range []client.Object{&api.SwitchL3Interface{}, &api.SwitchBGP{}, &api.SwitchBGPPeer{}} {
			obj.SetName(externalProductName("pol-e"))
			Expect(gc.Delete(ctx, obj)).To(Succeed())
		}

		By("deleting a Subnet in the foreground: the garbage collector deletes its products, the finalizer holds the ports with a placeholder")
		a1 = get(&api.Subnet{}, "pol-a1").(*api.Subnet)
		Expect(k8sClient.Delete(ctx, a1, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		Expect(gc.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: vlanName}})).To(Succeed())
		Expect(gc.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: vlanName}})).To(Succeed())
		By("a squatter cannot take the placeholder's name")
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: heldVLANName(a1, sw)},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4001, ManagementPolicy: api.VLANManagementPolicyObserve}})).To(Satisfy(refused))
		reconcile(&SubnetReconciler{c}, "pol-a1")
		Expect(gone(&api.SwitchVLAN{}, vlanName)).To(BeTrue())
		held := get(&api.SwitchVLAN{}, heldVLANName(a1, sw)).(*api.SwitchVLAN)
		Expect(held.Spec.VLANID).To(Equal(a1.Status.VLANID))
		Expect(held.Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
		Eventually(func() error {
			s := &api.Subnet{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: "pol-a1"}, s); err != nil {
				return client.IgnoreNotFound(err)
			}
			s.Finalizers = nil // what the garbage collector does once the dependents are gone
			return gc.Update(ctx, s)
		}).Should(Succeed())

		By("an administrator who is not in the release group may not delete the placeholder; a member of the release group may, once the switch is clean")
		err := k8sClient.Delete(ctx, held)
		Expect(err).To(Satisfy(refused))
		Expect(err.Error()).To(ContainSubstring(DefaultIntentReleaseGroup))
		Expect(releaser.Delete(ctx, held)).To(Succeed())

		By("a Subnet that went without its finalizer: its SwitchVLAN is held, not stuck")
		a2 := get(&api.Subnet{}, "pol-a2").(*api.Subnet)
		a2Name := subnetProductName("pol-a2", sw)
		a2.Finalizers = nil
		Expect(k8sClient.Update(ctx, a2)).To(Succeed())
		Expect(k8sClient.Delete(ctx, a2)).To(Succeed())
		Expect(gc.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: a2Name}})).To(Succeed())
		reconcile(&IntentOrphanReconciler{Client: manager, APIReader: manager, Kind: compileKindVLAN, Policy: NewProductPolicyState("")}, a2Name)
		Expect(gone(&api.SwitchVLAN{}, a2Name)).To(BeTrue())
		held = get(&api.SwitchVLAN{}, heldVLANName(a2, sw)).(*api.SwitchVLAN)
		Expect(held.Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet2", TaggingMode: "untagged"}))
		Expect(k8sClient.Delete(ctx, held)).To(Satisfy(refused))
		Expect(releaser.Delete(ctx, held)).To(Succeed())

		By("with the intent compiler disabled, the manager lets a deleted Subnet go")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "pol-b1"}, Spec: api.SubnetSpec{VPC: "pol-b", Prefix: "10.79.1.0/24"}})).To(Succeed())
		reconcile(&VPCReconciler{c}, "pol-b")
		reconcile(&SubnetReconciler{c}, "pol-b1")
		reconcile(&SubnetReconciler{c}, "pol-b1")
		Expect(k8sClient.Delete(ctx, get(&api.Subnet{}, "pol-b1"))).To(Succeed())
		reconcile(&IntentDisabledSubnetReconciler{Client: manager, APIReader: manager}, "pol-b1")
		Expect(gone(&api.Subnet{}, "pol-b1")).To(BeTrue())
	})
})

// intentReconciler is what the intent reconcilers have in common.
type intentReconciler interface {
	Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
}

// TestMissingIntentCRDs names each intent kind the API server does not
// serve: the intent compiler watches all four.
func TestMissingIntentCRDs(t *testing.T) {
	all := []string{intentKindVPC, intentKindSubnet, intentKindVPCPeering, intentKindExternal}
	for i := range all {
		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{api.GroupVersion})
		for j, kind := range all {
			if j != i {
				mapper.Add(api.GroupVersion.WithKind(kind), meta.RESTScopeRoot)
			}
		}
		missing, err := MissingIntentCRDs(mapper)
		if err != nil || !slices.Equal(missing, []string{all[i]}) {
			t.Fatalf("without %s: missing = %v, err = %v", all[i], missing, err)
		}
		if ok, err := SubnetCRDInstalled(mapper); err != nil || ok != (all[i] != intentKindSubnet) {
			t.Fatalf("without %s: SubnetCRDInstalled = %v, %v", all[i], ok, err)
		}
	}
}
