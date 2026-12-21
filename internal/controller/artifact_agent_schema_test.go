//go:build integration

// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The typed transaction engine options of the generated agent unit are
// checked at admission, for a SwitchArtifact and a rollout template alike.
func TestArtifactAgentTransactionOptionsSchema(t *testing.T) {
	env := &envtest.Environment{BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(), ErrorIfCRDPathMissing: true, CRDDirectoryPaths: []string{
		filepath.Join("..", "..", "config", "crd", "bases", "sonic.k8c.io_switchartifacts.yaml"),
		filepath.Join("..", "..", "config", "crd", "bases", "sonic.k8c.io_switchartifactrollouts.yaml"),
	}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	const ns = "artifact-agent-schema"
	if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	ref := api.ArtifactContentRef{Kind: "ConfigMap", Name: "content", UID: "uid", Key: "data"}
	hostSpec := &api.ArtifactHostRecoverySpec{BinarySHA256: strings.Repeat("a", 64), BinaryChunks: []api.ArtifactContentRef{ref}, ProfileSHA256: strings.Repeat("b", 64), ProfileRef: ref, ServiceSHA256: strings.Repeat("c", 64), TimerSHA256: strings.Repeat("d", 64), ConfigSHA256: strings.Repeat("e", 64), JournalLayout: "FleetHostV2"}
	agent := func() *api.ArtifactAgentOptions {
		return &api.ArtifactAgentOptions{BindAddress: "0.0.0.0", Port: 50051, Network: true, TrafficPolicy: true, Artifacts: true, HostGuard: true,
			SwitchConfigTransactions: true, SwitchConfigOwnership: true, SONiCContainerAccess: true,
			WriteCeiling: []api.ArtifactWriteCeilingGroup{"base", "network", "traffic-policy", "artifacts"}}
	}
	artifactSpec := func() api.SwitchArtifactSpec {
		return api.SwitchArtifactSpec{SwitchName: "switch", Baseline: "baseline", ManagementPolicy: "Manage",
			Files:     []api.ArtifactFile{{Slot: "AgentBinary", SHA256: strings.Repeat("f", 64), Chunks: []api.ArtifactContentRef{ref}}},
			Bootstrap: &api.ArtifactBootstrapSpec{SupervisorSHA256: strings.Repeat("1", 64), SupervisorChunks: []api.ArtifactContentRef{ref}, PolicySHA256: strings.Repeat("2", 64), PolicyRef: ref, UnitSHA256: strings.Repeat("3", 64), HostRecovery: hostSpec.DeepCopy()},
			Agent:     agent()}
	}
	n := 0
	create := func(spec api.SwitchArtifactSpec) error {
		n++
		obj := &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("artifact-%d", n), Namespace: ns}, Spec: spec}
		return c.Create(t.Context(), obj)
	}
	if err := create(artifactSpec()); err != nil {
		t.Fatalf("complete transaction options rejected: %v", err)
	}
	legacy := artifactSpec()
	legacy.Agent.SwitchConfigTransactions, legacy.Agent.SwitchConfigOwnership, legacy.Agent.SONiCContainerAccess, legacy.Agent.WriteCeiling = false, false, false, nil
	if err := create(legacy); err != nil {
		t.Fatalf("options without the new fields rejected: %v", err)
	}
	legacy.Bootstrap.HostRecovery.JournalLayout = "FleetHostV1"
	if err := create(legacy); err != nil {
		t.Fatalf("FleetHostV1 without transactions rejected: %v", err)
	}
	invalid := map[string]func(*api.SwitchArtifactSpec){
		"transactions without network": func(s *api.SwitchArtifactSpec) {
			s.Agent.Network, s.Agent.TrafficPolicy, s.Agent.WriteCeiling = false, false, nil
		},
		"transactions read-only":          func(s *api.SwitchArtifactSpec) { s.Agent.ReadOnly, s.Agent.WriteCeiling = true, nil },
		"transactions without host guard": func(s *api.SwitchArtifactSpec) { s.Agent.HostGuard = false; s.Bootstrap.HostRecovery = nil },
		"transactions without watchdog":   func(s *api.SwitchArtifactSpec) { s.Bootstrap.HostRecovery = nil },
		"transactions on FleetHostV1":     func(s *api.SwitchArtifactSpec) { s.Bootstrap.HostRecovery.JournalLayout = "FleetHostV1" },
		"transactions without bootstrap":  func(s *api.SwitchArtifactSpec) { s.Bootstrap = nil; s.ManagementPolicy = "Observe" },
		"ownership without transactions":  func(s *api.SwitchArtifactSpec) { s.Agent.SwitchConfigTransactions = false },
		"transactions without network cap": func(s *api.SwitchArtifactSpec) {
			s.Agent.WriteCeiling = []api.ArtifactWriteCeilingGroup{"base", "artifacts"}
		},
		"transactions without base cap": func(s *api.SwitchArtifactSpec) {
			s.Agent.WriteCeiling = []api.ArtifactWriteCeilingGroup{"network", "artifacts"}
		},
		"ceiling wider than options": func(s *api.SwitchArtifactSpec) {
			s.Agent.WriteCeiling = append(s.Agent.WriteCeiling, "breakout")
		},
		"ceiling with reboot": func(s *api.SwitchArtifactSpec) { s.Agent.WriteCeiling = append(s.Agent.WriteCeiling, "reboot") },
		"ceiling with observe-only": func(s *api.SwitchArtifactSpec) {
			s.Agent.WriteCeiling = []api.ArtifactWriteCeilingGroup{"observe-only"}
		},
		"ceiling with duplicate": func(s *api.SwitchArtifactSpec) { s.Agent.WriteCeiling = append(s.Agent.WriteCeiling, "base") },
		"ceiling group without requirement": func(s *api.SwitchArtifactSpec) {
			s.Agent.SwitchConfigTransactions, s.Agent.SwitchConfigOwnership = false, false
			s.Agent.WriteCeiling = []api.ArtifactWriteCeilingGroup{"base", "traffic-policy", "artifacts"}
		},
	}
	for name, change := range invalid {
		t.Run(name, func(t *testing.T) {
			spec := artifactSpec()
			change(&spec)
			if err := create(spec); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid agent options accepted: %v", err)
			}
		})
	}
	// The same rules hold in a rollout template.
	template := func() api.SwitchArtifactTemplateSpec {
		s := artifactSpec()
		return api.SwitchArtifactTemplateSpec{Baseline: s.Baseline, ManagementPolicy: s.ManagementPolicy, Files: s.Files, Bootstrap: s.Bootstrap, Agent: s.Agent}
	}
	rollout := func(name string, tmpl api.SwitchArtifactTemplateSpec) *api.SwitchArtifactRollout {
		return &api.SwitchArtifactRollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: api.SwitchArtifactRolloutSpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet": "yes"}}, Template: tmpl,
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}}}
	}
	if err := c.Create(t.Context(), rollout("valid", template())); err != nil {
		t.Fatalf("rollout with transaction options rejected: %v", err)
	}
	noWatchdog := template()
	noWatchdog.Bootstrap.HostRecovery = nil
	if err := c.Create(t.Context(), rollout("no-watchdog", noWatchdog)); !apierrors.IsInvalid(err) {
		t.Fatalf("rollout with transactions but no watchdog baseline accepted: %v", err)
	}
	v1 := template()
	v1.Bootstrap.HostRecovery.JournalLayout = "FleetHostV1"
	if err := c.Create(t.Context(), rollout("fleet-host-v1", v1)); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "FleetHostV2") {
		t.Fatalf("rollout with transactions on FleetHostV1 accepted: %v", err)
	}
	wide := template()
	wide.Agent.WriteCeiling = append(wide.Agent.WriteCeiling, "host")
	if err := c.Create(t.Context(), rollout("wide-ceiling", wide)); !apierrors.IsInvalid(err) {
		t.Fatalf("rollout with a ceiling wider than its options accepted: %v", err)
	}
}
