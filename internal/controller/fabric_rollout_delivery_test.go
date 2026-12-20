// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// These tests run the staged rollout with the compiler's own delivery, so
// that only the delivery writes the SwitchConfig status, as in a manager
// with --deliver-switchconfig.
var _ = Describe("Fabric staged rollout with SwitchConfig delivery", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	var now time.Time
	// Ahead of the real clock, which the settle period is counted by.
	BeforeEach(func() { now = time.Now().Add(time.Hour).Truncate(time.Second) })

	type pushed struct {
		agent    *switchConfigTestAgent
		compiler *SwitchConfigReconciler
	}
	// setup creates the fabric and its switches, each with its own agent and
	// a compiler that delivers through it.
	setup := func(fabric, subnet string, switches ...string) map[string]*pushed {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabric}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}})).To(Succeed())
		out := map[string]*pushed{}
		for i, name := range switches {
			Expect(k8sClient.Create(ctx, &api.Switch{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.FabricLabel: fabric}},
				Spec:       api.SwitchSpec{Management: api.Management{Host: subnet + strconv.Itoa(i+1), Port: "50051"}},
			})).To(Succeed())
			a := &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}
			out[name] = &pushed{agent: a, compiler: &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true, Delivery: &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, Network: NetworkReconciler{
				Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true,
				NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
					return a, nil
				},
			}}}}
		}
		return out
	}
	rollout := func() *FabricRolloutReconciler {
		return &FabricRolloutReconciler{Client: k8sClient, APIReader: k8sClient, DeliversSwitchConfig: true, Now: func() time.Time { return now }}
	}
	step := func(fabric string) {
		GinkgoHelper()
		_, err := rollout().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: fabric}})
		Expect(err).NotTo(HaveOccurred())
	}
	compile := func(sws map[string]*pushed, names ...string) {
		GinkgoHelper()
		for _, name := range names {
			_, err := sws[name].compiler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
			// A new VRF is not on the switch until a delivery wrote it.
			sws[name].agent.current = &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}
		}
	}
	change := func(vrf string, switches ...string) {
		GinkgoHelper()
		for _, sw := range switches {
			Expect(k8sClient.Create(ctx, &api.SwitchVRF{
				ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + strings.ToLower(vrf)},
				Spec: api.SwitchVRFSpec{NetworkResourceSpec: api.NetworkResourceSpec{
					SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage,
				}, Name: "Vrf" + vrf},
			})).To(Succeed())
		}
	}
	switchConfig := func(sw string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
		return sc
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	fabricRollout := func(name string) *api.FabricRolloutStatus {
		GinkgoHelper()
		f := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, f)).To(Succeed())
		return f.Status.Rollout
	}
	vrfs := func(sw string) []string {
		GinkgoHelper()
		var names []string
		for _, v := range switchConfig(sw).Spec.VRFs {
			names = append(names, v.Name)
		}
		return names
	}
	// converged compiles until every switch applied its SwitchConfig, as
	// the delivery's retries would.
	converged := func(sws map[string]*pushed, names ...string) {
		GinkgoHelper()
		for range 3 {
			compile(sws, names...)
		}
		for _, name := range names {
			Expect(switchConfigHealthy(switchConfig(name))).To(BeTrue(), name)
		}
	}
	// finish plays the rollout to its end, compiling as the delivery's
	// retries would.
	finish := func(fabric string, sws map[string]*pushed, names ...string) {
		GinkgoHelper()
		for range 2 * len(names) {
			step(fabric)
			st := fabricRollout(fabric)
			if st.Phase == api.FabricRolloutComplete {
				return
			}
			Expect(st.Phase).To(Equal(api.FabricRolloutProgressing), st.Message)
			compile(sws, releaseNames(st.Batch)...)
			compile(sws, releaseNames(st.Batch)...)
			compile(sws, names...)
		}
		Expect(fabricRollout(fabric).Phase).To(Equal(api.FabricRolloutComplete))
	}

	It("drops a released revision that is superseded before it was sent, and releases the newest one in order", func() {
		const f = "rod-unsent"
		names := []string{f + "-a", f + "-b"}
		sws := setup(f, "198.51.100.", names...)
		change("Base", names...)
		converged(sws, names...)
		step(f)
		Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutComplete))

		change("One", names...)
		compile(sws, names...)
		step(f)
		Expect(releaseNames(fabricRollout(f).Batch)).To(Equal([]string{names[0]}))
		By("writing the released revision while the write gates keep the delivery from sending it")
		sws[names[0]].compiler.Delivery.Network.AllowNetworkConfig = false
		compile(sws, names[0])
		sws[names[0]].compiler.Delivery.Network.AllowNetworkConfig = true
		Expect(vrfs(names[0])).To(ContainElement("VrfOne"))
		sc := switchConfig(names[0])
		Expect(sc.Status.AttemptedGeneration).NotTo(Equal(sc.Generation), "nothing was sent yet")

		By("a newer change arriving before the next delivery round")
		change("Two", names...)
		compile(sws, names...)
		sent := len(sws[names[0]].agent.deliveries)
		compile(sws, names[0])
		Expect(sws[names[0]].agent.deliveries).To(HaveLen(sent), "a held revision is never sent")
		Expect(getSwitch(names[0]).Status.PendingSwitchConfig).NotTo(BeNil())

		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutProgressing))
		Expect(releaseNames(st.Batch)).To(Equal([]string{names[0]}), "the newest revision starts again at the first switch")
		Expect(containsRelease(st.Batch, names[0], getSwitch(names[0]).Status.PendingSwitchConfig.Revision)).To(BeTrue(),
			"the unsent revision leaves the batch and the newest one starts again at the first switch")
		Expect(vrfs(names[1])).NotTo(ContainElement("VrfOne"))

		finish(f, sws, names...)
		for _, name := range names {
			Expect(vrfs(name)).To(ContainElements("VrfOne", "VrfTwo"))
			Expect(switchConfigHealthy(switchConfig(name))).To(BeTrue())
		}
	})

	// kubermatic-labs/sonic-operator#123: the compiler decides from the
	// batch it read; a rollout step that withdraws the release or aborts
	// before the send must still stop it.
	for _, tc := range []struct {
		name   string
		subnet string
		change func(st *api.FabricRolloutStatus)
	}{
		{"aborts", "198.51.102.", func(st *api.FabricRolloutStatus) { st.Aborted = true }},
		{"withdraws the release", "198.51.103.", func(st *api.FabricRolloutStatus) { st.Batch = nil; st.BatchStartedAt = nil }},
	} {
		It("does not send a released revision when the rollout "+tc.name+" after the compile read the batch", func() {
			f := "rod-race-" + strings.ReplaceAll(tc.name, " ", "-")
			names := []string{f + "-a", f + "-b"}
			sws := setup(f, tc.subnet, names...)
			change("Base", names...)
			converged(sws, names...)
			step(f)
			Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutComplete))

			change("One", names...)
			compile(sws, names...)
			step(f)
			Expect(releaseNames(fabricRollout(f).Batch)).To(Equal([]string{names[0]}))

			By("the rollout changing its status while the delivery connects, after the compile read the batch")
			d := sws[names[0]].compiler.Delivery
			connect := d.Network.NewAgentClient
			d.Network.NewAgentClient = func(ctx context.Context, c client.Reader, ref *corev1.LocalObjectReference, ns string) (agentclient.SwitchAgentClient, error) {
				Eventually(func() error {
					fb := &api.Fabric{}
					if err := k8sClient.Get(ctx, client.ObjectKey{Name: f}, fb); err != nil {
						return err
					}
					tc.change(fb.Status.Rollout)
					return k8sClient.Status().Update(ctx, fb)
				}).Should(Succeed())
				d.Network.NewAgentClient = connect
				return connect(ctx, c, ref, ns)
			}
			sent := len(sws[names[0]].agent.deliveries)
			compile(sws, names[0])
			Expect(vrfs(names[0])).To(ContainElement("VrfOne"), "the compile wrote the released revision")
			Expect(sws[names[0]].agent.deliveries).To(HaveLen(sent), "nothing is sent once the rollout no longer releases the revision")
			sc := switchConfig(names[0])
			Expect(sc.Status.AttemptedGeneration).To(BeNumerically("<", sc.Generation), "the generation is not recorded as attempted")

			By("holding the written generation in later rounds")
			compile(sws, names[0])
			Expect(sws[names[0]].agent.deliveries).To(HaveLen(sent))
		})
	}

	It("pauses at once when a sent revision that has not applied is superseded, and continues on resume", func() {
		const f = "rod-sent"
		names := []string{f + "-a", f + "-b"}
		sws := setup(f, "198.51.101.", names...)
		change("Base", names...)
		converged(sws, names...)
		step(f)

		change("One", names...)
		compile(sws, names...)
		step(f)
		By("sending the released revision, which the switch does not apply")
		sws[names[0]].agent.failSource = sourceID("VRF", names[0]+"-one")
		compile(sws, names[0])
		compile(sws, names[0])
		sc := switchConfig(names[0])
		Expect(sc.Status.AttemptedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.AppliedGeneration).NotTo(Equal(sc.Generation))

		change("Two", names...)
		compile(sws, names...)
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonSuperseded))
		Expect(st.Stalled).To(Equal([]string{names[0]}))
		Expect(st.Message).To(ContainSubstring(names[0]))
		Expect(vrfs(names[1])).NotTo(ContainElement("VrfOne"))

		By("continuing on resume with the newest revision, from the first switch")
		Eventually(func() error {
			fb := &api.Fabric{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: f}, fb); err != nil {
				return err
			}
			fb.Spec.Rollout.Resume = "1"
			return k8sClient.Update(ctx, fb)
		}).Should(Succeed())
		sws[names[0]].agent.failSource = ""
		step(f)
		st = fabricRollout(f)
		Expect(releaseNames(st.Batch)).To(Equal([]string{names[0]}))
		Expect(st.Stalled).To(BeEmpty(), "a stalled switch that is released again is tracked by its batch")
		finish(f, sws, names...)
		for _, name := range names {
			Expect(vrfs(name)).To(ContainElements("VrfOne", "VrfTwo"))
		}
	})
})
