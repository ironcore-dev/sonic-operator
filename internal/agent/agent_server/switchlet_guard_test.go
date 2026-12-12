// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// serveWithGates serves s over an in-memory connection with the same
// interceptors as the agent's mTLS server.
func serveWithGates(t *testing.T, s *proxyServer, c ceiling.Ceiling, switchletMode bool) pb.SwitchAgentServiceClient {
	t.Helper()
	server := grpc.NewServer(writeGateOptions(c, switchletMode)...)
	pb.RegisterSwitchAgentServiceServer(server, s)
	listener := bufconn.Listen(1 << 20)
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); <-done })
	connection, err := grpc.NewClient("passthrough:///agent", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return pb.NewSwitchAgentServiceClient(connection)
}

// An agent running as switchlet refuses every state-changing RPC before it
// reaches a handler, so that a manager that still pushes to the switch
// writes nothing outside the transaction engine and leaves no push-owner
// record. Read RPCs stay served.
func TestSwitchletRefusesStateChangingRPCs(t *testing.T) {
	network, err := ceiling.Parse("network")
	if err != nil {
		t.Fatal(err)
	}
	s, b, _ := txServer(t)
	s.switchlet = true
	c := serveWithGates(t, s, network, true)
	vrf := &pb.NetworkRequest{Kind: "VRF", OwnerId: "push-uid-1", SpecJson: []byte(`{"name":"Vrfred"}`)}
	for name, call := range map[string]func() error{
		"EnsureNetworkResource":  func() error { _, err := c.EnsureNetworkResource(t.Context(), vrf); return err },
		"RecoverNetworkResource": func() error { _, err := c.RecoverNetworkResource(t.Context(), vrf); return err },
		"ApplySwitchConfig": func() error {
			_, err := c.ApplySwitchConfig(t.Context(), switchConfigRequest([2]string{"VRF", "a"}))
			return err
		},
		"ReconcileVLANAuthority": func() error {
			_, err := c.ReconcileVLANAuthority(t.Context(), &pb.VLANAuthorityRequest{})
			return err
		},
		"ReconcilePortBreakout": func() error {
			_, err := c.ReconcilePortBreakout(t.Context(), &pb.PortBreakoutRequest{})
			return err
		},
		"EnsureVLAN": func() error { _, err := c.EnsureVLAN(t.Context(), &pb.EnsureVLANRequest{}); return err },
		"SaveConfig": func() error { _, err := c.SaveConfig(t.Context(), &pb.SaveConfigRequest{}); return err },
	} {
		err := call()
		if grpcstatus.Code(err) != codes.FailedPrecondition || !agenterrors.IsSwitchletRefusal(err) {
			t.Errorf("%s on a switchlet: %v", name, err)
		}
	}
	if len(b.ensured) != 0 {
		t.Fatalf("a refused RPC reached the backend: %v", b.ensured)
	}
	// Reads are served.
	if _, err := c.GetNetworkResource(t.Context(), vrf); err != nil {
		t.Fatalf("GetNetworkResource on a switchlet: %v", err)
	}
}

// Without --switchlet the same server writes as before.
func TestPushAgentStillServesWrites(t *testing.T) {
	network, err := ceiling.Parse("network")
	if err != nil {
		t.Fatal(err)
	}
	s, b, _ := txServer(t)
	c := serveWithGates(t, s, network, false)
	if _, err := c.EnsureNetworkResource(t.Context(), &pb.NetworkRequest{Kind: "VRF", OwnerId: "push-uid-1", SpecJson: []byte(`{"name":"Vrfred"}`)}); err != nil {
		t.Fatal(err)
	}
	if len(b.ensured) != 1 {
		t.Fatalf("ensured %v", b.ensured)
	}
}

// Every RPC the agent serves is classified as read-only or state-changing.
// A new RPC must be added to rpcReadOnly; until then a switchlet refuses it.
func TestSwitchletClassifiesEveryRPC(t *testing.T) {
	for _, desc := range []grpc.ServiceDesc{pb.SwitchAgentService_ServiceDesc, pb.ArtifactService_ServiceDesc, hp.HostService_ServiceDesc} {
		for _, m := range desc.Methods {
			name := "/" + desc.ServiceName + "/" + m.MethodName
			if _, ok := rpcReadOnly[name]; !ok {
				t.Errorf("%s is not classified in rpcReadOnly", name)
			}
		}
		for _, m := range desc.Streams {
			name := "/" + desc.ServiceName + "/" + m.StreamName
			if _, ok := rpcReadOnly[name]; !ok {
				t.Errorf("stream %s is not classified in rpcReadOnly", name)
			}
		}
	}
	// An unclassified method is refused.
	_, err := switchletGuard(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: "/agent.SwitchAgentService/NewWrite"}, func(context.Context, any) (any, error) {
		t.Fatal("an unclassified RPC reached its handler")
		return nil, nil
	})
	if !agenterrors.IsSwitchletRefusal(err) {
		t.Fatalf("unclassified RPC: %v", err)
	}
}
