// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// observingCommander answers Observe: every entry whose owner ID is in
// drifted differs, every other one is in sync.
type observingCommander struct {
	fakeCommander
	drifted func(e agent.SwitchConfigEntry) bool
}

func (o *observingCommander) Observe(_ context.Context, e agent.SwitchConfigEntry) (*agent.NetworkResult, error) {
	if o.drifted != nil && o.drifted(e) {
		return &agent.NetworkResult{Exists: true, Observed: json.RawMessage(`{"drifted":true,"password":"s3cret"}`)}, nil
	}
	return &agent.NetworkResult{Exists: true, ConfigurationVerified: true, Observed: e.Network.Spec}, nil
}

// diffSwitchlet returns a switchlet whose watch holds sc, without an API.
func diffSwitchlet(t *testing.T, sc *api.SwitchConfig, c Commander) *Switchlet {
	t.Helper()
	inf := cache.NewSharedIndexInformer(&cache.ListWatch{}, &api.SwitchConfig{}, 0, cache.Indexers{})
	if err := inf.GetStore().Add(sc); err != nil {
		t.Fatal(err)
	}
	return &Switchlet{cfg: Config{Name: sc.Name, Namespace: sc.Namespace, Applier: nopApplier{}, Commander: c, Logf: t.Logf}, informer: inf}
}

// bigSwitchConfig has n static routes and n BGP peers.
func bigSwitchConfig(n int) *api.SwitchConfig {
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", UID: "uid-1", Generation: 3}, Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
	for i := range n {
		sc.Spec.StaticRoutes = append(sc.Spec.StaticRoutes, api.SwitchConfigStaticRoute{
			Prefix: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)), NextHops: []api.StaticRouteNextHop{{Address: "192.0.2.1"}}})
		sc.Spec.BGPPeers = append(sc.Spec.BGPPeers, api.SwitchConfigBGPPeer{Address: api.NetworkIP(fmt.Sprintf("198.51.%d.%d", i/200, i%200+1)), RemoteASN: 65001})
	}
	return sc
}

// A Diff of a switch with many entries stays a parseable report within the
// default output limit: in-sync entries are counted, not listed, and when
// the differing entries do not fit either, the report is cut at an entry
// boundary and says how many it left out.
func TestDiffReportStaysParseableAtTheOutputLimit(t *testing.T) {
	sc := bigSwitchConfig(400)

	// Few drift: the report lists only those, with desired and observed.
	few := &observingCommander{drifted: func(e agent.SwitchConfigEntry) bool { return strings.Contains(string(e.Network.Spec), "10.0.7.0/24") }}
	out := &switchcommand.LimitedBuffer{Limit: DefaultCommandOutput}
	note, err := diffSwitchlet(t, sc, few).diff(t.Context(), out, DefaultCommandOutput)
	if err != nil {
		t.Fatal(err)
	}
	rep := &switchcommand.DiffReport{}
	if out.Truncated() {
		t.Fatalf("report of %d bytes cut at the output limit", out.Total())
	}
	if err := json.Unmarshal(out.Bytes(), rep); err != nil {
		t.Fatalf("not a diff report: %v", err)
	}
	if note != "" || rep.Truncated || len(rep.Entries) != 1 || rep.Entries[0].State != switchcommand.DiffDrifted || rep.InSyncEntries != 799 || rep.InSync() {
		t.Fatalf("report: note %q, truncated %v, %d entries, %d in sync", note, rep.Truncated, len(rep.Entries), rep.InSyncEntries)
	}
	if strings.Contains(out.String(), "s3cret") {
		t.Fatal("a secret value reached the diff report")
	}

	// Everything drifts: the report is cut at an entry boundary.
	all := &observingCommander{drifted: func(agent.SwitchConfigEntry) bool { return true }}
	out = &switchcommand.LimitedBuffer{Limit: DefaultCommandOutput}
	note, err = diffSwitchlet(t, sc, all).diff(t.Context(), out, DefaultCommandOutput)
	if err != nil {
		t.Fatal(err)
	}
	rep = &switchcommand.DiffReport{}
	if out.Truncated() {
		t.Fatalf("report of %d bytes cut at the output limit", out.Total())
	}
	if err := json.Unmarshal(out.Bytes(), rep); err != nil {
		t.Fatalf("not a diff report: %v", err)
	}
	if !rep.Truncated || rep.OmittedEntries == 0 || len(rep.Entries)+rep.OmittedEntries != 800 || rep.InSync() || !strings.Contains(note, "cut") {
		t.Fatalf("report: note %q, truncated %v, %d entries, %d omitted", note, rep.Truncated, len(rep.Entries), rep.OmittedEntries)
	}
}
