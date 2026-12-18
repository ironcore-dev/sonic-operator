// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// hostDeliveryAgent is a switchConfigTestAgent that also serves host reads.
// The delivery must never write through the host write path.
type hostDeliveryAgent struct {
	*switchConfigTestAgent
	host             host.Result
	gets, hostWrites int
}

func (a *hostDeliveryAgent) GetHost(_ context.Context, q host.Request) (host.Result, error) {
	a.gets++
	return a.host, nil
}

func (a *hostDeliveryAgent) EnsureHost(context.Context, host.Request) (host.Result, error) {
	a.hostWrites++
	return host.Result{}, nil
}

func (a *hostDeliveryAgent) ConfirmHost(context.Context, host.Confirmation) (host.Result, error) {
	a.hostWrites++
	return host.Result{}, nil
}

var _ = Describe("SwitchConfig delivery of management and system configuration", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	// The test agent reports this MAC address (networkTestAgent).
	const mac = "aa:bb:cc:dd:ee:ff"
	setup := func(name, address string) (*api.Switch, *hostDeliveryAgent, *SwitchConfigReconciler) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{MacAddress: mac, Management: api.Management{Host: address, Port: "50051"}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		a := &hostDeliveryAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{}`)}}}}
		factory := func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return a, nil
		}
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{
			Network: NetworkReconciler{Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true, NewAgentClient: factory},
			Host:    HostReconciler{AllowHostConfig: true},
		}}
		return sw, a, r
	}
	reconcile := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	applied := func(obj client.Object) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		return meta.FindStatusCondition(*compileSourceConditions(obj), ConditionApplied)
	}
	entries := func(a *hostDeliveryAgent, source string) []agent.SwitchConfigEntry {
		var out []agent.SwitchConfigEntry
		for _, d := range a.deliveries {
			for _, e := range d.Entries {
				if e.Source == source {
					out = append(out, e)
				}
			}
		}
		return out
	}
	common := func(name string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	newSystem := func(name string) *api.SwitchSystem {
		GinkgoHelper()
		s := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: name + "-system"}, Spec: api.SwitchSystemSpec{NetworkResourceSpec: common(name), NTP: &api.SystemNTP{Servers: []string{"192.0.2.123"}}}}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		return s
	}

	It("delivers a SwitchSystem as a host entry of the generation and never writes through the host write path", func() {
		const name = "host-delivery-a"
		sw, a, r := setup(name, "192.0.2.221")
		s := newSystem(name)
		for range 3 {
			reconcile(r, name)
		}
		sent := entries(a, sourceID(compileKindSystem, s.Name))
		Expect(sent).NotTo(BeEmpty())
		Expect(sent[0].Network.Kind).To(Equal("System"))
		Expect(sent[0].Network.OwnerID).To(Equal(string(s.UID)))
		q, err := host.DecodeRequest(sent[0].Network.Spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(q.Owner).To(Equal(string(s.UID)))
		Expect(q.Target).To(Equal(string(sw.UID)))
		Expect(q.System.NTP.Servers).To(Equal([]string{"192.0.2.123"}))
		Expect(a.hostWrites).To(BeZero())
		Expect(applied(s)).To(HaveField("Status", metav1.ConditionTrue))
	})

	It("does not send a setting the switch already holds for the object", func() {
		const name = "host-delivery-b"
		_, a, r := setup(name, "192.0.2.222")
		s := newSystem(name)
		a.host = host.Result{Owner: string(s.UID), ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Idle"}
		for range 3 {
			reconcile(r, name)
		}
		Expect(entries(a, sourceID(compileKindSystem, s.Name))).To(BeEmpty())
		Expect(applied(s)).To(HaveField("Status", metav1.ConditionTrue))
	})

	It("refuses a setting the switch's host record holds for another object, and a pending host write path change", func() {
		const name = "host-delivery-c"
		_, a, r := setup(name, "192.0.2.223")
		s := newSystem(name)
		a.host = host.Result{Owner: "another-object", ConfigurationVerified: true}
		reconcile(r, name)
		reconcile(r, name)
		Expect(applied(s)).To(HaveField("Reason", "ConflictingClaim"))
		a.host = host.Result{Recovery: "Pending"}
		reconcile(r, name)
		Expect(applied(s).Message).To(ContainSubstring(hostReasonHostPending))
		Expect(entries(a, sourceID(compileKindSystem, s.Name))).To(BeEmpty())
	})

	It("keeps the host write gates", func() {
		const name = "host-delivery-d"
		_, a, r := setup(name, "192.0.2.224")
		r.Delivery.Host.AllowHostConfig = false
		s := newSystem(name)
		reconcile(r, name)
		reconcile(r, name)
		Expect(applied(s)).To(HaveField("Reason", "WritesDisabled"))
		Expect(entries(a, sourceID(compileKindSystem, s.Name))).To(BeEmpty())
	})

	It("refuses a management change that removes the switch's agent address", func() {
		const name = "host-delivery-e"
		_, a, r := setup(name, "192.0.2.225")
		moving := &api.SwitchManagement{ObjectMeta: metav1.ObjectMeta{Name: name + "-mgmt"}, Spec: api.SwitchManagementSpec{NetworkResourceSpec: common(name), Addresses: []api.ManagementAddress{{Prefix: "198.51.100.25/24", Gateway: "198.51.100.1"}}}}
		Expect(k8sClient.Create(ctx, moving)).To(Succeed())
		reconcile(r, name)
		reconcile(r, name)
		Expect(applied(moving)).To(HaveField("Reason", hostReasonAddressChange))
		Expect(entries(a, sourceID(compileKindManagement, moving.Name))).To(BeEmpty())

		By("delivering one that keeps it")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(moving), moving)).To(Succeed())
		moving.Spec.Addresses = []api.ManagementAddress{{Prefix: "192.0.2.225/24", Gateway: "192.0.2.1"}}
		Expect(k8sClient.Update(ctx, moving)).To(Succeed())
		for range 3 {
			reconcile(r, name)
		}
		sent := entries(a, sourceID(compileKindManagement, moving.Name))
		Expect(sent).NotTo(BeEmpty())
		Expect(sent[0].Network.Kind).To(Equal("Management"))
		Expect(a.hostWrites).To(BeZero())
	})

	binding := func(obj client.Object) hostBinding {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		saved := obj.GetAnnotations()[hostBindingAnnotation]
		Expect(saved).NotTo(BeEmpty(), "the object is not bound to its switch")
		var b hostBinding
		Expect(json.Unmarshal([]byte(saved), &b)).To(Succeed())
		return b
	}
	changeNTP := func(s *api.SwitchSystem, server string) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), s)).To(Succeed())
		s.Spec.NTP.Servers = []string{server}
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
	}
	sentTo := func(a *hostDeliveryAgent, s *api.SwitchSystem, server string) []string {
		GinkgoHelper()
		var targets []string
		for _, e := range entries(a, sourceID(compileKindSystem, s.Name)) {
			q, err := host.DecodeRequest(e.Network.Spec)
			Expect(err).NotTo(HaveOccurred())
			if q.System.NTP.Servers[0] == server {
				targets = append(targets, q.Target)
			}
		}
		return targets
	}

	It("binds the object to its switch before the first send and refuses a replaced switch", func() {
		const name = "host-delivery-f"
		sw, a, r := setup(name, "192.0.2.226")
		s := newSystem(name)
		reconcile(r, name)
		Expect(entries(a, sourceID(compileKindSystem, s.Name))).To(BeEmpty(), "sent before the binding was persisted")
		Expect(binding(s)).To(Equal(bindingForHost(sw)))
		for range 3 {
			reconcile(r, name)
		}
		Expect(sentTo(a, s, "192.0.2.123")).To(And(Not(BeEmpty()), HaveEach(string(sw.UID))))

		By("replacing the switch with another device under the same name")
		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		replacement := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: sw.Spec}
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(sw.UID))
		changeNTP(s, "192.0.2.124")
		for range 3 {
			reconcile(r, name)
		}
		Expect(sentTo(a, s, "192.0.2.124")).To(BeEmpty())
		Expect(applied(s)).To(HaveField("Reason", "TargetChanged"))
		Expect(binding(s).UID).To(Equal(string(sw.UID)))
	})

	It("rebinds the object when the switch's endpoint moves and the agent there is the bound switch", func() {
		const name = "host-delivery-g"
		sw, a, r := setup(name, "192.0.2.227")
		s := newSystem(name)
		for range 3 {
			reconcile(r, name)
		}
		Expect(sentTo(a, s, "192.0.2.123")).To(And(Not(BeEmpty()), HaveEach(string(sw.UID))))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.Management.Host = "192.0.2.237"
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		changeNTP(s, "192.0.2.124")
		for range 4 {
			reconcile(r, name)
		}
		Expect(binding(s).Host).To(Equal("192.0.2.237"))
		Expect(sentTo(a, s, "192.0.2.124")).To(And(Not(BeEmpty()), HaveEach(string(sw.UID))))
	})
})

// With delivery, the host reconciler only reads the switch: Ready follows
// the switch's evidence for this object, and it never writes or confirms.
func TestHostReconcilerObservesDeliveredObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	for _, tc := range []struct {
		name   string
		result func(owner string) host.Result
		ready  bool
	}{
		{"ready for this object", func(owner string) host.Result {
			return host.Result{Owner: owner, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Idle"}
		}, true},
		{"held for another object", func(string) host.Result {
			return host.Result{Owner: "other", ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Idle"}
		}, false},
		{"not in place", func(string) host.Result { return host.Result{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: "system", UID: "owner", Generation: 1}, Spec: api.SwitchSystemSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "sw"}, ManagementPolicy: api.NetworkManagementPolicyManage}, NTP: &api.SystemNTP{Servers: []string{"192.0.2.1"}}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "switch-uid"}, Spec: api.SwitchSpec{MacAddress: "00:11:22:33:44:55", Management: api.Management{Host: "10.0.0.11", Port: "50051"}}}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj, sw).WithObjects(obj, sw).Build()
			writes := 0
			r := &HostReconciler{Client: kube, APIReader: kube, Kind: "System", AllowHostConfig: true, DeliverThroughSwitchConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return &hostControllerFake{get: func(_ int, q host.Request) (host.Result, error) { return tc.result(q.Owner), nil },
					ensure:  func(int, host.Request) (host.Result, error) { writes++; return host.Result{}, nil },
					confirm: func(int, host.Confirmation) (host.Result, error) { writes++; return host.Result{}, nil }}, nil
			}}
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
				t.Fatal(err)
			}
			if writes != 0 {
				t.Fatalf("the reconciler wrote %d times", writes)
			}
			current := &api.SwitchSystem{}
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(obj), current); err != nil {
				t.Fatal(err)
			}
			if ready := meta.IsStatusConditionTrue(current.Status.Conditions, "Ready"); ready != tc.ready {
				t.Fatalf("Ready=%v, want %v", ready, tc.ready)
			}
			if _, ok := current.Annotations[hostBindingAnnotation]; ok {
				t.Fatal("the observing reconciler bound the object")
			}
		})
	}
}
