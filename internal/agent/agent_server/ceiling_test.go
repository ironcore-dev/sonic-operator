// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"flag"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// parseWriteFlags parses args into the agent's write flags and restores
// their values when the test ends.
func parseWriteFlags(t *testing.T, args ...string) *flag.FlagSet {
	t.Helper()
	bools := map[string]*bool{
		"read-only": readOnly, "allow-authoritative-vlans": allowAuthoritativeVLANs, "allow-breakout": allowBreakout,
		"allow-network-config": allowNetworkConfig, "allow-frr-migration": allowFRRMigration, "allow-traffic-policy": allowTrafficPolicy,
		"allow-redundancy": allowRedundancy, "allow-host-config": allowHostConfig, "allow-artifacts": allowArtifacts,
	}
	saved := map[string]bool{}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	for name, p := range bools {
		saved[name] = *p
		def := name == "read-only"
		*p = def
		fs.BoolVar(p, name, def, "")
	}
	savedCeiling := *writeCeiling
	*writeCeiling = ""
	fs.StringVar(writeCeiling, "write-ceiling", "", "")
	t.Cleanup(func() {
		for name, p := range bools {
			*p = saved[name]
		}
		*writeCeiling = savedCeiling
	})
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestWriteCeilingFlag(t *testing.T) {
	f := flag.Lookup("write-ceiling")
	if f == nil || f.DefValue != "" {
		t.Fatalf("--write-ceiling must exist and default to unset (the deprecated flags' observe-only default): %+v", f)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"defaults are observe-only", nil, "observe-only"},
		{"deprecated flags keep working", []string{"--read-only=false", "--allow-network-config", "--allow-traffic-policy"}, "base,network,traffic-policy"},
		{"deprecated read-only without groups", []string{"--read-only=false"}, "base"},
		{"deprecated group flags without read-only=false", []string{"--allow-network-config", "--allow-breakout"}, "observe-only"},
		{"ceiling alone", []string{"--write-ceiling=network,redundancy"}, "network,redundancy"},
		{"ceiling cannot widen deprecated flags", []string{"--write-ceiling=base,network,traffic-policy,breakout,host", "--read-only=false", "--allow-network-config"}, "base,network"},
		{"ceiling cannot widen read-only", []string{"--write-ceiling=network", "--read-only=true"}, "observe-only"},
		{"ceiling narrows deprecated flags", []string{"--write-ceiling=observe-only", "--read-only=false", "--allow-network-config"}, "observe-only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := parseWriteFlags(t, tt.args...)
			c, err := resolveWriteCeiling(fs)
			if err != nil || c.String() != tt.want {
				t.Fatalf("ceiling = %q, %v; want %q", c, err, tt.want)
			}
		})
	}
	fs := parseWriteFlags(t, "--write-ceiling=network,typo")
	if _, err := resolveWriteCeiling(fs); err == nil {
		t.Fatal("an invalid ceiling was accepted")
	}
}

func gate(t *testing.T, c ceiling.Ceiling, method string, req any) error {
	t.Helper()
	handler := func(context.Context, any) (any, error) { return nil, nil }
	info := &grpc.UnaryServerInfo{FullMethod: method}
	if c.ObserveOnly() {
		if _, err := readOnlyInterceptor(context.Background(), req, info, handler); err != nil {
			return err
		}
	}
	if _, err := ceilingWriteGate(c)(context.Background(), req, info, handler); err != nil {
		return err
	}
	_, err := baseWriteGate(c)(context.Background(), req, info, handler)
	return err
}

func TestWriteCeilingGates(t *testing.T) {
	vrf := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "VRF/a", Network: &pb.NetworkRequest{Kind: "VRF", OwnerId: "o", SpecJson: []byte(`{}`)}}}}
	acl := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: []*pb.SwitchConfigEntry{{Source: "ACLPolicy/a", Network: &pb.NetworkRequest{Kind: "ACLPolicy", OwnerId: "o", SpecJson: []byte(`{}`)}}}}
	vlan := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: append(vrf.Entries[:1:1], &pb.SwitchConfigEntry{Source: "VLAN/a", Network: &pb.NetworkRequest{Kind: "VLAN", OwnerId: "o", SpecJson: []byte(`{}`)}})}
	system := &pb.ApplySwitchConfigRequest{SwitchConfigUid: "uid", Generation: 1, Entries: append(vrf.Entries[:1:1], &pb.SwitchConfigEntry{Source: "System/a", Network: &pb.NetworkRequest{Kind: "System", OwnerId: "o", SpecJson: []byte(`{}`)}})}
	parse := func(s string) ceiling.Ceiling {
		c, err := ceiling.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, tt := range []struct {
		name    string
		ceiling string
		method  string
		req     any
		allowed bool
	}{
		{"observe-only refuses a SwitchConfig", "observe-only", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vrf, false},
		{"observe-only refuses base writes", "observe-only", pb.SwitchAgentService_SetInterfaceAdminStatus_FullMethodName, &pb.SetInterfaceAdminStatusRequest{}, false},
		{"observe-only serves reads", "observe-only", pb.SwitchAgentService_GetNetworkResource_FullMethodName, &pb.NetworkRequest{}, true},
		{"network admits a SwitchConfig", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vrf, true},
		{"network refuses traffic policy entries", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, acl, false},
		{"traffic policy admits them", "network,traffic-policy", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, acl, true},
		{"network alone refuses VLAN entries", "network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, false},
		{"base alone refuses VLAN entries", "base", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, false},
		{"base and network admit them", "base,network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, vlan, true},
		{"network refuses host entries", "base,network", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, system, false},
		{"host admits them", "base,network,host", pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, system, true},
		{"network refuses base writes", "network", pb.SwitchAgentService_SaveConfig_FullMethodName, &pb.SaveConfigRequest{}, false},
		{"network refuses breakout", "network", pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName, &pb.PortBreakoutRequest{}, false},
		{"base admits base writes", "base", pb.SwitchAgentService_EnsureVLAN_FullMethodName, &pb.EnsureVLANRequest{}, true},
		{"base refuses network writes", "base", pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, &pb.NetworkRequest{Kind: "VRF"}, false},
		{"breakout admits breakout", "breakout", pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName, &pb.PortBreakoutRequest{}, true},
		{"authoritative VLANs", "authoritative-vlans", pb.SwitchAgentService_ReconcileVLANAuthority_FullMethodName, &pb.VLANAuthorityRequest{}, true},
		{"authoritative VLANs refused", "network", pb.SwitchAgentService_ReleaseVLANAuthority_FullMethodName, &pb.ReleaseVLANAuthorityRequest{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := gate(t, parse(tt.ceiling), tt.method, tt.req)
			if tt.allowed && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tt.allowed && status.Code(err) != codes.PermissionDenied {
				t.Fatalf("not refused: %v", err)
			}
		})
	}
}
