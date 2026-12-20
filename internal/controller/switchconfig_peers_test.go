// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// peerTestAgent runs onProbe when the delivery proves the connection, which
// is the last call before it sends.
type peerTestAgent struct {
	*switchConfigTestAgent
	onProbe func()
}

func (a *peerTestAgent) GetDeviceInfo(ctx context.Context) (*agent.SwitchDevice, error) {
	if hook := a.onProbe; hook != nil {
		a.onProbe = nil
		hook()
	}
	return a.switchConfigTestAgent.GetDeviceInfo(ctx)
}

// transactionalConn reports that the agent's transaction engine answered.
type transactionalConn struct{ *switchConfigTxnConn }

func (c *transactionalConn) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	out, err := c.ApplySwitchConfig(ctx, d)
	if out == nil {
		return nil, nil, err
	}
	return out, &agent.SwitchConfigReport{Transactional: true}, err
}

var _ = Describe("SwitchConfig delivery of peer-dependent kinds", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	newAgent := func() *peerTestAgent {
		return &peerTestAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"preflightEligible":true}`)}}}}
	}
	newSwitch := func(name, host string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{Management: api.Management{Host: host, Port: "50051"}}})).To(Succeed())
	}
	newReconciler := func(agents map[string]*peerTestAgent) *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{Network: NetworkReconciler{
			Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true, AllowRedundancy: true,
			NewAgentClient: func(_ context.Context, _ client.Reader, ref *corev1.LocalObjectReference, _ string) (agentclient.SwitchAgentClient, error) {
				return agents[ref.Name], nil
			},
		}}}
	}
	reconcile := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	settle := func(r *SwitchConfigReconciler, name string, done func() bool) {
		GinkgoHelper()
		for range 6 {
			if done() {
				return
			}
			reconcile(r, name)
		}
		Expect(done()).To(BeTrue())
	}
	applied := func(obj client.Object) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		c := meta.FindStatusCondition(*compileSourceConditions(obj), ConditionApplied)
		Expect(c).NotTo(BeNil())
		return c
	}
	status := func(name string) api.SwitchConfigStatus {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc.Status
	}
	sources := func(a *peerTestAgent) []string {
		var out []string
		for _, d := range a.deliveries {
			for _, e := range d.Entries {
				out = append(out, e.Source)
			}
		}
		return out
	}
	common := func(name string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}

	It("does not send an MLAG whose peer changed after it was staged", func() {
		const a, b = "mlag-send-a", "mlag-send-b"
		newSwitch(a, "192.0.2.151")
		newSwitch(b, "192.0.2.152")
		pair := map[string]*api.SwitchMLAG{}
		for local, remote := range map[string]string{a: b, b: a} {
			addresses := []api.RedundancyIPv4{"198.51.100.1", "198.51.100.2"}
			if local == b {
				addresses[0], addresses[1] = addresses[1], addresses[0]
			}
			pair[local] = &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: local}, Spec: api.SwitchMLAGSpec{NetworkResourceSpec: common(local),
				DomainID: 1, PeerSwitchRef: api.NetworkSwitchReference{Name: remote}, LocalAddress: addresses[0], PeerAddress: addresses[1], PeerLink: "PortChannel10", Members: []api.MLAGPortChannel{"PortChannel20"}}}
			Expect(k8sClient.Create(ctx, pair[local])).To(Succeed())
		}
		Expect(mlagSwitches(ctx, pair[a])).To(ConsistOf(
			ctrl.Request{NamespacedName: client.ObjectKey{Name: a}}, ctrl.Request{NamespacedName: client.ObjectKey{Name: b}}))
		agents := map[string]*peerTestAgent{a: newAgent(), b: newAgent()}
		r := newReconciler(agents)
		policy := func(p api.NetworkManagementPolicy) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pair[b]), pair[b])).To(Succeed())
			pair[b].Spec.ManagementPolicy = p
			Expect(k8sClient.Update(ctx, pair[b])).To(Succeed())
		}
		changed := false
		agents[a].onProbe = func() { changed = true; policy(api.NetworkManagementPolicyObserve) }
		settle(r, a, func() bool { return changed })
		Expect(agents[a].deliveries).To(BeEmpty())
		Expect(status(a).AttemptedGeneration).To(BeZero())
		c := applied(pair[a])
		Expect(c.Status).NotTo(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("DependencyChanged"))

		policy(api.NetworkManagementPolicyManage)
		settle(r, a, func() bool { return len(agents[a].deliveries) > 0 })
		Expect(sources(agents[a])).To(Equal([]string{"MLAG/" + a}))
		Expect(agents[a].requests).To(BeEmpty())
		Expect(applied(pair[a]).Status).To(Equal(metav1.ConditionTrue))

		By("keeping the applied side applied while the peer is unreachable")
		agents[b].readErr = errors.New("unreachable")
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: a}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: common(a), Name: "VrfA"}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		before := status(a).AppliedGeneration
		settle(r, a, func() bool { return status(a).AppliedGeneration > before })
		Expect(applied(pair[a]).Status).To(Equal(metav1.ConditionTrue))
		Expect(meta.IsStatusConditionTrue(pair[a].Status.Conditions, "Ready")).To(BeFalse())
	})

	It("leaves an EVPN whose mapping changed after it was staged out of the generation", func() {
		const name = "evpn-send"
		newSwitch(name, "192.0.2.153")
		tunnel := &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: common(name), Name: "vtep", SourceAddress: "192.0.2.1", EVPNNVO: "nvo"}}
		mapping := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: common(name), Tunnel: "vtep", VLANID: 10, VNI: 10010,
			RouteDistinguisher: "65000:10", ImportRouteTargets: []api.RouteIdentifier{"65000:10"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10"}}}
		evpn := &api.SwitchEVPN{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchEVPNSpec{NetworkResourceSpec: common(name), Tunnel: "vtep", AdminState: api.AdminStateUp, MappingRefs: []api.NetworkSwitchReference{{Name: name}}}}
		for _, o := range []client.Object{tunnel, mapping, evpn} {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		a := newAgent()
		r := newReconciler(map[string]*peerTestAgent{name: a})
		changed := false
		a.onProbe = func() {
			changed = true
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mapping), mapping)).To(Succeed())
			mapping.Spec.ManagementPolicy = api.NetworkManagementPolicyObserve
			Expect(k8sClient.Update(ctx, mapping)).To(Succeed())
		}
		settle(r, name, func() bool { return changed })
		Expect(sources(a)).NotTo(ContainElement("EVPN/" + name))
		Expect(sources(a)).To(ContainElement("VXLANTunnel/" + name))
		Expect(applied(evpn).Message).To(ContainSubstring("DependencyChanged"))
		Expect(status(name).AppliedGeneration).To(BeZero())
	})

	It("confirms a generation with an EVPN peer after the confirmation was lost and the manager restarted", func() {
		const name = "evpn-peer-confirm"
		newSwitch(name, "192.0.2.155")
		bgp := &api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: common(name), VRF: "default", Address: "192.0.2.2", RemoteASN: 65001, LocalAddress: "192.0.2.1", AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateDown}}
		evpn := &api.SwitchEVPNPeer{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: common(name), Role: "Transit", Address: "192.0.2.2", RemoteASN: 65001, LocalAddress: "192.0.2.1",
			ImportRouteTargets: []api.RouteIdentifier{"65000:1"}, ExportRouteTargets: []api.RouteIdentifier{"65000:1"}, AdminState: api.AdminStateDown}}
		tunnel := &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: common(name), Name: "vtep", SourceAddress: "192.0.2.1", EVPNNVO: "nvo"}}
		Expect(k8sClient.Create(ctx, tunnel)).To(Succeed())
		Expect(k8sClient.Create(ctx, bgp)).To(Succeed())
		Expect(k8sClient.Create(ctx, evpn)).To(Succeed())
		a := &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{}`)}}, txn: &txnAgent{applied: map[string]bool{}, saved: map[string]bool{}}}
		manager := func() *SwitchConfigReconciler {
			r := newReconciler(nil)
			r.Delivery.ConfirmInterval = time.Millisecond
			r.Delivery.Network.RecoveryOnSwitch = true
			r.Delivery.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				a.txn.connections++
				return &transactionalConn{&switchConfigTxnConn{switchConfigTestAgent: a, id: a.txn.connections}}, nil
			}
			return r
		}
		r := manager()
		settle(r, name, func() bool { return a.txn.saved[string(bgp.UID)] })
		Expect(a.txn.applied[string(evpn.UID)]).To(BeFalse(), "sent before its neighbor was saved")
		a.txn.dropConfirmations = 1
		settle(r, name, func() bool { return a.txn.applied[string(evpn.UID)] })
		Expect(a.txn.inflight).NotTo(BeNil())
		settle(manager(), name, func() bool { return a.txn.inflight == nil })
		Expect(a.txn.saved[string(evpn.UID)]).To(BeTrue())
	})

	It("delivers the managed admin state of a port with the generation", func() {
		const name = "port-send"
		newSwitch(name, "192.0.2.154")
		mtu := uint32(9100)
		port := func(suffix, native string, mtu *uint32, policy api.NetworkManagementPolicy) *api.SwitchInterface {
			return &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + suffix, Annotations: map[string]string{interfaceManageAdminAnnotation: "true"}}, Spec: api.SwitchInterfaceSpec{
				Handle: strings.ToLower(native), NativeName: native, SwitchRef: &corev1.LocalObjectReference{Name: name}, AdminState: api.AdminStateDown, ManagementPolicy: policy, MTU: mtu}}
		}
		// The admin-only port observes its MTU: only the admin state is
		// written for it.
		fields, admin := port("fields", "Ethernet0", &mtu, api.NetworkManagementPolicyManage), port("admin", "Ethernet4", &mtu, api.NetworkManagementPolicyObserve)
		Expect(k8sClient.Create(ctx, fields)).To(Succeed())
		Expect(k8sClient.Create(ctx, admin)).To(Succeed())
		a := newAgent()
		r := newReconciler(map[string]*peerTestAgent{name: a})
		settle(r, name, func() bool { return len(a.deliveries) > 0 })
		Expect(sources(a)).To(ContainElements("Port/"+fields.Name, "Port/"+admin.Name), "admin: %+v", applied(admin))
		Expect(a.requests).To(BeEmpty(), "the admin state was written outside the generation")
		specs := map[string]map[string]any{}
		for _, d := range a.deliveries {
			for _, e := range d.Entries {
				var spec map[string]any
				Expect(json.Unmarshal(e.Network.Spec, &spec)).To(Succeed())
				specs[e.Source] = spec
			}
		}
		Expect(specs["Port/"+fields.Name]).To(HaveKeyWithValue("managedAdminState", "down"))
		Expect(specs["Port/"+fields.Name]).To(HaveKeyWithValue("mtu", BeNumerically("==", 9100)))
		Expect(specs["Port/"+admin.Name]).To(HaveKeyWithValue("managedAdminState", "down"))
		Expect(specs["Port/"+admin.Name]).To(HaveKeyWithValue("managementPolicy", "Manage"))
		Expect(specs["Port/"+admin.Name]).NotTo(HaveKey("mtu"))
		settle(r, name, func() bool { return status(name).AppliedGeneration > 0 })
		Expect(applied(fields).Status).To(Equal(metav1.ConditionTrue))
		Expect(applied(admin).Status).To(Equal(metav1.ConditionTrue))
	})
})
