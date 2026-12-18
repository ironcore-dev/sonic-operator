//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strings"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// The kinds that runtimeRequiredKinds holds (a generation rolls back when
// they are not in effect) must be checked with what the agent image has:
// Redis and netlink. None may start a program, with or without container
// access.
func TestAgentImageKindsStartNoProgram(t *testing.T) {
	m, db, _, saves := networkEngineFixture(t)
	m.planNetwork = nil
	clients := map[string]*redis.Client{}
	for name, index := range map[string]int{"APPL_DB": 0, "STATE_DB": 6} {
		options := *db.Options()
		options.DB = index
		client := redis.NewClient(&options)
		t.Cleanup(func() { _ = client.Close() })
		m.clientPool[name] = client
		clients[name] = client
	}
	seed := lagL3Fixture()
	seed["LOOPBACK_INTERFACE|Loopback0"] = map[string]string{"NULL": "NULL"}
	seed["LOOPBACK_INTERFACE|Loopback0|10.1.0.1/32"] = map[string]string{"NULL": "NULL"}
	seed["PORTCHANNEL|PortChannel10"] = map[string]string{"admin_status": "up", "mtu": "9100", "min_links": "1", "fast_rate": "false"}
	seed["PORTCHANNEL_MEMBER|PortChannel10|Ethernet0"] = map[string]string{"NULL": "NULL"}
	runtime := map[string]vlanChangeDB{
		"APPL_DB": {
			"INTF_TABLE:Loopback0": {"admin_status": "up"}, "INTF_TABLE:Loopback0:10.1.0.1/32": {"family": "IPv4", "scope": "global"},
			"LAG_TABLE:PortChannel10": {"admin_status": "up", "mtu": "9100", "oper_status": "down"},
			"VRF_TABLE:VrfBlue":       {"NULL": "NULL"},
		},
		// As teamsyncd and tlm_teamd write it.
		"STATE_DB": {"LAG_TABLE|PortChannel10": {"state": "ok", "setup.kernel_team_mode_name": "loadbalance", "setup.pid": "77", "runner.active": "true",
			"runner.fallback": "false", "runner.fast_rate": "false", "team_device.ifinfo.dev_addr": "52:54:00:00:00:01", "team_device.ifinfo.ifindex": "10"}},
	}
	for key, fields := range seed {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	for name, rows := range runtime {
		for key, fields := range rows {
			if err := clients[name].HSet(t.Context(), key, fields).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	kernel := &fakeKernel{
		links: map[string]netlink.Link{
			"Loopback0":     &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "Loopback0", Index: 5}},
			"PortChannel10": &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: "PortChannel10", Index: 10, MTU: 9100, Flags: net.FlagUp}, LinkType: "team"},
			"Ethernet0":     &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "Ethernet0", Index: 2, MasterIndex: 10}},
			"VrfBlue":       &netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "VrfBlue", Index: 20}, Table: 1001},
		},
		addrs: map[string][]netlink.Addr{"Loopback0": {kernelAddr(t, "10.1.0.1/32", 0)}},
	}
	m.linkByName = kernel.LinkByName
	m.readSavedPortConfig = func() ([]byte, error) { return []byte(`{}`), nil }
	for _, r := range []*agent.NetworkRequest{
		{Kind: "L3Interface", OwnerID: "image-loopback", Spec: json.RawMessage(`{"name":"Loopback0","addresses":["10.1.0.1/32"]}`)},
		{Kind: "PortChannel", OwnerID: "image-lag", Spec: json.RawMessage(`{"name":"PortChannel10","members":["Ethernet0"],"minLinks":1,"mtu":9100}`)},
		{Kind: "VRF", OwnerID: "image-vrf", Spec: json.RawMessage(`{"name":"VrfBlue"}`)},
	} {
		t.Run(r.Kind, func(t *testing.T) {
			for _, access := range []*dockerClient{nil, newDockerClient("@sonic-agent-image-test-unused")} {
				m.containers = access
				ctx := withKernel(noCommands(t), kernel)
				if access != nil && r.Kind == "PortChannel" {
					// With container access, teamd's min_links is read through
					// the Docker API (no program); nothing else is.
					ctx = context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
						if !slices.Equal(cmd.Args, []string{"docker", "exec", "teamd", "teamdctl", "PortChannel10", "config", "dump"}) {
							t.Errorf("unexpected command %v", cmd.Args)
							return nil, fmt.Errorf("unexpected command %v", cmd.Args)
						}
						return []byte(`{"device":"PortChannel10","runner":{"name":"lacp","min_ports":1}}`), nil
					}))
				}
				got, st := m.GetNetworkResource(ctx, r)
				if st != nil || !got.ConfigurationVerified || !got.RuntimeVerified {
					t.Fatalf("observe: %+v %+v", got, st)
				}
				// The write path (no-op adoption and save) starts no program either.
				if _, st := m.EnsureNetworkResource(ctx, r); st != nil && strings.Contains(st.Message, "program") {
					t.Fatalf("ensure: %+v", st)
				}
			}
		})
	}
	if *saves == 0 {
		t.Fatal("the write path was not exercised")
	}
}

// Without container access, a kind whose preflight needs a SONiC container
// is refused before anything is written, with a reason, at once.
func TestContainerKindRefusedWithoutAccess(t *testing.T) {
	m, db, _, saves := networkEngineFixture(t)
	m.planNetwork = nil
	seed := mlagTestDB()
	for key, fields := range seed {
		if err := db.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	before, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx := withKernel(context.WithValue(t.Context(), programHookKey{}, func([]string) error { return nil }), mlagTestKernel(t))
	got, st := m.EnsureNetworkResource(ctx, mlagTestRequest())
	if st == nil || !strings.Contains(st.Message, "-sonic-container-socket") || !strings.Contains(st.Message, "iccpd") {
		t.Fatalf("not refused with a reason: %+v %+v", got, st)
	}
	after, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil || !equalDB(before, after) || *saves != 0 {
		t.Fatalf("refusal wrote: %v", err)
	}
}

func equalDB(a, b vlanChangeDB) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
