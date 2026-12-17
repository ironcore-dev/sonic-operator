// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

type inflightVLANAgent struct {
	*switchConfigTestAgent
	vlans  map[uint32]*agent.VLAN
	before func(*agent.SwitchConfigDelivery)
}

func (a *inflightVLANAgent) Close() error { return nil }
func (a *inflightVLANAgent) GetVLAN(_ context.Context, id uint32) (*agent.VLAN, error) {
	if v := a.vlans[id]; v != nil {
		return v, nil
	}
	return &agent.VLAN{ID: id}, nil
}

// GetNetworkResource compares a requested VLAN with the modelled switch.
func (a *inflightVLANAgent) GetNetworkResource(ctx context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, error) {
	if r.Kind != compileKindVLAN {
		return a.switchConfigTestAgent.GetNetworkResource(ctx, r)
	}
	want := vlanOfRequest(r)
	have := a.vlans[want.ID]
	same := have != nil && slices.Equal(have.Members, want.Members)
	return &agent.NetworkResult{Exists: have != nil, ConfigurationVerified: same, RuntimeVerified: same, PersistenceVerified: same, Observed: json.RawMessage(`{}`)}, nil
}

func vlanOfRequest(r *agent.NetworkRequest) *agent.VLAN {
	var s struct {
		VLANID  uint32 `json:"vlanID"`
		Members []struct{ InterfaceName, TaggingMode string }
	}
	Expect(json.Unmarshal(r.Spec, &s)).To(Succeed())
	v := &agent.VLAN{ID: s.VLANID}
	for _, m := range s.Members {
		v.Members = append(v.Members, agent.VLANMember{InterfaceName: m.InterfaceName, TaggingMode: m.TaggingMode})
	}
	return v
}

func (a *inflightVLANAgent) ApplySwitchConfig(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	if a.before != nil {
		a.before(d)
	}
	for _, e := range d.Entries {
		if e.Network == nil || e.Network.Kind != compileKindVLAN {
			continue
		}
		v := vlanOfRequest(e.Network)
		a.vlans[v.ID] = v
	}
	return a.switchConfigTestAgent.ApplySwitchConfig(ctx, d)
}

var _ = Describe("A port removed while its addition is in flight", func() {
	BeforeEach(ensureSwitchConfigNamespace)
	It("stays held until a later generation took it off the switch", func() {
		const sw = "inflight-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"inflight-a": "y", "inflight-b": "y"}}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.77", Port: "50051"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name: "vtep", SourceAddress: "10.255.252.1", EVPNNVO: "nvo"}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3570, VLANMax: 3579, VNIMin: 7903570, VNIMax: 7903579, RouteTargetASN: 65000, DeliverThroughSwitchConfig: true}
		Expect(c.Validate()).To(Succeed())
		subnet := func(name string) *api.Subnet {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
			s := &api.Subnet{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
			return s
		}
		for i, v := range []string{"inflight-a", "inflight-b"} {
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: v + "1"}, Spec: api.SubnetSpec{VPC: v, Prefix: api.NetworkPrefix(fmt.Sprintf("10.252.%d.0/24", i+1)),
				Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1", Tagged: true}}}})).To(Succeed())
			subnet(v + "1")
			subnet(v + "1")
		}
		Expect(recordedVLANMembers(subnet("inflight-a1"))[sw]).To(HaveLen(1))
		Expect(recordedVLANMembers(subnet("inflight-b1"))[sw]).To(BeEmpty())

		a := &inflightVLANAgent{vlans: map[uint32]*agent.VLAN{}, switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}}
		//nolint:unparam // The signature of NetworkReconciler.NewAgentClient.
		newAgent := func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return a, nil
		}
		vlanName := intentObjectName("subnet", "inflight-a1", sw)
		get := func() *api.SwitchVLAN {
			v := &api.SwitchVLAN{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vlanName}, v)).To(Succeed())
			return v
		}
		observe := func() {
			_, err := (&SwitchVLANReconciler{Client: k8sClient, APIReader: k8sClient, DeliverThroughSwitchConfig: true, NewAgentClient: newAgent}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: vlanName}})
			Expect(err).NotTo(HaveOccurred())
		}
		fired := false
		a.before = func(d *agent.SwitchConfigDelivery) {
			if fired {
				return
			}
			fired = true
			// Between the recheck and the agent's write: the tenant detaches.
			s := &api.Subnet{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "inflight-a1"}, s)).To(Succeed())
			s.Spec.Attachments = nil
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			s = subnet("inflight-a1")
			Expect(recordedVLANMembers(s)[sw]).To(HaveLen(1), "still held")
			observe()
		}
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, Network: NetworkReconciler{Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true, NewAgentClient: newAgent}}}
		for range 6 {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
			Expect(err).NotTo(HaveOccurred())
			if fired {
				break
			}
		}
		Expect(fired).To(BeTrue())
		By("the addition is confirmed after the attachment was removed")
		v := get()
		id := v.Spec.VLANID
		Expect(v.Spec.Members).To(BeEmpty())
		Expect(a.vlans[id].Members).To(HaveLen(1))
		applied := meta.FindStatusCondition(v.Status.Conditions, ConditionApplied)
		Expect(applied == nil || applied.ObservedGeneration < v.Generation).To(BeTrue(), "Applied for a generation that was never sent: %+v", applied)
		Expect(recordedVLANMembers(subnet("inflight-a1"))[sw]).To(HaveLen(1))
		Expect(recordedVLANMembers(subnet("inflight-b1"))[sw]).To(BeEmpty(), "the port is in the VLAN of VPC a on the switch")

		By("the removal is delivered; the last read of the switch is from before it")
		for range 3 {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(a.vlans[id].Members).To(BeEmpty())
		Expect(recordedVLANMembers(subnet("inflight-a1"))[sw]).To(HaveLen(1), "freed on a read from before the removal")

		By("the switch is read again: the port is free")
		observe()
		Expect(recordedVLANMembers(subnet("inflight-a1"))[sw]).To(BeEmpty())
		Expect(recordedVLANMembers(subnet("inflight-b1"))[sw]).To(HaveLen(1))
	})
})

func (a *inflightVLANAgent) EnsureVLAN(context.Context, *agent.VLAN) (*agent.VLAN, error) {
	panic("no direct write expected")
}
