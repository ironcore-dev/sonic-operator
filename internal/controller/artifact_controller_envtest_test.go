// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"io"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gateAgentFake is a switch whose candidates stay staged until confirmed.
type gateAgentFake struct {
	calls *[]string
	// staged holds the identity each switch has staged.
	staged map[string]string
	sw     string
}

func (f *gateAgentFake) Artifact(_ context.Context, q artifact.Request) (*artifact.Result, error) {
	*f.calls = append(*f.calls, q.Operation)
	switch q.Operation {
	case "observe":
		if id := f.staged[f.sw]; id != "" {
			return &artifact.Result{Phase: "Staged", Identity: id}, nil
		}
		return &artifact.Result{Phase: "Unowned"}, nil
	case "bootstrap":
		return &artifact.Result{Phase: "Confirmed", Configuration: true, Runtime: true, Persistence: true}, nil
	}
	f.staged[f.sw] = q.Bundle.Identity()
	return &artifact.Result{Phase: "Staged", Identity: q.Bundle.Identity()}, nil
}

func (f *gateAgentFake) ArtifactFresh(ctx context.Context, q artifact.Request, fresh func(context.Context) error) (*artifact.Result, error) {
	if err := fresh(ctx); err != nil {
		return nil, err
	}
	return f.Artifact(ctx, q)
}

func (f *gateAgentFake) Close() error { return nil }

// The artifact controller against the API server: a hand-written
// SwitchArtifact is staged under the same spine and MLAG gate as a rollout's,
// and an agent TLS Secret declares one switch only.
var _ = Describe("SwitchArtifact staging gates", func() {
	const ns = "artifact-gate"
	data := []byte(`{"ports":[]}`)
	policy := []byte("{}")
	tlsCert, tlsKey := []byte("certificate-fixture"), []byte("private-key-fixture")
	var source *corev1.ConfigMap
	var tls *corev1.Secret
	var staged map[string]string

	BeforeEach(func() {
		staged = map[string]string{}
		if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		yes := true
		source = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "source-", Namespace: ns}, Immutable: &yes, BinaryData: map[string][]byte{"file": data, "policy": policy}}
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		tls = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{GenerateName: "shared-tls-", Namespace: ns}, Immutable: &yes, Data: map[string][]byte{"crt": tlsCert, "key": tlsKey}}
		Expect(k8sClient.Create(ctx, tls)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, source)
			_ = k8sClient.Delete(ctx, tls)
			_ = k8sClient.DeleteAllOf(ctx, &api.SwitchArtifact{}, client.InNamespace(ns))
		})
	})

	newSwitch := func(name string, labels map[string]string) {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
		sw.Spec.Management.Host = "203.0.113.30"
		sw.Spec.Management.Port = "57400"
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sw) })
	}
	// spines makes the switches labelled role=<role> spines, as a rollout's
	// spineSelector does.
	spines := func(name, role string) {
		ref := api.ArtifactContentRef{Kind: "ConfigMap", Name: "agent", UID: "agent-uid", Key: "data"}
		ro := &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: api.SwitchArtifactRolloutSpec{
			Selector:      metav1.LabelSelector{MatchLabels: map[string]string{"artifact-gate": "none"}},
			Template:      api.SwitchArtifactTemplateSpec{Baseline: "base", Files: []api.ArtifactFile{{Slot: "AgentBinary", SHA256: strings.Repeat("a", 64), Chunks: []api.ArtifactContentRef{ref}}}},
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"artifact-gate-role": role}}}}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ro) })
	}
	newArtifact := func(name, sw string, withTLS bool) *api.SwitchArtifact {
		ref := api.ArtifactContentRef{Kind: "ConfigMap", Name: source.Name, UID: string(source.UID), Key: "file"}
		policyRef := ref
		policyRef.Key = "policy"
		a := &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: api.SwitchArtifactSpec{
			SwitchName: sw, ManagementPolicy: "Manage", Baseline: "base",
			Files: []api.ArtifactFile{{Slot: "PlatformJSON", SHA256: artifact.Digest(data), Chunks: []api.ArtifactContentRef{ref}}},
			Bootstrap: &api.ArtifactBootstrapSpec{SupervisorSHA256: artifact.Digest(data), SupervisorChunks: []api.ArtifactContentRef{ref},
				PolicySHA256: artifact.Digest(policy), PolicyRef: policyRef, UnitSHA256: artifact.Digest([]byte(artifact.SupervisorUnit))},
		}}
		if withTLS {
			a.Spec.Files = append(a.Spec.Files,
				api.ArtifactFile{Slot: "AgentCertificate", SHA256: artifact.Digest(tlsCert), Chunks: []api.ArtifactContentRef{{Kind: "Secret", Name: tls.Name, UID: string(tls.UID), Key: "crt"}}},
				api.ArtifactFile{Slot: "AgentKey", SHA256: artifact.Digest(tlsKey), Chunks: []api.ArtifactContentRef{{Kind: "Secret", Name: tls.Name, UID: string(tls.UID), Key: "key"}}})
		}
		Expect(k8sClient.Create(ctx, a)).To(Succeed())
		return a
	}
	setPhase := func(a *api.SwitchArtifact, phase string) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), a)).To(Succeed())
		a.Status.ObservedGeneration = a.Generation
		a.Status.RecoveryPhase = phase
		ok := phase == "Confirmed"
		a.Status.ConfigurationVerified, a.Status.RuntimeVerified, a.Status.PersistenceVerified = ok, ok, ok
		if ok {
			a.Status.ConfirmedGeneration = a.Generation
		}
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
	}
	// reconcile runs the artifact controller once and returns the operations
	// it sent to the switch and the Ready condition.
	reconcile := func(a *api.SwitchArtifact) ([]string, *metav1.Condition, error) {
		GinkgoHelper()
		calls := []string{}
		r := &ArtifactReconciler{Client: k8sClient, APIReader: k8sClient, AllowArtifacts: true, NewClient: func(_ context.Context, _ client.Reader, sw *api.Switch) (artifactRPC, io.Closer, error) {
			f := &gateAgentFake{calls: &calls, staged: staged, sw: sw.Name}
			return f, f, nil
		}}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		got := &api.SwitchArtifact{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(a), got)).To(Succeed())
		return calls, meta.FindStatusCondition(got.Status.Conditions, "Ready"), err
	}
	// bind runs the first pass, which only records the target.
	bind := func(a *api.SwitchArtifact) {
		GinkgoHelper()
		calls, _, err := reconcile(a)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(BeEmpty())
	}

	// #211 item 7.
	It("does not stage a hand-written SwitchArtifact of a spine while another spine is changing", func() {
		spines("artifact-gate-a", "spine-a")
		newSwitch("ag-a-spine-1", map[string]string{"artifact-gate-role": "spine-a"})
		newSwitch("ag-a-spine-2", map[string]string{"artifact-gate-role": "spine-a"})
		first := newArtifact("ag-a-first", "ag-a-spine-1", false)
		setPhase(first, "AwaitingConfirmation")

		second := newArtifact("ag-a-second", "ag-a-spine-2", false)
		bind(second)
		calls, ready, err := reconcile(second)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).NotTo(ContainElement("stage"))
		Expect(ready).NotTo(BeNil())
		Expect(ready.Reason).To(Equal(artifactReasonWaitingForGroup))
		Expect(ready.Message).To(ContainSubstring("waits for ag-a-spine-1 (SwitchArtifact " + ns + "/ag-a-first)"))
		got := &api.SwitchArtifact{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), got)).To(Succeed())
		Expect(artifactConfirmed(got)).To(BeFalse(), "a held SwitchArtifact must not look settled to the other gates")

		setPhase(first, "Confirmed")
		calls, _, err = reconcile(second)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(ContainElement("stage"))
	})

	It("stages one of two hand-written spines created together, and the other after it", func() {
		spines("artifact-gate-b", "spine-b")
		newSwitch("ag-b-spine-1", map[string]string{"artifact-gate-role": "spine-b"})
		newSwitch("ag-b-spine-2", map[string]string{"artifact-gate-role": "spine-b"})
		low := newArtifact("ag-b-1", "ag-b-spine-1", false)
		high := newArtifact("ag-b-2", "ag-b-spine-2", false)
		bind(low)
		bind(high)

		staged := func(a *api.SwitchArtifact) bool {
			GinkgoHelper()
			calls, _, err := reconcile(a)
			Expect(err).NotTo(HaveOccurred())
			return slices.Contains(calls, "stage")
		}
		// The higher name waits for the lower one, whatever it records.
		Expect(staged(high)).To(BeFalse())
		// The lower one goes once the other records that it waits.
		Expect(staged(low)).To(BeTrue())
		Expect(staged(high)).To(BeFalse())
		Expect(staged(low)).To(BeFalse(), "staged already")
		Expect(staged(high)).To(BeFalse())
		setPhase(low, "Confirmed")
		Expect(staged(high)).To(BeTrue())
	})

	It("does not stage two hand-written spines when the lower one is reconciled first", func() {
		spines("artifact-gate-e", "spine-e")
		newSwitch("ag-e-spine-1", map[string]string{"artifact-gate-role": "spine-e"})
		newSwitch("ag-e-spine-2", map[string]string{"artifact-gate-role": "spine-e"})
		low := newArtifact("ag-e-1", "ag-e-spine-1", false)
		high := newArtifact("ag-e-2", "ag-e-spine-2", false)
		bind(low)
		bind(high)
		staged := func(a *api.SwitchArtifact) bool {
			GinkgoHelper()
			calls, _, err := reconcile(a)
			Expect(err).NotTo(HaveOccurred())
			return slices.Contains(calls, "stage")
		}
		// The other has not recorded that it waits: the lower one waits too.
		Expect(staged(low)).To(BeFalse())
		// The higher one still waits for the lower one.
		Expect(staged(high)).To(BeFalse())
		Expect(staged(low)).To(BeTrue())
		Expect(staged(high)).To(BeFalse())
		setPhase(low, "Confirmed")
		Expect(staged(high)).To(BeTrue())
	})

	It("does not stage a hand-written SwitchArtifact while its MLAG peer is changing", func() {
		newSwitch("ag-c-leaf-1", nil)
		newSwitch("ag-c-leaf-2", nil)
		m := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: "ag-c-pair"}, Spec: api.SwitchMLAGSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "ag-c-leaf-1"}},
			DomainID:            1, PeerSwitchRef: api.NetworkSwitchReference{Name: "ag-c-leaf-2"},
			LocalAddress: "203.0.113.1", PeerAddress: "203.0.113.2", PeerLink: "PortChannel1", Members: []api.MLAGPortChannel{"PortChannel2"},
		}}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, m) })
		peer := newArtifact("ag-c-peer", "ag-c-leaf-1", false)
		setPhase(peer, "Staged")
		a := newArtifact("ag-c-leaf", "ag-c-leaf-2", false)
		bind(a)
		calls, ready, err := reconcile(a)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).NotTo(ContainElement("stage"))
		Expect(ready.Message).To(ContainSubstring("waits for ag-c-leaf-1"))
		setPhase(peer, "Confirmed")
		calls, _, err = reconcile(a)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(ContainElement("stage"))
	})

	// #211 item 8.
	It("does not stage a SwitchArtifact whose agent TLS Secret another switch declares", func() {
		newSwitch("ag-d-leaf-1", nil)
		newSwitch("ag-d-leaf-2", nil)
		one := newArtifact("ag-d-one", "ag-d-leaf-1", true)
		setPhase(one, "Confirmed")
		two := newArtifact("ag-d-two", "ag-d-leaf-2", true)
		bind(two)
		calls, ready, err := reconcile(two)
		Expect(calls).NotTo(ContainElement("stage"))
		Expect(err).To(HaveOccurred())
		Expect(ready.Message).To(ContainSubstring("agent TLS Secret " + ns + "/" + tls.Name))
		Expect(ready.Message).To(ContainSubstring(ns + "/ag-d-one"))

		// Without the other declaration it stages.
		Expect(k8sClient.Delete(ctx, one)).To(Succeed())
		calls, _, err = reconcile(two)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(ContainElement("stage"))
	})
})
