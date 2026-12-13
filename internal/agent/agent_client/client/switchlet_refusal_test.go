// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// The host and artifact clients replace agent errors with their own. A
// switchlet's refusal stays recognizable, so that the controllers report it
// as a refusal; every other error is reduced as before.
func TestSwitchletRefusalStaysRecognizable(t *testing.T) {
	refusal := status.Error(codes.FailedPrecondition, agenterrors.SwitchletRefusalMessage+" (--switchlet) and takes its configuration only from kube-apiserver")
	other := status.Error(codes.FailedPrecondition, "typed host operation could not be verified")

	if _, err := hostResult(nil, refusal); !agenterrors.IsSwitchletRefusal(err) || !errors.Is(err, host.ErrNative) {
		t.Fatalf("host: %v", err)
	}
	if _, err := hostResult(nil, other); err != host.ErrNative {
		t.Fatalf("host, other error: %v", err)
	}
	if err := artifactRPCError("stage", refusal); !agenterrors.IsSwitchletRefusal(err) {
		t.Fatalf("artifact: %v", err)
	}
	if err := artifactRPCError("stage", other); agenterrors.IsSwitchletRefusal(err) {
		t.Fatalf("artifact, other error: %v", err)
	}
}
