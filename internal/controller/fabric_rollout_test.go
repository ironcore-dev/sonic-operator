// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The rollout tests drive the compiler and the rollout controller by hand
// against envtest. Status writes on the SwitchConfigs play the switches.
var _ = Describe("Fabric staged rollout", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	var now time.Time
	// The clock is ahead of the compiler's: the settle period counts from
	// when the compiler first held a revision, by the real clock.
	BeforeEach(func() { now = time.Now().Add(time.Hour).Truncate(time.Second) })

	compiler := func() *SwitchConfigReconciler {
		return &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}
	}
	// rollout returns a new reconciler each time, as a restarted manager
	// would have: the rollout keeps no state outside the API objects.
	rollout := func() *FabricRolloutReconciler {
		return &FabricRolloutReconciler{Client: k8sClient, Now: func() time.Time { return now }}
	}

	newFabric := func(name string, spec api.FabricRollout) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.FabricSpec{Rollout: &spec}})).To(Succeed())
	}
	fabricRollout := func(name string) *api.FabricRolloutStatus {
		GinkgoHelper()
		f := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, f)).To(Succeed())
		return f.Status.Rollout
	}
	updateRollout := func(name string, mutate func(*api.FabricRollout)) {
		GinkgoHelper()
		f := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, f)).To(Succeed())
		mutate(f.Spec.Rollout)
		Expect(k8sClient.Update(ctx, f)).To(Succeed())
	}
	newSwitch := func(name, fabric string, labels map[string]string) {
		GinkgoHelper()
		l := map[string]string{}
		for k, v := range labels {
			l[k] = v
		}
		if fabric != "" {
			l[api.FabricLabel] = fabric
		}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l}})).To(Succeed())
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	// change adds one VRF to each switch, which changes its SwitchConfig.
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
	compile := func(switches ...string) {
		GinkgoHelper()
		for _, sw := range switches {
			_, err := compiler().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	step := func(fabric string) time.Duration {
		GinkgoHelper()
		res, err := rollout().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: fabric}})
		Expect(err).NotTo(HaveOccurred())
		return res.RequeueAfter
	}
	switchConfig := func(sw string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
		return sc
	}
	generation := func(sw string) int64 { GinkgoHelper(); return switchConfig(sw).Generation }
	vrfs := func(sw string) []string {
		GinkgoHelper()
		var names []string
		for _, v := range switchConfig(sw).Spec.VRFs {
			names = append(names, v.Name)
		}
		return names
	}
	// apply plays a switch that applied its current generation.
	apply := func(switches ...string) {
		GinkgoHelper()
		for _, sw := range switches {
			sc := switchConfig(sw)
			sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
			for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
				meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
			}
			Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		}
	}
	// fail plays a switch that rolled back its current generation.
	fail := func(sw string) {
		GinkgoHelper()
		sc := switchConfig(sw)
		sc.Status.AttemptedGeneration, sc.Status.FailedGeneration = sc.Generation, sc.Generation
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionFalse, Reason: api.SwitchConfigReasonRolledBack, ObservedGeneration: sc.Generation})
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	}
	batch := func(fabric string) []string {
		GinkgoHelper()
		st := fabricRollout(fabric)
		Expect(st).NotTo(BeNil())
		return releaseNames(st.Batch)
	}
	// converge creates the first SwitchConfig of each switch and plays its
	// apply, so every test starts from a converged fabric.
	converge := func(fabric string, switches ...string) {
		GinkgoHelper()
		change("Base", switches...)
		compile(switches...)
		for _, sw := range switches {
			Expect(generation(sw)).To(Equal(int64(1)), "the first SwitchConfig of a switch is not staged")
		}
		apply(switches...)
		step(fabric)
		Expect(fabricRollout(fabric).Phase).To(Equal(api.FabricRolloutComplete))
	}

	It("releases batch by batch in stage and name order, one MLAG member and one spine at a time", func() {
		const f = "ro-order"
		leaves := []string{f + "-leaf-a", f + "-leaf-b", f + "-leaf-c", f + "-leaf-d"}
		spines := []string{f + "-spine-1", f + "-spine-2"}
		all := append(append([]string{}, leaves...), spines...)
		newFabric(f, api.FabricRollout{
			BatchSize:     2,
			Stages:        []api.FabricRolloutStage{{Name: "leaves", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "leaf"}}}},
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}},
		})
		for _, sw := range leaves {
			newSwitch(sw, f, map[string]string{"role": "leaf"})
		}
		for _, sw := range spines {
			newSwitch(sw, f, map[string]string{"role": "spine"})
		}
		Expect(k8sClient.Create(ctx, &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: f + "-mlag"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: leaves[0]}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: leaves[1]},
			LocalAddress: "10.0.0.1", PeerAddress: "10.0.0.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}})).To(Succeed())
		converge(f, all...)
		Expect(getSwitch(leaves[0]).Status.SwitchConfigRevision).To(Equal(switchConfigRevision(&switchConfig(leaves[0]).Spec)))
		Expect(getSwitch(leaves[0]).Status.PendingSwitchConfig).To(BeNil())

		By("holding a change that touches every switch")
		change("New", all...)
		compile(all...)
		for _, sw := range all {
			Expect(generation(sw)).To(Equal(int64(1)), sw)
			p := getSwitch(sw).Status.PendingSwitchConfig
			Expect(p).NotTo(BeNil(), sw)
			Expect(p.Fabric).To(Equal(f))
			c := meta.FindStatusCondition(getSwitch(sw).Status.Conditions, ConditionCompiled)
			Expect(c.Status).To(Equal(metav1.ConditionTrue))
			Expect(c.Reason).To(Equal(compiledReasonRolloutPending))
		}
		vrf := &api.SwitchVRF{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: leaves[0] + "-new"}, vrf)).To(Succeed())
		c := meta.FindStatusCondition(vrf.Status.Conditions, ConditionCompiled)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Message).To(ContainSubstring("waits for its batch"))

		var order [][]string
		for range 10 {
			step(f)
			st := fabricRollout(f)
			if st.Phase == api.FabricRolloutComplete {
				break
			}
			Expect(st.Phase).To(Equal(api.FabricRolloutProgressing))
			released := releaseNames(st.Batch)
			order = append(order, released)
			compile(all...)
			for _, sw := range all {
				switch {
				case slices.Contains(released, sw):
					Expect(vrfs(sw)).To(ContainElement("VrfNew"), sw)
				case !containsAny(order, sw):
					Expect(vrfs(sw)).NotTo(ContainElement("VrfNew"), "%s is not released yet", sw)
				}
			}
			By("waiting while a released switch has not applied")
			step(f)
			Expect(batch(f)).To(Equal(released))
			apply(released...)
		}
		Expect(order).To(Equal([][]string{
			{leaves[0], leaves[2]}, // leaf-b is leaf-a's MLAG peer
			{leaves[1], leaves[3]},
			{spines[0]}, // one spine at a time
			{spines[1]},
		}))
		st := fabricRollout(f)
		Expect(st.BatchNumber).To(Equal(int64(4)))
		Expect(st.PendingSwitches).To(BeZero())
		for _, sw := range all {
			Expect(getSwitch(sw).Status.PendingSwitchConfig).To(BeNil())
		}
	})

	It("releases no later stage while the compiler has not reached a switch of an earlier stage", func() {
		const f = "ro-lag"
		canary, leaf := f+"-a-canary", f+"-z-leaf"
		newFabric(f, api.FabricRollout{Stages: []api.FabricRolloutStage{
			{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}},
		}})
		newSwitch(canary, f, map[string]string{"canary": "true"})
		newSwitch(leaf, f, nil)
		converge(f, canary, leaf)

		By("compiling a fabric-wide change for the leaf before the canary")
		change("New", canary, leaf)
		compile(leaf)
		step(f)
		st := fabricRollout(f)
		Expect(st.Batch).To(BeEmpty(), "the canary stage is not compiled yet")
		Expect(st.Phase).To(Equal(api.FabricRolloutProgressing))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonWaitingForCompile))
		Expect(st.Message).To(ContainSubstring(canary))

		By("reporting a canary the compiler cannot write, instead of skipping it")
		tooSmall := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true, SizeBudget: 64}
		_, err := tooSmall.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: canary}})
		Expect(err).NotTo(HaveOccurred())
		step(f)
		st = fabricRollout(f)
		Expect(st.Batch).To(BeEmpty())
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonWaitingForCompile))
		Expect(st.Message).To(ContainSubstring(canary))
		Expect(st.Message).To(ContainSubstring(compiledReasonTooLarge))

		By("releasing the canary first once it is compiled")
		compile(canary)
		step(f)
		Expect(batch(f)).To(Equal([]string{canary}))
		compile(canary, leaf)
		apply(canary)
		step(f)
		Expect(batch(f)).To(Equal([]string{leaf}))
	})

	It("releases a repair ahead of its stage only once the compiler compiled it against its current inputs", func() {
		const f = "ro-repair-lag"
		canary, peer := f+"-a", f+"-b"
		newFabric(f, api.FabricRollout{BatchSize: 2, Stages: []api.FabricRolloutStage{
			{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}},
		}})
		newSwitch(canary, f, map[string]string{"canary": "true"})
		newSwitch(peer, f, nil)
		Expect(k8sClient.Create(ctx, &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: f + "-mlag"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: canary}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: peer},
			LocalAddress: "10.0.0.1", PeerAddress: "10.0.0.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}})).To(Succeed())
		converge(f, canary, peer)

		By("rolling out a bad change that the canary applies and its later-stage peer rolls back")
		change("Bad", canary, peer)
		compile(canary, peer)
		step(f)
		Expect(batch(f)).To(Equal([]string{canary}))
		compile(canary)
		apply(canary)
		step(f)
		Expect(batch(f)).To(Equal([]string{peer}))
		compile(peer)
		fail(peer)
		step(f)
		Expect(fabricRollout(f).Reason).To(Equal(api.FabricRolloutReasonFailed))
		updateRollout(f, func(r *api.FabricRollout) { r.Resume = "1" })
		step(f)

		By("compiling a fix for both, then reverting the peer's bad change without compiling it")
		change("Fix", canary, peer)
		compile(canary, peer)
		stale := getSwitch(peer).Status.PendingSwitchConfig
		Expect(stale).NotTo(BeNil())
		Expect(k8sClient.Delete(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: peer + "-bad"}})).To(Succeed())
		step(f)
		st := fabricRollout(f)
		Expect(st.Batch).To(BeEmpty(), "the peer's held revision still carries the reverted change")
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonWaitingForCompile))
		Expect(st.Message).To(ContainSubstring(peer))

		By("releasing the repair once the compiler compiled it")
		compile(peer)
		fresh := getSwitch(peer).Status.PendingSwitchConfig
		Expect(fresh).NotTo(BeNil())
		Expect(fresh.Revision).NotTo(Equal(stale.Revision))
		step(f)
		st = fabricRollout(f)
		Expect(releaseNames(st.Batch)).To(Equal([]string{peer}))
		Expect(containsRelease(st.Batch, peer, fresh.Revision)).To(BeTrue())
		compile(peer)
		Expect(vrfs(peer)).To(ContainElement("VrfFix"))
		Expect(vrfs(peer)).NotTo(ContainElement("VrfBad"))
	})

	It("sends no written revision after an abort, even to a switch the abort lists as stalled", func() {
		const f = "ro-abort-unsent"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
		compile(sws[0])
		written := switchConfig(sws[0])
		Expect(written.Status.AttemptedGeneration).To(BeNumerically("<", written.Generation), "written, not sent")

		updateRollout(f, func(r *api.FabricRollout) { r.Abort = "stop" })
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutAborted))
		Expect(st.Stalled).To(Equal([]string{sws[0]}))

		delivering := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true, Delivery: &SwitchConfigDelivery{}}
		desired := written.DeepCopy()
		_, held, err := delivering.rolloutDecision(ctx, getSwitch(sws[0]), written.DeepCopy(), true, desired)
		Expect(err).NotTo(HaveOccurred())
		Expect(held).To(Equal(switchConfigRevision(&written.Spec)), "an abort holds a written revision that was never sent")

		updateRollout(f, func(r *api.FabricRollout) { r.Resume = "go" })
		step(f)
		_, held, err = delivering.rolloutDecision(ctx, getSwitch(sws[0]), written.DeepCopy(), true, desired)
		Expect(err).NotTo(HaveOccurred())
		Expect(held).To(BeEmpty(), "after a resume a stalled switch gets the revision it was released with")
	})

	It("pauses on a failed switch, keeps later batches on their previous config and continues on resume", func() {
		const f = "ro-fail"
		sws := []string{f + "-a", f + "-b", f + "-c"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
		compile(sws...)
		fail(sws[0])

		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonFailed))
		Expect(st.Message).To(ContainSubstring(sws[0]))
		Expect(st.Failed).To(Equal([]api.FabricRolloutRelease{{Switch: sws[0], Revision: switchConfigRevision(&switchConfig(sws[0]).Spec)}}))
		Expect(st.Batch).To(BeEmpty())

		By("keeping the later batches on their previous SwitchConfig")
		step(f)
		compile(sws...)
		Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutPaused))
		Expect(generation(sws[1])).To(Equal(int64(1)))
		Expect(generation(sws[2])).To(Equal(int64(1)))

		By("continuing after a manual resume")
		updateRollout(f, func(r *api.FabricRollout) { r.Resume = "1" })
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[1]}))
		Expect(fabricRollout(f).Failed).To(HaveLen(1), "the failed switch stays listed until its revision changes")
		compile(sws...)
		apply(sws[1])
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[2]}))
		compile(sws...)
		apply(sws[2])
		step(f)
		st = fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutDegraded), "a switch that rolled back its released revision has not applied it")
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonUnconverged))
		Expect(st.Message).To(ContainSubstring("failed: " + sws[0]))

		By("dropping the failure once the switch's revision changes")
		change("Fix", sws[0])
		compile(sws[0])
		step(f)
		compile(sws[0])
		apply(sws[0])
		step(f)
		st = fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutComplete))
		Expect(st.Failed).To(BeEmpty())
	})

	It("records a failure and continues without pauseOnFailure", func() {
		const f = "ro-nopause"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{PauseOnFailure: ptrTo(false)})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		compile(sws...)
		fail(sws[0])
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutProgressing))
		Expect(releaseNames(st.Batch)).To(Equal([]string{sws[1]}))
		Expect(releaseNames(st.Failed)).To(Equal([]string{sws[0]}))
		Expect(st.Message).To(ContainSubstring("failed: " + sws[0]))
	})

	It("pauses at the progress deadline when a switch is unreachable, and names it", func() {
		const f = "ro-unreachable"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{ProgressDeadlineSeconds: 60})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		requeue := step(f)
		Expect(requeue).To(BeNumerically(">", 59*time.Second), "the deadline is checked without any event")
		Expect(requeue).To(BeNumerically("<=", 61*time.Second))
		compile(sws...)

		By("waiting until the deadline")
		now = now.Add(30 * time.Second)
		step(f)
		Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutProgressing))

		now = now.Add(31 * time.Second)
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonDeadlineExceeded))
		Expect(st.Stalled).To(Equal([]string{sws[0]}))
		Expect(st.Message).To(ContainSubstring(sws[0]))
		compile(sws...)
		Expect(generation(sws[1])).To(Equal(int64(1)))

		By("continuing without the stalled switch after a resume")
		updateRollout(f, func(r *api.FabricRollout) { r.Resume = "after-outage" })
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[1]}))
		Expect(fabricRollout(f).Stalled).To(Equal([]string{sws[0]}), "the rollout no longer waits for the stalled switch, but still lists it")
		Expect(vrfs(sws[0])).To(ContainElement("VrfNew"), "the stalled switch keeps its released revision")
		compile(sws...)
		apply(sws[1])
		step(f)
		st = fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutDegraded), "not Complete while a released revision is not applied")
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonUnconverged))
		Expect(st.Stalled).To(Equal([]string{sws[0]}))
		Expect(st.Message).To(ContainSubstring("stalled: " + sws[0]))

		By("completing once the stalled switch applies its revision")
		apply(sws[0])
		step(f)
		st = fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutComplete))
		Expect(st.Stalled).To(BeEmpty())
	})

	It("rolls out the newest revision from the first batch again when a change supersedes the rollout", func() {
		const f = "ro-supersede"
		sws := []string{f + "-a", f + "-b", f + "-c"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("One", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
		compile(sws...)
		Expect(vrfs(sws[0])).To(ContainElement("VrfOne"))

		By("a second change arriving while the first batch converges")
		change("Two", sws...)
		compile(sws...)
		for _, sw := range sws {
			Expect(getSwitch(sw).Status.PendingSwitchConfig).NotTo(BeNil(), sw)
		}
		Expect(generation(sws[1])).To(Equal(int64(1)))
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}), "the batch still waits for the revision it released")
		apply(sws[0])
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}), "the newest revision starts again at the first switch")
		compile(sws...)
		Expect(vrfs(sws[0])).To(ContainElements("VrfOne", "VrfTwo"))
		Expect(vrfs(sws[1])).NotTo(ContainElement("VrfOne"), "a later batch never gets the superseded revision")

		By("dropping a released revision that is superseded before it is written")
		apply(sws[0])
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[1]}))
		change("Three", sws[1])
		compile(sws[1])
		Expect(vrfs(sws[1])).NotTo(ContainElement("VrfTwo"), "the released revision is no longer what the compiler produces")
		step(f)
		st := fabricRollout(f)
		Expect(releaseNames(st.Batch)).To(Equal([]string{sws[1]}))
		Expect(st.Batch[0].Revision).To(Equal(getSwitch(sws[1]).Status.PendingSwitchConfig.Revision))
		compile(sws[1])
		Expect(vrfs(sws[1])).To(ContainElements("VrfOne", "VrfTwo", "VrfThree"))
	})

	It("records the revision the switch has, not an older one the cache still serves, while it holds a newer one", func() {
		const f = "ro-stale"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		stale := switchConfig(sws[0])
		change("One", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
		compile(sws[0])
		written := switchConfigRevision(&switchConfig(sws[0]).Spec)
		Expect(getSwitch(sws[0]).Status.SwitchConfigRevision).To(Equal(written))

		By("holding a newer change while the SwitchConfig cache still serves the previous revision")
		change("Two", sws[0])
		lagging := &SwitchConfigReconciler{Client: staleSwitchConfigClient{Client: k8sClient, stale: stale}, APIReader: k8sClient, StagedRollout: true}
		_, err := lagging.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sws[0]}})
		Expect(err).NotTo(HaveOccurred())
		Expect(getSwitch(sws[0]).Status.PendingSwitchConfig).NotTo(BeNil())
		Expect(getSwitch(sws[0]).Status.SwitchConfigRevision).To(Equal(written), "the switch has the released revision")
		Expect(vrfs(sws[0])).To(ContainElement("VrfOne"))

		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}), "the batch waits for the released revision, and releases no other switch")

		By("reverting both changes while the cache still serves the previous revision")
		for _, vrf := range []string{"one", "two"} {
			Expect(k8sClient.Delete(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: sws[0] + "-" + vrf}})).To(Succeed())
		}
		_, err = lagging.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sws[0]}})
		Expect(err).NotTo(HaveOccurred())
		Expect(getSwitch(sws[0]).Status.SwitchConfigRevision).To(Equal(written), "the switch still has the released revision")
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
	})

	It("reports a switch whose withdrawn release was written by a compile that read the Fabric before the abort", func() {
		const f = "ro-abort-race"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))

		By("aborting between the compiler's read of the Fabric and its write")
		racing := &SwitchConfigReconciler{Client: k8sClient, StagedRollout: true, APIReader: &afterFabricRead{Reader: k8sClient, fabric: f, then: func() {
			updateRollout(f, func(r *api.FabricRollout) { r.Abort = "stop" })
			step(f)
			Expect(fabricRollout(f).Aborted).To(BeTrue())
		}}}
		_, err := racing.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sws[0]}})
		Expect(err).NotTo(HaveOccurred())
		Expect(vrfs(sws[0])).To(ContainElement("VrfNew"), "the window between the read and the write cannot be closed")

		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutAborted))
		Expect(st.Batch).To(BeEmpty())
		Expect(st.Stalled).To(Equal([]string{sws[0]}), "the rollout reports the switch until it applies the revision")
		Expect(generation(sws[1])).To(Equal(int64(1)))
		apply(sws[0])
		step(f)
		Expect(fabricRollout(f).Stalled).To(BeEmpty())
	})

	It("clears the rollout status when the manager runs without staged rollout", func() {
		const f = "ro-off"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		updateRollout(f, func(r *api.FabricRollout) { r.Abort = "stop" })
		step(f)
		Expect(getSwitch(sws[0]).Status.PendingSwitchConfig).NotTo(BeNil())
		before := fabricRollout(f)

		By("compiling with the flag off")
		off := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}
		for _, sw := range sws {
			_, err := off.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
			Expect(err).NotTo(HaveOccurred())
			Expect(vrfs(sw)).To(ContainElement("VrfNew"), "every revision is written at once")
			st := getSwitch(sw).Status
			Expect(st.PendingSwitchConfig).To(BeNil(), sw)
			Expect(st.SwitchConfigRevision).To(BeEmpty(), sw)
		}
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutInactive))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonDisabled))
		Expect(st.Aborted).To(BeFalse())
		Expect(st.ObservedAbort).To(Equal("stop"), "a manager with the flag again does not act on the same abort twice")
		Expect(st.BatchNumber).To(Equal(before.BatchNumber))

		By("leaving objects without rollout status alone")
		const g = "ro-never"
		newFabric(g, api.FabricRollout{})
		newSwitch(g+"-a", g, nil)
		change("New", g+"-a")
		fb := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: g}, fb)).To(Succeed())
		for range 2 {
			_, err := off.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: g + "-a"}})
			Expect(err).NotTo(HaveOccurred())
		}
		after := &api.Fabric{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: g}, after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(fb.ResourceVersion))
		Expect(after.Status.Rollout).To(BeNil())

		By("continuing from the inactive status when the flag is on again")
		step(f)
		st = fabricRollout(f)
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonWaitingForCompile), "the switches lost their compiled inputs with the flag off")
		compile(sws...) // a manager compiles every switch when it starts
		step(f)
		st = fabricRollout(f)
		Expect(st.Aborted).To(BeFalse(), "the abort value already acted on is not acted on again")
		Expect(st.Phase).To(Equal(api.FabricRolloutDegraded), "the revisions written with the flag off have not applied")
		Expect(st.Stalled).To(ConsistOf(sws))
		apply(sws...)
		step(f)
		Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutComplete))
	})

	It("continues after a manager restart from the API objects alone", func() {
		const f = "ro-restart"
		sws := []string{f + "-a", f + "-b"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		before := fabricRollout(f)
		Expect(releaseNames(before.Batch)).To(Equal([]string{sws[0]}))

		// Every call below uses new reconciler instances, as after a
		// restart between the release and the compiler's write.
		step(f)
		Expect(fabricRollout(f)).To(Equal(before), "a restarted rollout neither re-releases nor skips the batch")
		compile(sws...)
		Expect(generation(sws[0])).To(Equal(int64(2)))
		Expect(generation(sws[1])).To(Equal(int64(1)))
		apply(sws[0])
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[1]}))
		Expect(fabricRollout(f).BatchNumber).To(Equal(before.BatchNumber + 1))
	})

	It("handles switches that join or leave the fabric during a rollout", func() {
		const f = "ro-members"
		sws := []string{f + "-a", f + "-b", f + "-c"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[0]}))
		compile(sws...)

		By("finishing a batch whose only switch was deleted")
		Expect(k8sClient.Delete(ctx, getSwitch(sws[0]))).To(Succeed())
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[1]}))

		By("writing at once for a switch that leaves the fabric")
		sw := getSwitch(sws[2])
		delete(sw.Labels, api.FabricLabel)
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		compile(sws[2])
		Expect(vrfs(sws[2])).To(ContainElement("VrfNew"))
		Expect(getSwitch(sws[2]).Status.PendingSwitchConfig).To(BeNil())
		Expect(getSwitch(sws[2]).Status.SwitchConfigRevision).To(BeEmpty())

		By("creating the first SwitchConfig of a joining switch at once and staging its changes")
		joined := f + "-d"
		newSwitch(joined, f, nil)
		change("New", joined)
		compile(joined)
		Expect(generation(joined)).To(Equal(int64(1)))
		change("Later", joined)
		compile(joined)
		Expect(generation(joined)).To(Equal(int64(1)))
		compile(sws[1])
		apply(sws[1])
		step(f)
		Expect(batch(f)).To(Equal([]string{joined}))
		st := fabricRollout(f)
		Expect(st.PendingSwitches).To(Equal(int32(1)))
	})

	It("holds every revision on abort, including later ones, and releases them in order on resume", func() {
		const f = "ro-abort"
		sws := []string{f + "-a", f + "-b", f + "-c"}
		newFabric(f, api.FabricRollout{})
		for _, sw := range sws {
			newSwitch(sw, f, nil)
		}
		converge(f, sws...)
		change("New", sws[0], sws[1])
		compile(sws...)
		step(f)
		compile(sws...)

		updateRollout(f, func(r *api.FabricRollout) { r.Abort = "stop" })
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutAborted))
		Expect(st.Aborted).To(BeTrue())
		Expect(st.Batch).To(BeEmpty())
		Expect(vrfs(sws[0])).To(ContainElement("VrfNew"), "an abort does not revert an updated switch")
		compile(sws...)
		apply(sws[0])
		step(f)
		Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutAborted))
		Expect(generation(sws[1])).To(Equal(int64(1)))

		By("holding the same change compiled after the abort, and a newer one")
		change("New", sws[2])
		change("Other", sws[1])
		compile(sws...)
		for range 2 {
			step(f)
			st = fabricRollout(f)
			Expect(st.Phase).To(Equal(api.FabricRolloutAborted))
			Expect(st.Batch).To(BeEmpty())
			Expect(st.PendingSwitches).To(Equal(int32(2)))
			compile(sws...)
		}
		Expect(generation(sws[1])).To(Equal(int64(1)))
		Expect(generation(sws[2])).To(Equal(int64(1)))

		By("releasing the held revisions in order on resume")
		updateRollout(f, func(r *api.FabricRollout) { r.Resume = "go" })
		step(f)
		st = fabricRollout(f)
		Expect(st.Aborted).To(BeFalse())
		Expect(releaseNames(st.Batch)).To(Equal([]string{sws[1]}))
		compile(sws...)
		apply(sws[1])
		step(f)
		Expect(batch(f)).To(Equal([]string{sws[2]}))
	})

	It("releases no batch while paused", func() {
		const f = "ro-paused"
		sws := []string{f + "-a"}
		newFabric(f, api.FabricRollout{Paused: true})
		newSwitch(sws[0], f, nil)
		converge(f, sws...)
		change("New", sws...)
		compile(sws...)
		step(f)
		st := fabricRollout(f)
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonManual))
		Expect(st.Batch).To(BeEmpty())
		updateRollout(f, func(r *api.FabricRollout) { r.Paused = false })
		step(f)
		Expect(batch(f)).To(Equal(sws))
	})

	It("writes every revision at once, as without a rollout, outside a staged fabric", func() {
		const f = "ro-none"
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: f}})).To(Succeed())
		newFabric(f+"-staged", api.FabricRollout{})
		cases := map[string]*SwitchConfigReconciler{
			f + "-no-rollout": compiler(),
			f + "-no-label":   compiler(),
			f + "-no-fabric":  compiler(),
			f + "-disabled":   {Client: k8sClient, APIReader: k8sClient},
		}
		newSwitch(f+"-no-rollout", f, nil)
		newSwitch(f+"-no-label", "", nil)
		newSwitch(f+"-no-fabric", f+"-missing", nil)
		newSwitch(f+"-disabled", f+"-staged", nil)
		for sw, r := range cases {
			for i, vrf := range []string{"One", "Two"} {
				change(vrf, sw)
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
				Expect(err).NotTo(HaveOccurred())
				Expect(generation(sw)).To(Equal(int64(i+1)), sw)
			}
			st := getSwitch(sw).Status
			Expect(st.PendingSwitchConfig).To(BeNil(), sw)
			Expect(st.SwitchConfigRevision).To(BeEmpty(), sw)
		}
	})

	It("rolls out through the manager's watches alone", func() {
		const f = "ro-manager"
		sws := []string{f + "-a", f + "-b", f + "-c"}
		// The canary comes last in name order, so the change reaches its
		// objects last: the stage order must hold all the same.
		canary := sws[2]
		newFabric(f, api.FabricRollout{BatchSize: 2, SettleSeconds: ptrTo(int32(2)), Stages: []api.FabricRolloutStage{
			{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}},
		}})
		for _, sw := range sws {
			var l map[string]string
			if sw == canary {
				l = map[string]string{"canary": "true"}
			}
			newSwitch(sw, f, l)
		}
		change("Base", sws...)

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                 k8sClient.Scheme(),
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             ctrlconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&SwitchConfigReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), StagedRollout: true}).SetupWithManager(mgr)).To(Succeed())
		Expect((&FabricRolloutReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)).To(Succeed())
		mgrCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		DeferCleanup(func() { stop(); <-done })

		Eventually(func(g Gomega) {
			for _, sw := range sws {
				sc := &api.SwitchConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
			}
		}).WithTimeout(20 * time.Second).Should(Succeed())
		apply(sws...)
		change("New", sws...)

		// Play the switches: apply whatever the compiler wrote for a
		// released switch, and record the batches.
		order := map[int64][]string{}
		Eventually(func(g Gomega) {
			st := fabricRollout(f)
			g.Expect(st).NotTo(BeNil())
			if _, seen := order[st.BatchNumber]; !seen && len(st.Batch) > 0 {
				order[st.BatchNumber] = releaseNames(st.Batch)
			}
			for _, rel := range st.Batch {
				sc := switchConfig(rel.Switch)
				if switchConfigRevision(&sc.Spec) == rel.Revision && sc.Status.AppliedGeneration != sc.Generation {
					apply(rel.Switch)
				}
			}
			for _, sw := range sws {
				g.Expect(vrfs(sw)).To(ContainElement("VrfNew"))
				g.Expect(getSwitch(sw).Status.PendingSwitchConfig).To(BeNil())
			}
			g.Expect(fabricRollout(f).Phase).To(Equal(api.FabricRolloutComplete))
		}).WithTimeout(30 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
		var released []string
		first := int64(-1)
		for n, b := range order {
			Expect(len(b)).To(BeNumerically("<=", 2))
			released = append(released, b...)
			if first < 0 || n < first {
				first = n
			}
		}
		Expect(released).To(ConsistOf(sws))
		Expect(order[first]).To(Equal([]string{canary}), "the canary stage goes first, although the change reached it last")
	})

	It("accepts the sample Fabric", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "sonic_v1alpha1_fabric.yaml"))
		Expect(err).NotTo(HaveOccurred())
		f := &api.Fabric{}
		Expect(yaml.UnmarshalStrict(data, f)).To(Succeed())
		f.Name = "ro-sample"
		Expect(k8sClient.Create(ctx, f)).To(Succeed())
		Expect(f.Spec.Rollout.BatchSize).To(Equal(int32(2)))
	})

	It("rejects duplicate stage names", func() {
		err := k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "ro-dup-stages"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{
			Stages: []api.FabricRolloutStage{{Name: "x"}, {Name: "x"}},
		}}})
		Expect(err).To(MatchError(ContainSubstring("stage names must be unique")))
	})
})

func containsAny(lists [][]string, s string) bool {
	for _, l := range lists {
		if slices.Contains(l, s) {
			return true
		}
	}
	return false
}

// staleSwitchConfigClient serves an older SwitchConfig, as a lagging cache
// would, and passes everything else through.
type staleSwitchConfigClient struct {
	client.Client
	stale *api.SwitchConfig
}

func (c staleSwitchConfigClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if sc, ok := obj.(*api.SwitchConfig); ok && key == client.ObjectKeyFromObject(c.stale) {
		c.stale.DeepCopyInto(sc)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// afterFabricRead runs then once, right after the first read of the Fabric.
type afterFabricRead struct {
	client.Reader
	fabric string
	then   func()
	done   bool
}

func (r *afterFabricRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if _, ok := obj.(*api.Fabric); ok && key.Name == r.fabric && !r.done {
		r.done = true
		r.then()
	}
	return err
}
