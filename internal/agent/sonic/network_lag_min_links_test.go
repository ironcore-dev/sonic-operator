// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/vishvananda/netlink"
)

// With container access, a LAG whose teamd runs another min_ports than the
// generation asks for is not in effect, although STATE_DB looks right.
func TestPortChannelRuntimeChecksMinLinksWithContainerAccess(t *testing.T) {
	read := func(context.Context, string) (map[string]string, error) { return map[string]string{"mtu": "9100"}, nil }
	state := func(context.Context, string) (map[string]string, error) {
		return map[string]string{"setup.kernel_team_mode_name": "loadbalance", "runner.active": "true", "runner.fast_rate": "false", "team_device.ifinfo.ifindex": "10"}, nil
	}
	link := func(name string) (netlink.Link, error) {
		if name == "PortChannel10" {
			return &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Index: 10, MTU: 9100, Flags: net.FlagUp}, LinkType: "team"}, nil
		}
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{MasterIndex: 10}}, nil
	}
	want := map[string]string{"mtu": "9100", "admin_status": "up", "min_links": "3"}
	for _, tc := range []struct {
		name   string
		access bool
		dump   string
		ok     bool
	}{
		{"teamd runs the asked min_links", true, `{"device":"PortChannel10","runner":{"name":"lacp","min_ports":3}}`, true},
		{"teamd runs another min_links", true, `{"device":"PortChannel10","runner":{"name":"lacp","min_ports":1}}`, false},
		{"no min_ports in the dump", true, `{"device":"PortChannel10","runner":{"name":"lacp"}}`, false},
		{"without container access teamd is not asked", false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
				if !tc.access || !slices.Equal(cmd.Args, []string{"docker", "exec", "teamd", "teamdctl", "PortChannel10", "config", "dump"}) {
					t.Errorf("unexpected command %v", cmd.Args)
					return nil, fmt.Errorf("unexpected")
				}
				return []byte(tc.dump), nil
			}))
			if tc.access {
				ctx = withContainerAccess(ctx, &dockerClient{})
			}
			ok, _, err := lagL3PortChannelRuntime(ctx, "PortChannel10", []string{"Ethernet0"}, want, read, state, link)
			if tc.name == "no min_ports in the dump" {
				if ok || err == nil {
					t.Fatalf("accepted a dump without min_ports: %v %v", ok, err)
				}
				return
			}
			if err != nil || ok != tc.ok {
				t.Fatalf("runtime: %v %v", ok, err)
			}
		})
	}
}

// Only an existing LAG needs container access to be adopted; one the
// generation creates gets its min_links from teammgrd.
func TestPortChannelPlanMarksExistingLAG(t *testing.T) {
	for _, existing := range []bool{false, true} {
		db := lagL3Fixture()
		delete(db, "PORTCHANNEL|PortChannel10")
		if existing {
			db["PORTCHANNEL|PortChannel10"] = map[string]string{"admin_status": "up", "mtu": "9100", "min_links": "1", "fast_rate": "false"}
		}
		p, err := planNetworkPortChannel(db, &agent.NetworkRequest{Kind: "PortChannel", OwnerID: "o", Spec: json.RawMessage(`{"name":"PortChannel10","members":["Ethernet0"],"minLinks":1,"mtu":9100}`)})
		if err != nil {
			t.Fatal(err)
		}
		if p.AdoptNeedsContainer != existing {
			t.Fatalf("existing=%v: AdoptNeedsContainer=%v", existing, p.AdoptNeedsContainer)
		}
	}
}
