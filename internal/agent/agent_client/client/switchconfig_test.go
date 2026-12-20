// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
)

type switchConfigResponseClient struct {
	pb.SwitchAgentServiceClient
	response *pb.ApplySwitchConfigResponse
	deadline time.Duration
}

func (c *switchConfigResponseClient) ApplySwitchConfig(ctx context.Context, _ *pb.ApplySwitchConfigRequest, _ ...grpc.CallOption) (*pb.ApplySwitchConfigResponse, error) {
	if d, ok := ctx.Deadline(); ok {
		c.deadline = time.Until(d)
	}
	return c.response, nil
}

func testDelivery() *agent.SwitchConfigDelivery {
	return &agent.SwitchConfigDelivery{SwitchConfigUID: "sc", Generation: 2, Entries: []agent.SwitchConfigEntry{
		{Source: "VRF/a", Network: &agent.NetworkRequest{Kind: "VRF", OwnerID: "a", Spec: json.RawMessage(`{"name":"VrfA"}`)}},
		{Source: "VRF/b", Network: &agent.NetworkRequest{Kind: "VRF", OwnerID: "b", Spec: json.RawMessage(`{"name":"VrfB"}`)}},
	}}
}

func TestApplySwitchConfigResponses(t *testing.T) {
	t.Parallel()
	ok := func(source string) *pb.SwitchConfigEntryResult {
		return &pb.SwitchConfigEntryResult{Source: source, Attempted: true, Status: &pb.Status{}, Network: &pb.NetworkResult{Exists: true, ConfigurationVerified: true, ObservedJson: []byte(`{}`)}}
	}
	for _, tc := range []struct {
		name        string
		response    *pb.ApplySwitchConfigResponse
		wantErr     bool
		wantResults bool
	}{
		{"success", &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a"), ok("VRF/b")}}, false, true},
		{"failed generation keeps results", &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: 2, Message: "VRF/b failed"}, Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a"), {Source: "VRF/b", Attempted: true, Status: &pb.Status{Code: 2}}}}, true, true},
		{"missing status", &pb.ApplySwitchConfigResponse{Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a"), ok("VRF/b")}}, true, false},
		{"other generation", &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: 1, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a"), ok("VRF/b")}}, true, false},
		{"missing result", &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a")}}, true, false},
		{"reordered results", &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/b"), ok("VRF/a")}}, true, false},
		{"invalid observation", &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: 2, Results: []*pb.SwitchConfigEntryResult{ok("VRF/a"), {Source: "VRF/b", Attempted: true, Status: &pb.Status{}, Network: &pb.NetworkResult{ObservedJson: []byte("bad")}}}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &switchConfigResponseClient{response: tc.response}
			c := &defaultSwitchAgentClient{client: fake}
			results, err := c.ApplySwitchConfig(t.Context(), testDelivery())
			if (err != nil) != tc.wantErr || (results != nil) != tc.wantResults {
				t.Fatalf("results=%+v err=%v", results, err)
			}
			if tc.name == "success" && (results[0].Failed() || results[1].Failed() || !results[0].Network.ConfigurationVerified) {
				t.Fatalf("results: %+v", results)
			}
			if tc.name == "failed generation keeps results" && (results[0].Failed() || !results[1].Failed()) {
				t.Fatalf("results: %+v", results)
			}
			if fake.deadline <= 0 || fake.deadline > switchConfigTimeout(2) {
				t.Fatalf("deadline %v", fake.deadline)
			}
		})
	}
}

func TestApplySwitchConfigValidatesBeforeSending(t *testing.T) {
	t.Parallel()
	fake := &switchConfigResponseClient{}
	c := &defaultSwitchAgentClient{client: fake}
	d := testDelivery()
	d.Entries[1].Network.OwnerID = ""
	if _, err := c.ApplySwitchConfig(t.Context(), d); err == nil {
		t.Fatal("invalid delivery accepted")
	}
	if fake.deadline != 0 {
		t.Fatal("invalid delivery sent")
	}
}

func TestSwitchConfigTimeout(t *testing.T) {
	t.Parallel()
	if switchConfigTimeout(0) != 120*time.Second || switchConfigTimeout(3) != 360*time.Second || switchConfigTimeout(1000) != 15*time.Minute {
		t.Fatal("unexpected delivery timeout")
	}
}
