// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	hp "github.com/kubermatic-labs/sonic-operator/internal/agent/hostproto"
	agenttypes "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Every call that can start a change is refused while the switch is paused;
// only reads and the confirmations of a transaction already applied pass.
func TestStartsChange(t *testing.T) {
	for _, tc := range []struct {
		method string
		req    any
		want   bool
	}{
		{pb.SwitchAgentService_GetDeviceInfo_FullMethodName, nil, false},
		{pb.SwitchAgentService_GetNetworkResource_FullMethodName, nil, false},
		{pb.SwitchAgentService_GetVLANAuthority_FullMethodName, nil, false},
		{pb.ArtifactService_Observe_FullMethodName, nil, false},
		{pb.ArtifactService_Confirm_FullMethodName, nil, false},
		{hp.HostService_Get_FullMethodName, nil, false},
		{hp.HostService_Confirm_FullMethodName, nil, false},
		{pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, &pb.ApplySwitchConfigRequest{ConfirmOnly: true}, false},
		{pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, &pb.ApplySwitchConfigRequest{}, true},
		{pb.SwitchAgentService_ApplySwitchConfig_FullMethodName, nil, true},
		{pb.SwitchAgentService_EnsureNetworkResource_FullMethodName, nil, true},
		{pb.SwitchAgentService_RecoverNetworkResource_FullMethodName, nil, true},
		{pb.SwitchAgentService_EnsureVLAN_FullMethodName, nil, true},
		{pb.SwitchAgentService_ReconcileVLANAuthority_FullMethodName, nil, true},
		{pb.SwitchAgentService_ReleaseVLANAuthority_FullMethodName, nil, true},
		{pb.SwitchAgentService_ReconcilePortBreakout_FullMethodName, nil, true},
		{pb.SwitchAgentService_SetInterfaceAdminStatus_FullMethodName, nil, true},
		{pb.SwitchAgentService_SetInterfaceAliasName_FullMethodName, nil, true},
		{pb.SwitchAgentService_SaveConfig_FullMethodName, nil, true},
		{hp.HostService_Ensure_FullMethodName, nil, true},
		{pb.ArtifactService_Bootstrap_FullMethodName, nil, true},
		{pb.ArtifactService_Stage_FullMethodName, nil, true},
		{pb.ArtifactService_PrepareContent_FullMethodName, nil, true},
		{pb.ArtifactService_UploadContent_FullMethodName, nil, true},
		{"/unknown.Service/Method", nil, true},
	} {
		if got := StartsChange(tc.method, tc.req); got != tc.want {
			t.Errorf("StartsChange(%s, %v) = %v, want %v", tc.method, tc.req, got, tc.want)
		}
	}
}

func pausedSwitch(paused bool) *api.Switch {
	return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-1"}, Spec: api.SwitchSpec{Paused: paused, PauseReason: "CHG-1"}}
}

func pauseClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
}

// call runs one call through the gate and reports whether it reached the
// agent.
func call(t *testing.T, gate grpc.UnaryClientInterceptor, method string, req any) (bool, error) {
	t.Helper()
	sent := false
	err := gate(context.Background(), method, req, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		sent = true
		return nil
	})
	return sent, err
}

func TestPauseInterceptor(t *testing.T) {
	write := pb.SwitchAgentService_EnsureNetworkResource_FullMethodName
	read := pb.SwitchAgentService_GetNetworkResource_FullMethodName
	confirmOnly := &pb.ApplySwitchConfigRequest{ConfirmOnly: true}
	apply := pb.SwitchAgentService_ApplySwitchConfig_FullMethodName
	t.Cleanup(func() { SetPauseReader(nil) })

	t.Run("snapshot without reader", func(t *testing.T) {
		SetPauseReader(nil)
		gate := pauseInterceptor(pausedSwitch(true))
		sent, err := call(t, gate, write, nil)
		if sent || !errors.Is(err, ErrSwitchPaused) {
			t.Fatalf("write on a paused switch: sent %v, err %v", sent, err)
		}
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "spec.paused") || !strings.Contains(err.Error(), "CHG-1") {
			t.Fatalf("refusal does not name the field, the reason or the code: %v", err)
		}
		for _, c := range []struct {
			method string
			req    any
		}{{read, nil}, {apply, confirmOnly}, {hp.HostService_Confirm_FullMethodName, nil}, {pb.ArtifactService_Confirm_FullMethodName, nil}} {
			if sent, err := call(t, gate, c.method, c.req); !sent || err != nil {
				t.Fatalf("%s on a paused switch: sent %v, err %v", c.method, sent, err)
			}
		}
		if sent, err := call(t, gate, apply, &pb.ApplySwitchConfigRequest{}); sent || err == nil {
			t.Fatalf("a new generation reached a paused switch: sent %v, err %v", sent, err)
		}
		if sent, err := call(t, pauseInterceptor(pausedSwitch(false)), write, nil); !sent || err != nil {
			t.Fatalf("write on a switch that is not paused: sent %v, err %v", sent, err)
		}
	})

	t.Run("reader sees a pause set after the connection opened", func(t *testing.T) {
		SetPauseReader(pauseClient(t, interceptor.Funcs{}, pausedSwitch(true)))
		gate := pauseInterceptor(pausedSwitch(false))
		if sent, err := call(t, gate, write, nil); sent || !errors.Is(err, ErrSwitchPaused) {
			t.Fatalf("write after the pause: sent %v, err %v", sent, err)
		}
		if sent, err := call(t, gate, apply, confirmOnly); !sent || err != nil {
			t.Fatalf("confirmation after the pause: sent %v, err %v", sent, err)
		}
	})

	t.Run("reader sees the resume", func(t *testing.T) {
		SetPauseReader(pauseClient(t, interceptor.Funcs{}, pausedSwitch(false)))
		if sent, err := call(t, pauseInterceptor(pausedSwitch(true)), write, nil); !sent || err != nil {
			t.Fatalf("write after the resume: sent %v, err %v", sent, err)
		}
	})

	t.Run("unreadable Switch refuses", func(t *testing.T) {
		SetPauseReader(pauseClient(t, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("apiserver down")
		}}))
		gate := pauseInterceptor(pausedSwitch(false))
		if sent, err := call(t, gate, write, nil); sent || err == nil || !strings.Contains(err.Error(), "nothing was sent") {
			t.Fatalf("write with an unreadable Switch: sent %v, err %v", sent, err)
		}
		// A confirmation never depends on the read.
		if sent, err := call(t, gate, apply, confirmOnly); !sent || err != nil {
			t.Fatalf("confirmation with an unreadable Switch: sent %v, err %v", sent, err)
		}
	})

	t.Run("deleted Switch holds nothing", func(t *testing.T) {
		SetPauseReader(pauseClient(t, interceptor.Funcs{}))
		if sent, err := call(t, pauseInterceptor(pausedSwitch(false)), write, nil); !sent || err != nil {
			t.Fatalf("write for a deleted Switch: sent %v, err %v", sent, err)
		}
	})
}

// writeTestTLS writes a self-signed certificate, its key and itself as CA,
// and points the agent client at them.
func writeTestTLS(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pause-test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SONIC_AGENT_TLS_CERT_FILE", certFile)
	t.Setenv("SONIC_AGENT_TLS_KEY_FILE", keyFile)
	t.Setenv("SONIC_AGENT_TLS_CA_FILE", certFile)
}

// Every connection the manager opens, also a shared one, carries the gate:
// a write to a paused switch fails before anything is dialled, a read is
// attempted (and fails here only because nothing listens).
func TestAgentConnectionsCarryThePauseGate(t *testing.T) {
	writeTestTLS(t)
	SetPauseReader(nil)
	t.Cleanup(func() { SetPauseReader(nil) })
	sw := pausedSwitch(true)
	sw.Spec.Management = api.Management{Host: "127.0.0.1", Port: "1"}
	shared, err := SharedAgentClientForSwitch(t.Context(), sw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ForgetSwitch(sw.UID) })
	fresh, err := NewAgentClientForSwitch(t.Context(), sw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeShared(fresh) })
	// A shared connection serves only SwitchAgentClient, whose writes are
	// the interface admin state, alias and save.
	for name, a := range map[string]agentclient.SwitchAgentClient{"shared": shared, "fresh": fresh} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_, err := a.SetInterfaceAdminStatus(ctx, &agenttypes.Interface{Name: "Ethernet0", AdminStatus: agenttypes.StatusDown})
		cancel()
		if !errors.Is(err, ErrSwitchPaused) {
			t.Fatalf("%s connection: write to a paused switch was not refused by the gate: %v", name, err)
		}
		ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
		_, err = a.GetDeviceInfo(ctx)
		cancel()
		if err == nil || errors.Is(err, ErrSwitchPaused) {
			t.Fatalf("%s connection: a read was refused by the gate or reached an agent: %v", name, err)
		}
	}
	nc := fresh.(agentclient.NetworkClient)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	_, err = nc.EnsureNetworkResource(ctx, &agenttypes.NetworkRequest{Kind: "VRF", OwnerID: "x", Spec: []byte(`{}`)})
	cancel()
	if !errors.Is(err, ErrSwitchPaused) {
		t.Fatalf("network write to a paused switch was not refused by the gate: %v", err)
	}
	// Resuming opens a new shared connection without the old snapshot.
	resumed := sw.DeepCopy()
	resumed.Spec.Paused = false
	again, err := SharedAgentClientForSwitch(t.Context(), resumed)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := again.SetInterfaceAdminStatus(ctx, &agenttypes.Interface{Name: "Ethernet0", AdminStatus: agenttypes.StatusDown}); err == nil || errors.Is(err, ErrSwitchPaused) {
		t.Fatalf("the shared connection kept the pause after the resume, or reached an agent: %v", err)
	}
}
