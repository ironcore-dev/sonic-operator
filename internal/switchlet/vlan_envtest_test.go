// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// recordingApplier applies every generation and keeps the deliveries.
type recordingApplier struct {
	mu   sync.Mutex
	sent []*agent.SwitchConfigDelivery
}

func (a *recordingApplier) ApplySwitchConfig(_ context.Context, d *agent.SwitchConfigDelivery) (ApplyResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, d)
	return ApplyResult{Ownership: agent.OwnershipKnown}, nil
}
func (a *recordingApplier) EngineStatus(context.Context) (txn.Status, error) {
	return txn.Status{}, nil
}
func (a *recordingApplier) Claims(context.Context) ([]string, error)       { return nil, nil }
func (a *recordingApplier) OwnershipUnknown(context.Context) (bool, error) { return false, nil }

func (a *recordingApplier) deliveries() []*agent.SwitchConfigDelivery {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*agent.SwitchConfigDelivery(nil), a.sent...)
}

// A SwitchConfig generation with VLANs, port and port channel membership is
// accepted by kube-apiserver, translated and applied by the switchlet, and
// reported Configured with its generation.
func TestSwitchletAppliesAGenerationWithVLANs(t *testing.T) {
	e := newCommandEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	sc := vlanSwitchConfig()
	sc.ObjectMeta = metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}
	if err := e.admin.Create(ctx, sc); err != nil {
		t.Fatal(err)
	}
	a := &recordingApplier{}
	s, err := New(Config{Endpoint: e.ep, Credentials: e.creds, Name: "leaf", Username: e.user, Applier: a,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, RequestTimeout: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()

	var got *api.SwitchConfig
	waitFor(t, "generation applied", func() bool {
		got = getSwitchConfig(t, e.admin)
		c := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured)
		return got.Status.AppliedGeneration == got.Generation && c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == got.Generation
	})
	sent := a.deliveries()
	if len(sent) == 0 {
		t.Fatal("nothing was applied")
	}
	d := sent[len(sent)-1]
	if d.SwitchConfigUID != string(got.UID) || d.Generation != got.Generation || !d.RequireTransaction {
		t.Fatalf("delivery %+v", d)
	}
	vlans := map[string]string{}
	for _, entry := range d.Entries {
		if entry.Network.Kind == "VLAN" {
			vlans[entry.Source] = string(entry.Network.Spec)
		}
	}
	for id, want := range pushVLANSpecs {
		if vlans["VLAN/"+id] != want {
			t.Errorf("VLAN %s: got %s want %s", id, vlans["VLAN/"+id], want)
		}
	}
	if len(vlans) != len(pushVLANSpecs) {
		t.Fatalf("VLAN entries %v", vlans)
	}
}
