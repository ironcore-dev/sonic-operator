// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

func hostEntry(t *testing.T, q host.Request) *pb.SwitchConfigEntry {
	t.Helper()
	spec, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	return &pb.SwitchConfigEntry{Source: q.Kind + "/a", Network: &pb.NetworkRequest{Kind: q.Kind, OwnerId: q.Owner, SpecJson: spec}}
}

func systemRequest() host.Request {
	return host.Request{Kind: "System", Owner: "owner", Target: "switch", Revision: "1", System: &host.System{SNMP: &host.SNMP{Location: "rack", Community: "secret-community"}}}
}

func managementRequest() host.Request {
	return host.Request{Kind: "Management", Owner: "owner", Target: "switch", Revision: "1", RollbackSeconds: 120,
		Management: &host.Management{Interface: "eth0", Addresses: []host.Address{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.1"}}}}
}

func TestHostEntryRequest(t *testing.T) {
	entry := hostEntry(t, systemRequest())
	if q, err := hostEntryRequest(entry.GetNetwork()); err != nil || q.System.SNMP.Location != "rack" {
		t.Fatalf("%+v %v", q, err)
	}
	entry.Network.OwnerId = "other"
	if _, err := hostEntryRequest(entry.GetNetwork()); err == nil {
		t.Fatal("an entry whose owner differs from its request's was accepted")
	}
	entry = hostEntry(t, systemRequest())
	entry.Network.Kind = "Management"
	if _, err := hostEntryRequest(entry.GetNetwork()); err == nil {
		t.Fatal("an entry whose kind differs from its request's was accepted")
	}
	entry.Network.SpecJson = []byte(`{"kind":"System","owner":"owner","unknown":true}`)
	if _, err := hostEntryRequest(entry.GetNetwork()); err == nil {
		t.Fatal("an invalid request was accepted")
	}
}

// Without a host engine a host entry fails, and the message never carries
// the request's credentials.
func TestHostResourceWithoutHostEngine(t *testing.T) {
	s := &proxyServer{}
	for _, operation := range []string{"ensure", "get"} {
		out, err := s.hostResource(context.Background(), hostEntry(t, systemRequest()).GetNetwork(), operation)
		if err != nil || out.GetStatus().GetCode() != agenterrors.SERVER_ERROR || !strings.Contains(out.GetStatus().GetMessage(), "--host-journal-dir") {
			t.Fatalf("%s: %+v %v", operation, out, err)
		}
		if strings.Contains(out.String(), "secret-community") {
			t.Fatal("the response carries a credential")
		}
	}
}

func TestHostEntryErrorsCarryNoValues(t *testing.T) {
	q := systemRequest()
	for _, err := range []error{host.ErrInvalid, host.ErrStorage, context.DeadlineExceeded, errors.New("secret-community")} {
		if message := hostEntryError(q, err); strings.Contains(message, "secret-community") || message == "" {
			t.Fatalf("%v: %q", err, message)
		}
	}
	if message := hostEntryError(q, host.ErrTransactionRequired); !strings.Contains(message, "--switchconfig-transactions") {
		t.Fatal(message)
	}
}

func TestHostNetworkResult(t *testing.T) {
	q := managementRequest()
	ready := host.Result{Owner: q.Owner, ConfigurationVerified: true, RuntimeVerified: true, GatewayVerified: true, PersistenceVerified: true}
	if out := hostNetworkResult(q, ready); !out.GetExists() || !out.GetConfigurationVerified() || !out.GetRuntimeVerified() || !out.GetPersistenceVerified() || out.GetMessage() != "" {
		t.Fatalf("%+v", out)
	}
	noGateway := ready
	noGateway.GatewayVerified = false
	if out := hostNetworkResult(q, noGateway); out.GetRuntimeVerified() || !strings.Contains(out.GetMessage(), "gateway") {
		t.Fatalf("a management change without its gateway is in effect: %+v", out)
	}
	other := ready
	other.Owner = "other"
	if out := hostNetworkResult(q, other); out.GetConfigurationVerified() {
		t.Fatalf("another object's setting is reported as this one's: %+v", out)
	}
}

// A plan lists the network group first, and a host group only when the
// generation carries its kind.
func TestPlanGroups(t *testing.T) {
	vrf := &pb.SwitchConfigEntry{Source: "VRF/a", Network: &pb.NetworkRequest{Kind: "VRF", OwnerId: "o"}}
	for _, tt := range []struct {
		entries []*pb.SwitchConfigEntry
		want    []string
	}{
		{[]*pb.SwitchConfigEntry{vrf}, []string{sonic.NetworkTableGroup}},
		{[]*pb.SwitchConfigEntry{vrf, hostEntry(t, systemRequest())}, []string{sonic.NetworkTableGroup, host.SystemTableGroup}},
		{[]*pb.SwitchConfigEntry{hostEntry(t, systemRequest()), hostEntry(t, managementRequest())}, []string{sonic.NetworkTableGroup, host.ManagementTableGroup, host.SystemTableGroup}},
	} {
		request := &pb.ApplySwitchConfigRequest{Entries: tt.entries}
		if got := planGroups(request); !slices.Equal(got, tt.want) {
			t.Fatalf("%v, want %v", got, tt.want)
		}
		if writesHost(request) != (len(tt.want) > 1) {
			t.Fatal("writesHost disagrees with the plan's groups")
		}
	}
}

// The host groups resolve their engine when used; without one they fail
// instead of journaling nothing.
func TestLazyHostGroupWithoutEngine(t *testing.T) {
	groups := hostTransactionGroups((&proxyServer{}).resolveHostEngine)
	if len(groups) != 2 || groups[0].Name() != host.ManagementTableGroup || groups[0].Deadline() != host.ManagementDeadline || groups[1].Name() != host.SystemTableGroup {
		t.Fatal("unexpected host groups")
	}
	for _, g := range groups {
		if _, err := g.Snapshot(context.Background()); !errors.Is(err, errNoHostEngine) {
			t.Fatalf("%s: %v", g.Name(), err)
		}
	}
}
