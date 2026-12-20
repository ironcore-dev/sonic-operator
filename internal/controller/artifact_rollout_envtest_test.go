// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The MLAG and spine gate of SwitchArtifactRollouts against the API server:
// it must see every SwitchArtifact of a spine or MLAG peer, whatever owns it
// and whether or not the rollout selects the switch.
var _ = Describe("SwitchArtifactRollout MLAG and spine gate", func() {
	const ns = "aro-gate"
	ref := api.ArtifactContentRef{Kind: "ConfigMap", Name: "agent", UID: "agent-uid", Key: "data"}
	template := api.SwitchArtifactTemplateSpec{
		Baseline: "base", ManagementPolicy: "Manage",
		Bootstrap: &api.ArtifactBootstrapSpec{SupervisorSHA256: strings.Repeat("1", 64), SupervisorChunks: []api.ArtifactContentRef{ref}, PolicySHA256: strings.Repeat("2", 64), PolicyRef: ref, UnitSHA256: strings.Repeat("3", 64)},
		Files:     []api.ArtifactFile{{Slot: "AgentBinary", SHA256: strings.Repeat("a", 64), Chunks: []api.ArtifactContentRef{ref}}},
	}

	BeforeEach(func() {
		for _, n := range []string{ns, ns + "-other"} {
			if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}); err != nil && !apierrors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		}
	})

	newSwitch := func(name string, labels map[string]string) {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
		sw.Spec.Management.Host = "203.0.113.20"
		sw.Spec.Management.Port = "57400"
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sw) })
	}
	newMLAG := func(name, a, b string) {
		m := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: a}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: b},
			LocalAddress: "203.0.113.1", PeerAddress: "203.0.113.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, m) })
	}
	newRollout := func(name string, selector map[string]string, change func(*api.SwitchArtifactRollout)) *api.SwitchArtifactRollout {
		ro := &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: api.SwitchArtifactRolloutSpec{
			Selector: metav1.LabelSelector{MatchLabels: selector}, Template: *template.DeepCopy(),
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"aro-no-spines": "none"}}}}
		if change != nil {
			change(ro)
		}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ro) })
		return ro
	}
	stepWith := func(c client.Client, ro *api.SwitchArtifactRollout) (*api.SwitchArtifactRollout, error) {
		r := &ArtifactRolloutReconciler{Client: c, APIReader: k8sClient, Now: func() time.Time { return time.Now() }}
		var err error
		for range 3 {
			var res ctrl.Result
			res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ro)})
			if err != nil || !res.Requeue { //nolint:staticcheck // set on a conflict
				break
			}
		}
		got := &api.SwitchArtifactRollout{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), got)).To(Succeed())
		return got, err
	}
	step := func(ro *api.SwitchArtifactRollout) *api.SwitchArtifactRollout {
		GinkgoHelper()
		r := &ArtifactRolloutReconciler{Client: k8sClient, APIReader: k8sClient, Now: func() time.Time { return time.Now() }}
		for range 3 {
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ro)})
			Expect(err).NotTo(HaveOccurred())
			if !res.Requeue { //nolint:staticcheck // set on a conflict
				break
			}
		}
		got := &api.SwitchArtifactRollout{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), got)).To(Succeed())
		return got
	}
	artifactsOf := func(sw string) []api.SwitchArtifact {
		GinkgoHelper()
		list := &api.SwitchArtifactList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var out []api.SwitchArtifact
		for _, a := range list.Items {
			if a.Spec.SwitchName == sw {
				out = append(out, a)
			}
		}
		return out
	}
	// confirm plays the ArtifactReconciler: the switch confirmed every
	// SwitchArtifact that declares it.
	confirm := func(sw string) {
		GinkgoHelper()
		for _, a := range artifactsOf(sw) {
			a.Status.ObservedGeneration = a.Generation
			a.Status.RecoveryPhase = "Confirmed"
			a.Status.ConfigurationVerified, a.Status.RuntimeVerified, a.Status.PersistenceVerified = true, true, true
			a.Status.ConfirmedGeneration = a.Generation
			Expect(k8sClient.Status().Update(ctx, &a)).To(Succeed())
		}
	}
	batchOf := func(ro *api.SwitchArtifactRollout) []string {
		out := []string{}
		for _, r := range ro.Status.Batch {
			out = append(out, r.Switch)
		}
		return out
	}
	cleanupArtifacts := func() {
		DeferCleanup(func() {
			_ = k8sClient.DeleteAllOf(ctx, &api.SwitchArtifact{}, client.InNamespace(ns))
			_ = k8sClient.DeleteAllOf(ctx, &api.SwitchArtifact{}, client.InNamespace(ns+"-other"))
		})
	}

	It("keeps a released spine that left the selection until it settles", func() {
		cleanupArtifacts()
		sel := map[string]string{"aro-a": "fleet"}
		spine := map[string]string{"aro-a": "fleet", "aro-a-role": "spine"}
		newSwitch("aro-a-spine-1", spine)
		newSwitch("aro-a-spine-2", map[string]string{"aro-a": "fleet", "aro-a-role": "spine"})
		ro := newRollout("aro-a", sel, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.BatchSize = 2
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-a-role": "spine"}}
		})
		got := step(ro)
		Expect(batchOf(got)).To(Equal([]string{"aro-a-spine-1"}))

		// spine-1 is unconfirmed and leaves the selection; the spine selector
		// no longer matches it either.
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "aro-a-spine-1"}, sw)).To(Succeed())
		sw.Labels = map[string]string{}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		for range 2 {
			got = step(ro)
			Expect(batchOf(got)).To(Equal([]string{"aro-a-spine-1"}))
			Expect(got.Status.Message).To(ContainSubstring("aro-a-spine-1 (left the selection"))
			Expect(artifactsOf("aro-a-spine-2")).To(BeEmpty())
		}
		confirm("aro-a-spine-1")
		got = step(ro)
		Expect(batchOf(got)).To(Equal([]string{"aro-a-spine-2"}))
	})

	It("does not release an MLAG peer or spine another rollout is changing", func() {
		cleanupArtifacts()
		newSwitch("aro-b-leaf-1", map[string]string{"aro-b": "one"})
		newSwitch("aro-b-leaf-2", map[string]string{"aro-b": "two"})
		newMLAG("aro-b-pair", "aro-b-leaf-1", "aro-b-leaf-2")
		newSwitch("aro-b-spine-1", map[string]string{"aro-b": "one", "aro-b-role": "spine"})
		newSwitch("aro-b-spine-2", map[string]string{"aro-b": "two", "aro-b-role": "spine"})
		spines := func(ro *api.SwitchArtifactRollout) {
			ro.Spec.BatchSize = 2
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-b-role": "spine"}}
		}
		one := newRollout("aro-b-one", map[string]string{"aro-b": "one"}, spines)
		two := newRollout("aro-b-two", map[string]string{"aro-b": "two"}, spines)

		got := step(one)
		Expect(batchOf(got)).To(Equal([]string{"aro-b-leaf-1", "aro-b-spine-1"}))
		got = step(two)
		Expect(got.Status.Phase).To(Equal(api.ArtifactRolloutPaused))
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-b-leaf-2 (waits for aro-b-leaf-1"))
		Expect(got.Status.Message).To(ContainSubstring("aro-b-spine-2 (waits for aro-b-spine-1"))
		Expect(artifactsOf("aro-b-leaf-2")).To(BeEmpty())
		Expect(artifactsOf("aro-b-spine-2")).To(BeEmpty())

		confirm("aro-b-leaf-1")
		confirm("aro-b-spine-1")
		got = step(two)
		Expect(batchOf(got)).To(Equal([]string{"aro-b-leaf-2", "aro-b-spine-2"}))
		// And the other way round.
		got = step(one)
		Expect(got.Status.Phase).To(Equal(api.ArtifactRolloutComplete))
	})

	It("waits for an MLAG peer outside the selection whose own SwitchArtifact is changing", func() {
		cleanupArtifacts()
		newSwitch("aro-c-leaf-1", map[string]string{"aro-c": "fleet"})
		newSwitch("aro-c-leaf-2", nil)
		newMLAG("aro-c-pair", "aro-c-leaf-1", "aro-c-leaf-2")
		foreign := &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: "hand-made", Namespace: ns + "-other"},
			Spec: api.SwitchArtifactSpec{SwitchName: "aro-c-leaf-2", Baseline: "base", Files: template.Files}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		ro := newRollout("aro-c", map[string]string{"aro-c": "fleet"}, nil)

		got := step(ro)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("waits for aro-c-leaf-2 (SwitchArtifact " + ns + "-other/hand-made)"))
		Expect(artifactsOf("aro-c-leaf-1")).To(BeEmpty())

		confirm("aro-c-leaf-2")
		got = step(ro)
		Expect(batchOf(got)).To(Equal([]string{"aro-c-leaf-1"}))
	})

	It("does not write a recorded release whose spine another rollout started changing in the gap", func() {
		cleanupArtifacts()
		role := map[string]string{"aro-f1-role": "spine"}
		newSwitch("aro-f1-spine-1", map[string]string{"aro-f1": "one", "aro-f1-role": "spine"})
		newSwitch("aro-f1-spine-2", map[string]string{"aro-f1": "two", "aro-f1-role": "spine"})
		spines := func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: role}
		}
		one := newRollout("aro-f1-one", map[string]string{"aro-f1": "one"}, spines)
		two := newRollout("aro-f1-two", map[string]string{"aro-f1": "two"}, spines)

		// One records its release, and its write fails (a conflict, or the
		// manager stops).
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		failing := interceptor.NewClient(watching, interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return apierrors.NewConflict(api.GroupVersion.WithResource("switchartifacts").GroupResource(), "aro-f1-one-aro-f1-spine-1", nil)
			},
		})
		got, err := stepWith(failing, one)
		Expect(err).To(HaveOccurred())
		Expect(batchOf(got)).To(Equal([]string{"aro-f1-spine-1"}))
		Expect(artifactsOf("aro-f1-spine-1")).To(BeEmpty())

		// Two sees spine-1 settled and releases spine-2.
		got = step(two)
		Expect(batchOf(got)).To(Equal([]string{"aro-f1-spine-2"}))
		Expect(artifactsOf("aro-f1-spine-2")).To(HaveLen(1))

		// One must not write spine-1 now.
		got = step(one)
		Expect(artifactsOf("aro-f1-spine-1")).To(BeEmpty())
		Expect(got.Status.Batch).To(BeEmpty())
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-f1-spine-1 (waits for aro-f1-spine-2"))

		confirm("aro-f1-spine-2")
		got = step(one)
		Expect(batchOf(got)).To(Equal([]string{"aro-f1-spine-1"}))
		Expect(artifactsOf("aro-f1-spine-1")).To(HaveLen(1))
	})

	It("takes a switch as a spine when any rollout's spineSelector matches it", func() {
		cleanupArtifacts()
		newSwitch("aro-f2-spine-1", map[string]string{"aro-f2": "one", "aro-f2-spine": "a"})
		newSwitch("aro-f2-spine-2", map[string]string{"aro-f2": "two", "aro-f2-spine": "b"})
		// Each rollout's own spineSelector matches only its own spine.
		one := newRollout("aro-f2-one", map[string]string{"aro-f2": "one"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-f2-spine": "a"}}
		})
		two := newRollout("aro-f2-two", map[string]string{"aro-f2": "two"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-f2-spine": "b"}}
		})
		got := step(one)
		Expect(batchOf(got)).To(Equal([]string{"aro-f2-spine-1"}))
		got = step(two)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-f2-spine-2 (waits for aro-f2-spine-1"))
		Expect(artifactsOf("aro-f2-spine-2")).To(BeEmpty())
		confirm("aro-f2-spine-1")
		Expect(batchOf(step(two))).To(Equal([]string{"aro-f2-spine-2"}))
	})

	// #211 items 1 and 6: the spine group of a released switch is recorded on
	// its SwitchArtifact, so it outlives the rollout that released it.
	It("keeps the spine group of a deleted rollout while its spine is changing", func() {
		cleanupArtifacts()
		newSwitch("aro-g-spine-1", map[string]string{"aro-g": "one", "aro-g-spine": "a"})
		newSwitch("aro-g-spine-2", map[string]string{"aro-g": "two", "aro-g-spine": "b"})
		one := newRollout("aro-g-one", map[string]string{"aro-g": "one"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-g-spine": "a"}}
		})
		two := newRollout("aro-g-two", map[string]string{"aro-g": "two"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-g-spine": "b"}}
		})
		Expect(batchOf(step(two))).To(Equal([]string{"aro-g-spine-2"}))
		Expect(artifactsOf("aro-g-spine-2")).To(HaveLen(1))
		Expect(artifactsOf("aro-g-spine-2")[0].Annotations).To(HaveKeyWithValue(api.SwitchArtifactSpineAnnotation, "true"))

		// Two goes away while spine-2 is unconfirmed; one's own spineSelector
		// never matched spine-2.
		Expect(k8sClient.Delete(ctx, two)).To(Succeed())
		got := step(one)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-g-spine-1 (waits for aro-g-spine-2"))
		Expect(artifactsOf("aro-g-spine-1")).To(BeEmpty())

		confirm("aro-g-spine-2")
		Expect(batchOf(step(one))).To(Equal([]string{"aro-g-spine-1"}))
	})

	It("keeps the spine group of an edited rollout while its spine is changing", func() {
		cleanupArtifacts()
		newSwitch("aro-h-spine-1", map[string]string{"aro-h": "one", "aro-h-spine": "a"})
		newSwitch("aro-h-spine-2", map[string]string{"aro-h": "two", "aro-h-spine": "b"})
		one := newRollout("aro-h-one", map[string]string{"aro-h": "one"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-h-spine": "a"}}
		})
		two := newRollout("aro-h-two", map[string]string{"aro-h": "two"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-h-spine": "b"}}
		})
		Expect(batchOf(step(two))).To(Equal([]string{"aro-h-spine-2"}))

		// Two's selectors no longer match spine-2.
		edited := &api.SwitchArtifactRollout{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(two), edited)).To(Succeed())
		edited.Spec.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"aro-h": "nothing"}}
		edited.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"aro-h-spine": "nothing"}}
		Expect(k8sClient.Update(ctx, edited)).To(Succeed())
		step(two)

		got := step(one)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-h-spine-1 (waits for aro-h-spine-2"))
		Expect(artifactsOf("aro-h-spine-1")).To(BeEmpty())

		confirm("aro-h-spine-2")
		Expect(batchOf(step(one))).To(Equal([]string{"aro-h-spine-1"}))
	})

	It("keeps the MLAG pair of a released switch after its SwitchMLAG is deleted", func() {
		cleanupArtifacts()
		newSwitch("aro-i-leaf-1", map[string]string{"aro-i": "one"})
		newSwitch("aro-i-leaf-2", map[string]string{"aro-i": "two"})
		pair := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: "aro-i-pair"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "aro-i-leaf-1"}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: "aro-i-leaf-2"},
			LocalAddress: "203.0.113.1", PeerAddress: "203.0.113.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}}
		Expect(k8sClient.Create(ctx, pair)).To(Succeed())
		one := newRollout("aro-i-one", map[string]string{"aro-i": "one"}, nil)
		two := newRollout("aro-i-two", map[string]string{"aro-i": "two"}, nil)
		Expect(batchOf(step(one))).To(Equal([]string{"aro-i-leaf-1"}))
		Expect(artifactsOf("aro-i-leaf-1")[0].Annotations).To(HaveKeyWithValue(api.SwitchArtifactMLAGGroupAnnotation, "aro-i-leaf-1,aro-i-leaf-2"))

		Expect(k8sClient.Delete(ctx, pair)).To(Succeed())
		got := step(two)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-i-leaf-2 (waits for aro-i-leaf-1"))
		Expect(artifactsOf("aro-i-leaf-2")).To(BeEmpty())
		confirm("aro-i-leaf-1")
		Expect(batchOf(step(two))).To(Equal([]string{"aro-i-leaf-2"}))
	})

	// #211 item 6: a deleted SwitchArtifact may leave its candidate in flight.
	It("waits for a released spine whose SwitchArtifact was deleted until the progress deadline", func() {
		cleanupArtifacts()
		role := map[string]string{"aro-j-role": "spine"}
		newSwitch("aro-j-spine-1", map[string]string{"aro-j": "one", "aro-j-role": "spine"})
		newSwitch("aro-j-spine-2", map[string]string{"aro-j": "two", "aro-j-role": "spine"})
		spines := func(ro *api.SwitchArtifactRollout) { ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: role} }
		one := newRollout("aro-j-one", map[string]string{"aro-j": "one"}, spines)
		two := newRollout("aro-j-two", map[string]string{"aro-j": "two"}, spines)
		Expect(batchOf(step(one))).To(Equal([]string{"aro-j-spine-1"}))
		got := step(one)
		Expect(got.Status.Batch).To(HaveLen(1))
		Expect(got.Status.Batch[0].Written).To(BeTrue())

		written := artifactsOf("aro-j-spine-1")
		Expect(written).To(HaveLen(1))
		Expect(k8sClient.Delete(ctx, &written[0])).To(Succeed())

		got = step(one)
		Expect(batchOf(got)).To(Equal([]string{"aro-j-spine-1"}))
		Expect(got.Status.Message).To(ContainSubstring("deleted"))
		Expect(artifactsOf("aro-j-spine-1")).To(BeEmpty(), "a new SwitchArtifact would have a UID the switch refuses")
		got = step(two)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("aro-j-spine-2 (waits for aro-j-spine-1"))
		Expect(artifactsOf("aro-j-spine-2")).To(BeEmpty())

		// Past one's progress deadline the supervisor has rolled the
		// candidate back: both rollouts go on.
		later := &ArtifactRolloutReconciler{Client: k8sClient, APIReader: k8sClient, Now: func() time.Time { return time.Now().Add(time.Hour) }}
		_, err := later.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(one)})
		Expect(err).NotTo(HaveOccurred())
		_, err = later.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(two)})
		Expect(err).NotTo(HaveOccurred())
		Expect(artifactsOf("aro-j-spine-2")).To(HaveLen(1))
		got = &api.SwitchArtifactRollout{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(one), got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonDeadlineExceeded))
		Expect(got.Status.Message).To(ContainSubstring("aro-j-spine-1"))
	})

	// #211 item 2: a write the client saw fail but the server committed after
	// the next read is not tracked by any list of the status.
	It("does not report Complete for a member that declares the revision but is unconfirmed", func() {
		cleanupArtifacts()
		newSwitch("aro-k-leaf-1", map[string]string{"aro-k": "fleet"})
		ro := newRollout("aro-k", map[string]string{"aro-k": "fleet"}, nil)

		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		var late client.Object
		failing := interceptor.NewClient(watching, interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				late = obj.DeepCopyObject().(client.Object)
				return apierrors.NewTimeoutError("the server committed it later", 1)
			},
		})
		got, err := stepWith(failing, ro)
		Expect(err).To(HaveOccurred())
		Expect(batchOf(got)).To(Equal([]string{"aro-k-leaf-1"}))

		// The next step drops the unwritten release (the rollout is paused)...
		got.Spec.Paused = true
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		got = step(ro)
		Expect(got.Status.Batch).To(BeEmpty())
		// ...and then the server commits the write.
		Expect(late).NotTo(BeNil())
		Expect(k8sClient.Create(ctx, late)).To(Succeed())
		got.Spec.Paused = false
		Expect(k8sClient.Update(ctx, got)).To(Succeed())

		got = step(ro)
		Expect(got.Status.Phase).NotTo(Equal(api.ArtifactRolloutComplete))
		Expect(got.Status.Phase).To(Equal(api.ArtifactRolloutDegraded))
		Expect(got.Status.Message).To(ContainSubstring("aro-k-leaf-1"))
		Expect(got.Status.Stalled).To(HaveLen(1))

		confirm("aro-k-leaf-1")
		Expect(step(ro).Status.Phase).To(Equal(api.ArtifactRolloutComplete))
	})

	// #211 item 3.
	It("names an orphan SwitchArtifact, and stops waiting for one that was last confirmed", func() {
		cleanupArtifacts()
		newSwitch("aro-l-leaf-1", map[string]string{"aro-l": "fleet"})
		orphan := &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: "ghost", Namespace: ns + "-other"},
			Spec: api.SwitchArtifactSpec{SwitchName: "aro-l-ghost", Baseline: "base", Files: template.Files}}
		Expect(k8sClient.Create(ctx, orphan)).To(Succeed())
		ro := newRollout("aro-l", map[string]string{"aro-l": "fleet"}, nil)

		got := step(ro)
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonBlocked))
		Expect(got.Status.Message).To(ContainSubstring("Switch aro-l-ghost does not exist; delete the SwitchArtifact " + ns + "-other/ghost once the device is gone"))
		Expect(artifactsOf("aro-l-leaf-1")).To(BeEmpty())

		// The switch confirmed it before its Switch was deleted; the artifact
		// controller now reports it Unknown on every pass.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), orphan)).To(Succeed())
		orphan.Status.ObservedGeneration = orphan.Generation
		orphan.Status.RecoveryPhase = "Unknown"
		orphan.Status.ConfirmedGeneration = orphan.Generation
		Expect(k8sClient.Status().Update(ctx, orphan)).To(Succeed())
		Expect(batchOf(step(ro))).To(Equal([]string{"aro-l-leaf-1"}))
	})

	// #211 item 4.
	It("refuses an empty spineSelector", func() {
		ro := &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: "aro-m", Namespace: ns}, Spec: api.SwitchArtifactRolloutSpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"aro-m": "fleet"}}, Template: *template.DeepCopy(),
			SpineSelector: &metav1.LabelSelector{}}}
		err := k8sClient.Create(ctx, ro)
		if err == nil {
			_ = k8sClient.Delete(ctx, ro)
		}
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("spineSelector must not be empty"))
	})

	// #211 item 5.
	It("reports a spec it cannot apply as Degraded", func() {
		cleanupArtifacts()
		newSwitch("aro-n-leaf-1", map[string]string{"aro-n": "fleet"})
		ro := newRollout("aro-n", map[string]string{"aro-n": "fleet"}, func(ro *api.SwitchArtifactRollout) {
			ro.Spec.SpineSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Near", Values: []string{"spine"}}}}
		})
		got, err := stepWith(k8sClient, ro)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Status.Phase).To(Equal(api.ArtifactRolloutDegraded))
		Expect(got.Status.Reason).To(Equal(api.ArtifactRolloutReasonInvalidSpec))
		Expect(got.Status.Message).To(ContainSubstring("spec.spineSelector"))
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		Expect(artifactsOf("aro-n-leaf-1")).To(BeEmpty())
	})
})
