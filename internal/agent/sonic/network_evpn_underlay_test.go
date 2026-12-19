// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// An underlay that is down fails the EVPN preflight as not ready, which a
// transaction does not latch (#145); a configuration that can never pass
// fails it as before.
func TestEVPNUnderlayDownIsNotReady(t *testing.T) {
	t.Parallel()
	route := func(edit func(*netlink.Route)) func(*fakeKernel) {
		return func(k *fakeKernel) {
			r := k.routes["192.0.2.2 from 192.0.2.1"]
			edit(&r)
			k.routes["192.0.2.2 from 192.0.2.1"] = r
		}
	}
	for _, tc := range []struct {
		name     string
		edit     func(*fakeKernel)
		notReady bool
	}{
		{"source down", func(k *fakeKernel) { k.links["Loopback0"].Attrs().Flags = 0 }, true},
		{"no route", func(k *fakeKernel) { clear(k.routes) }, true},
		{"management route", route(func(r *netlink.Route) { r.LinkIndex = 1 }), true},
		{"link down", route(func(r *netlink.Route) { r.Flags = unix.RTNH_F_LINKDOWN }), true},
		{"no carrier", func(k *fakeKernel) { k.links["Ethernet0"].Attrs().RawFlags = unix.IFF_UP }, true},
		{"oper down", func(k *fakeKernel) { k.links["Ethernet0"].Attrs().OperState = netlink.OperDown }, true},
		{"source in a VRF", func(k *fakeKernel) { k.links["Loopback0"].Attrs().MasterIndex = 9 }, false},
		{"source not global", func(k *fakeKernel) { k.addrs["Loopback0"][0].Scope = unix.RT_SCOPE_HOST }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withKernel(evpnTestCommands(t, evpnTestFRR, nil), evpnTestKernel(t, tc.edit))
			err := evpnUnderlay(ctx, evpnTestDB(), "192.0.2.1", "")
			if err == nil {
				t.Fatal("unsafe underlay evidence accepted")
			}
			if errors.Is(err, errNetworkNotReady) != tc.notReady {
				t.Fatalf("not ready = %v, want %v: %v", errors.Is(err, errNetworkNotReady), tc.notReady, err)
			}
		})
	}
}

// Every EVPN plan whose preflight checks the underlay reports the check in
// its observation, so that the manager can hold back the entry (#145).
func TestEVPNPlansReportTheUnderlay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, spec string }{
		{"VXLANTunnel", evpnTestTunnel},
		{"VLANVNI", evpnTestMap},
		{"EVPNPeer", evpnTestPeer},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			p, err := planNetworkResource(evpnTestDB(), evpnTestRequest(tc.kind, tc.spec))
			if err != nil {
				t.Fatal(err)
			}
			if p.Underlay == nil {
				t.Fatal("the underlay check is not reported")
			}
			up := withKernel(evpnTestCommands(t, evpnTestFRR, nil), evpnTestKernel(t))
			if err := p.Underlay(up); err != nil {
				t.Fatalf("underlay up: %v", err)
			}
			down := withKernel(evpnTestCommands(t, evpnTestFRR, nil), evpnTestKernel(t, func(k *fakeKernel) { clear(k.routes) }))
			if err := p.Underlay(down); !errors.Is(err, errNetworkNotReady) {
				t.Fatalf("underlay down: %v", err)
			}
		})
	}
}

func TestWithUnderlay(t *testing.T) {
	t.Parallel()
	var got map[string]any
	if err := json.Unmarshal(withUnderlay(json.RawMessage(`{"applied":true}`), errors.New("no route")), &got); err != nil {
		t.Fatal(err)
	}
	if got["applied"] != true || got["underlayReady"] != false || got["underlayReason"] != "no route" {
		t.Fatalf("%v", got)
	}
	if err := json.Unmarshal(withUnderlay(nil, nil), &got); err != nil || got["underlayReady"] != true {
		t.Fatalf("%v %v", got, err)
	}
	if string(withUnderlay(json.RawMessage(`[1]`), nil)) != `[1]` {
		t.Fatal("a non-object observation was changed")
	}
}
