// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

// switchletRefusalError is the agent's answer to a write while it runs as
// switchlet (switchletGuard).
func switchletRefusalError() error {
	return grpcstatus.Error(codes.FailedPrecondition, agenterrors.SwitchletRefusalMessage+" (--switchlet) and takes its configuration only from kube-apiserver: /sonic.SwitchAgentService/X changes state on the switch and is refused")
}

// reconcileUntilWrite reconciles until a pass does not ask for the quick
// requeue of a preparation step (binding, finalizer).
func reconcileUntilWrite(t *testing.T, reconcile func() (ctrl.Result, error)) (ctrl.Result, error) {
	t.Helper()
	var result ctrl.Result
	var err error
	for range 5 {
		result, err = reconcile()
		if err != nil || result.RequeueAfter != time.Second {
			break
		}
	}
	return result, err
}

// expectRefusal checks a definite refusal: no error (no error backoff), the
// slow requeue, and the reason on every condition given.
func expectRefusal(t *testing.T, result ctrl.Result, err error, conditions []metav1.Condition, types ...string) {
	t.Helper()
	if err != nil || result.RequeueAfter != switchletRefusalRetry {
		t.Fatalf("result %+v err %v, want no error and a requeue after %s", result, err, switchletRefusalRetry)
	}
	for _, typ := range types {
		c := meta.FindStatusCondition(conditions, typ)
		if c == nil || c.Reason != networkReasonSwitchletRefusesPush || c.Status == metav1.ConditionTrue || !strings.Contains(c.Message, "nothing was written") {
			t.Fatalf("%s: %+v", typ, c)
		}
	}
}

// Every controller that writes to a switch reports a switchlet's refusal as
// a definite refusal with reason SwitchletRefusesPush and retries slowly,
// not as an error with backoff or an unknown outcome.

func TestSwitchInterfaceWriteRefusedBySwitchlet(t *testing.T) {
	t.Parallel()
	s, i, a, scheme := adoptionFixture(t)
	i.Annotations = map[string]string{manageAdminAnnotation: "true"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(i).WithObjects(s, i).Build()
	r := &SwitchInterfaceReconciler{Client: c, Scheme: scheme, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return a, nil
	}}
	a.writeErr = switchletRefusalError()
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(i)})
	if len(a.writes) != 1 {
		t.Fatalf("%d writes", len(a.writes))
	}
	got := &api.SwitchInterface{}
	_ = c.Get(t.Context(), client.ObjectKeyFromObject(i), got)
	expectRefusal(t, result, err, got.Status.Conditions, "AdminPersistenceReady")
	if got.Status.State != api.SwitchInterfaceStateFailed {
		t.Fatalf("state %q", got.Status.State)
	}
}

func TestSwitchVLANWriteRefusedBySwitchlet(t *testing.T) {
	t.Parallel()
	v, a, scheme := vlanFixture(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(v).WithObjects(v).Build()
	r := vlanReconciler(c, a)
	a.writeErr = switchletRefusalError()
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
	got := &api.SwitchVLAN{}
	_ = c.Get(t.Context(), client.ObjectKeyFromObject(v), got)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready", "Synced")
	if len(a.writes) != 1 || got.Status.Exists == nil || !*got.Status.Exists {
		t.Fatalf("writes %d, the observation before the refused write must stand: %+v", len(a.writes), got.Status)
	}
}

func TestSwitchVLANAuthorityWriteRefusedBySwitchlet(t *testing.T) {
	t.Parallel()
	v, _, a, c, r := authorityFixture(t)
	a.reconcileErr = switchletRefusalError()
	result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
		return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
	})
	got := getAuthorityVLAN(t, c, v)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready", "Synced")
	if len(a.requests) != 1 || got.Status.Exists == nil {
		t.Fatalf("requests %d, the observation before the refused write must stand: %+v", len(a.requests), got.Status)
	}
}

func TestSwitchPortBreakoutWriteRefusedBySwitchlet(t *testing.T) {
	t.Parallel()
	b, _, a, c, r := breakoutFixture(t)
	a.writeErr = switchletRefusalError()
	result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
		return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
	})
	got := getBreakout(t, c, b)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready", "ConfigurationReady")
	if len(a.requests) != 1 || got.Status.Pending || got.Status.Mode != "1x100G" {
		t.Fatalf("requests %d; nothing was written, so nothing is pending and the observation stands: %+v", len(a.requests), got.Status)
	}
}

func TestHostWriteRefusedBySwitchlet(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	obj := &api.SwitchManagement{ObjectMeta: metav1.ObjectMeta{Name: "mgmt", UID: "owner", Generation: 1}, Spec: api.SwitchManagementSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "sw"}, ManagementPolicy: api.NetworkManagementPolicyManage}, Addresses: []api.ManagementAddress{{Prefix: "10.0.0.11/24", Gateway: "10.0.0.1"}}}}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "switch-uid"}, Spec: api.SwitchSpec{MacAddress: "00:11:22:33:44:55", Management: api.Management{Host: "10.0.0.11", Port: "50051"}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj, sw).WithObjects(obj, sw).Build()
	ensures := 0
	r := &HostReconciler{Client: kube, APIReader: kube, Kind: "Management", AllowHostConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return &hostControllerFake{get: func(int, host.Request) (host.Result, error) { return host.Result{}, nil },
			ensure: func(int, host.Request) (host.Result, error) {
				ensures++
				// As the host client returns it.
				return host.Result{}, fmt.Errorf("%w: %w", host.ErrNative, switchletRefusalError())
			}}, nil
	}}
	result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
		return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	})
	got := &api.SwitchManagement{}
	_ = kube.Get(t.Context(), client.ObjectKeyFromObject(obj), got)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready", "ConfigurationReady")
	if ensures != 1 {
		t.Fatalf("%d ensures", ensures)
	}
}

// artifactRefusingFake refuses every write as a switchlet does.
type artifactRefusingFake struct{ artifactBoundaryFake }

func (f *artifactRefusingFake) ArtifactFresh(_ context.Context, q artifact.Request, _ func(context.Context) error) (*artifact.Result, error) {
	*f.calls = append(*f.calls, q.Operation)
	// As the artifact client returns it.
	return nil, fmt.Errorf("artifact content preparation failed: %w", switchletRefusalError())
}

func TestArtifactWriteRefusedBySwitchlet(t *testing.T) {
	c, obj, _, _, _ := artifactFreshnessFixture(t)
	calls := []string{}
	r := &ArtifactReconciler{Client: c, APIReader: c, AllowArtifacts: true, NewClient: func(context.Context, client.Reader, *api.Switch) (artifactRPC, io.Closer, error) {
		f := &artifactRefusingFake{artifactBoundaryFake{artifactFake: artifactFake{calls: &calls, observe: artifact.Result{Phase: "Unowned"}}}}
		return f, f, nil
	}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	var result ctrl.Result
	var err error
	for range 3 {
		if result, err = r.Reconcile(t.Context(), req); err != nil || len(calls) > 0 {
			break
		}
	}
	got := &api.SwitchArtifact{}
	_ = c.Get(t.Context(), req.NamespacedName, got)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready", "ConfigurationReady")
	if len(calls) != 1 {
		t.Fatalf("calls %v", calls)
	}
}

// refusedWithResultAgent refuses every network write as a switchlet does,
// but also returns a fully verified result with the refusal. That result is
// not evidence: the write was refused before any handler ran.
// docs/usage/switchlet.md: for the host kinds, what they read from the
// switch before the refused write stays in their status. EnsureHost's empty
// answer to a refused write must not replace the GetHost observation; Ready
// stays False.
func TestHostWriteRefusedBySwitchletKeepsObservation(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	obj := &api.SwitchManagement{ObjectMeta: metav1.ObjectMeta{Name: "mgmt", UID: "owner", Generation: 1}, Spec: api.SwitchManagementSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "sw"}, ManagementPolicy: api.NetworkManagementPolicyManage}, Addresses: []api.ManagementAddress{{Prefix: "10.0.0.11/24", Gateway: "10.0.0.1"}}}}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "switch-uid"}, Spec: api.SwitchSpec{MacAddress: "00:11:22:33:44:55", Management: api.Management{Host: "10.0.0.11", Port: "50051"}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj, sw).WithObjects(obj, sw).Build()
	verified := host.Result{ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Confirmed"}
	r := &HostReconciler{Client: kube, APIReader: kube, Kind: "Management", AllowHostConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return &hostControllerFake{get: func(_ int, q host.Request) (host.Result, error) {
			v := verified
			v.Owner = q.Owner
			return v, nil
		}, ensure: func(int, host.Request) (host.Result, error) {
			return host.Result{}, fmt.Errorf("%w: %w", host.ErrNative, switchletRefusalError())
		}}, nil
	}}
	result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
		return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	})
	got := &api.SwitchManagement{}
	_ = kube.Get(t.Context(), client.ObjectKeyFromObject(obj), got)
	expectRefusal(t, result, err, got.Status.Conditions, "Ready")
	if !got.Status.ConfigurationVerified || !got.Status.RuntimeVerified || !got.Status.PersistenceVerified || !got.Status.GatewayVerified || got.Status.Recovery != "Confirmed" {
		t.Fatalf("the observation read before the refused write was dropped: %+v", got.Status)
	}
}

type refusedWithResultAgent struct{ *networkTestAgent }

func (a refusedWithResultAgent) EnsureNetworkResource(_ context.Context, req *agent.NetworkRequest) (*agent.NetworkResult, error) {
	a.requests = append(a.requests, *req)
	return &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, Observed: json.RawMessage(`{"configured":true}`)}, switchletRefusalError()
}

// refusalOutcome is what TestSwitchletRefusalNeverReady checks of one refused
// write.
type refusalOutcome struct {
	result     ctrl.Result
	err        error
	writes     int
	conditions []metav1.Condition
	// notTrue are the conditions that only a successful write may set
	// True.
	notTrue []string
	check   func(t *testing.T)
}

// A refused write confirms nothing. Every controller that handles a
// switchlet's refusal is run against a switch whose state already matches
// the declaration: none reports Ready, Synced or an adoption or confirmation
// True on the strength of a write that was refused, and none records a
// confirmed generation.
func TestSwitchletRefusalNeverReady(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T) refusalOutcome
	}{
		{"SwitchPortBreakout adoption", func(t *testing.T) refusalOutcome {
			b, _, a, c, r := breakoutFixture(t)
			// The port is already in the desired mode: an adopt-only write.
			a.current = a.response
			a.current.Pending = false
			a.writeErr = switchletRefusalError()
			result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
			})
			got := getBreakout(t, c, b)
			return refusalOutcome{result, err, len(a.requests), got.Status.Conditions, []string{"Ready"}, func(t *testing.T) {
				if got.Status.Pending {
					t.Fatalf("nothing was written, nothing is pending: %+v", got.Status)
				}
			}}
		}},
		{"SwitchInterface admin state", func(t *testing.T) refusalOutcome {
			s, i, a, scheme := adoptionFixture(t)
			i.Annotations = map[string]string{manageAdminAnnotation: "true"}
			// Live and saved admin state already match the declaration.
			a.iface.AdminStatus, a.iface.AdminPersistenceVerified = agent.StatusDown, true
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(i).WithObjects(s, i).Build()
			r := &SwitchInterfaceReconciler{Client: c, Scheme: scheme, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return a, nil
			}}
			a.writeErr = switchletRefusalError()
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(i)})
			got := &api.SwitchInterface{}
			_ = c.Get(t.Context(), client.ObjectKeyFromObject(i), got)
			return refusalOutcome{result, err, len(a.writes), got.Status.Conditions, []string{"AdminPersistenceReady"}, func(t *testing.T) {
				if got.Status.State == api.SwitchInterfaceStateReady {
					t.Fatalf("state %q after a refused write", got.Status.State)
				}
			}}
		}},
		{"SwitchVLAN additive", func(t *testing.T) refusalOutcome {
			v, a, scheme := vlanFixture(t)
			a.current = a.response
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(v).WithObjects(v).Build()
			r := vlanReconciler(c, a)
			a.writeErr = switchletRefusalError()
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
			got := &api.SwitchVLAN{}
			_ = c.Get(t.Context(), client.ObjectKeyFromObject(v), got)
			return refusalOutcome{result, err, len(a.writes), got.Status.Conditions, []string{"Ready", "Synced"}, nil}
		}},
		{"SwitchVLAN authoritative adoption", func(t *testing.T) refusalOutcome {
			v, _, a, c, r := authorityFixture(t)
			// The VLAN already holds exactly the desired membership and its
			// digest is approved for adoption.
			a.snapshot.VLAN = &agent.VLAN{ID: 100, Members: []agent.VLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}}
			a.snapshot.RuntimeVerified, a.snapshot.PersistenceVerified = true, true
			a.reconcileErr = switchletRefusalError()
			result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
			})
			got := getAuthorityVLAN(t, c, v)
			return refusalOutcome{result, err, len(a.requests), got.Status.Conditions, []string{"Ready", "Synced"}, func(t *testing.T) {
				if got.Status.OwnerID != "" {
					t.Fatalf("ownership recorded after a refused adoption: %q", got.Status.OwnerID)
				}
			}}
		}},
		{"SwitchManagement", func(t *testing.T) refusalOutcome {
			scheme := runtime.NewScheme()
			_ = api.AddToScheme(scheme)
			obj := &api.SwitchManagement{ObjectMeta: metav1.ObjectMeta{Name: "mgmt", UID: "owner", Generation: 1}, Spec: api.SwitchManagementSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "sw"}, ManagementPolicy: api.NetworkManagementPolicyManage}, Addresses: []api.ManagementAddress{{Prefix: "10.0.0.11/24", Gateway: "10.0.0.1"}}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "switch-uid"}, Spec: api.SwitchSpec{MacAddress: "00:11:22:33:44:55", Management: api.Management{Host: "10.0.0.11", Port: "50051"}}}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj, sw).WithObjects(obj, sw).Build()
			ensures := 0
			verified := host.Result{ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Confirmed"}
			r := &HostReconciler{Client: kube, APIReader: kube, Kind: "Management", AllowHostConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return &hostControllerFake{get: func(_ int, q host.Request) (host.Result, error) {
					v := verified
					v.Owner = q.Owner
					return v, nil
				}, ensure: func(int, host.Request) (host.Result, error) {
					ensures++
					return host.Result{}, fmt.Errorf("%w: %w", host.ErrNative, switchletRefusalError())
				}}, nil
			}}
			result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			})
			got := &api.SwitchManagement{}
			_ = kube.Get(t.Context(), client.ObjectKeyFromObject(obj), got)
			return refusalOutcome{result, err, ensures, got.Status.Conditions, []string{"Ready"}, nil}
		}},
		{"SwitchManagement confirmation", func(t *testing.T) refusalOutcome {
			// The switch applied the address (EnsureHost answered Pending);
			// the agent was restarted as switchlet before the confirmation
			// over the fresh connection, which it refuses.
			scheme := runtime.NewScheme()
			_ = api.AddToScheme(scheme)
			obj := &api.SwitchManagement{ObjectMeta: metav1.ObjectMeta{Name: "mgmt", UID: "owner", Generation: 1}, Spec: api.SwitchManagementSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "sw"}, ManagementPolicy: api.NetworkManagementPolicyManage}, Addresses: []api.ManagementAddress{{Prefix: "10.0.0.11/24", Gateway: "10.0.0.1"}}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "switch-uid"}, Spec: api.SwitchSpec{MacAddress: "00:11:22:33:44:55", Management: api.Management{Host: "10.0.0.11", Port: "50051"}}}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj, sw).WithObjects(obj, sw).Build()
			connections, confirms := 0, 0
			r := &HostReconciler{Client: kube, APIReader: kube, Kind: "Management", AllowHostConfig: true, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				f := &hostControllerFake{connection: connections, get: func(c int, q host.Request) (host.Result, error) {
					if c == 0 {
						return host.Result{}, nil
					}
					return host.Result{ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, GatewayVerified: true, Recovery: "Pending", Transaction: "tx", Challenge: "challenge", Owner: q.Owner}, nil
				}, ensure: func(_ int, q host.Request) (host.Result, error) {
					return host.Result{Recovery: "Pending", Transaction: "tx", Owner: q.Owner}, nil
				}, confirm: func(int, host.Confirmation) (host.Result, error) {
					confirms++
					return host.Result{}, fmt.Errorf("%w: %w", host.ErrNative, switchletRefusalError())
				}}
				connections++
				return f, nil
			}}
			result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			})
			got := &api.SwitchManagement{}
			_ = kube.Get(t.Context(), client.ObjectKeyFromObject(obj), got)
			return refusalOutcome{result, err, confirms, got.Status.Conditions, []string{"Ready"}, func(t *testing.T) {
				if got.Status.Recovery != "Pending" || !got.Status.ConfigurationVerified {
					t.Fatalf("the observation read before the refused confirmation was dropped: %+v", got.Status)
				}
			}}
		}},
		{"SwitchArtifact", func(t *testing.T) refusalOutcome {
			c, obj, _, _, _ := artifactFreshnessFixture(t)
			calls := []string{}
			r := &ArtifactReconciler{Client: c, APIReader: c, AllowArtifacts: true, NewClient: func(context.Context, client.Reader, *api.Switch) (artifactRPC, io.Closer, error) {
				f := &artifactRefusingFake{artifactBoundaryFake{artifactFake: artifactFake{calls: &calls, observe: artifact.Result{Phase: "Confirmed", Configuration: true, Runtime: true, Persistence: true}}}}
				return f, f, nil
			}}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
			var result ctrl.Result
			var err error
			for range 3 {
				if result, err = r.Reconcile(t.Context(), req); err != nil || len(calls) > 0 {
					break
				}
			}
			got := &api.SwitchArtifact{}
			_ = c.Get(t.Context(), req.NamespacedName, got)
			return refusalOutcome{result, err, len(calls), got.Status.Conditions, []string{"Ready"}, func(t *testing.T) {
				if got.Status.ConfirmedGeneration != 0 {
					t.Fatalf("confirmed generation %d recorded after a refused write", got.Status.ConfirmedGeneration)
				}
			}}
		}},
		{"network kind", func(t *testing.T) refusalOutcome {
			obj, _, base, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
			// Configured and running, only the save is not proven: the
			// write is needed for persistence alone.
			base.current = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, Observed: json.RawMessage(`{"configured":true}`)}
			a := refusedWithResultAgent{base}
			r.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return a, nil
			}
			result, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			})
			_ = c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
			_, status, _ := networkFields(obj)
			return refusalOutcome{result, err, len(base.requests), status.Conditions, []string{"Ready", "Synced", "PersistenceReady"}, nil}
		}},
		{"network kind recovery", func(t *testing.T) refusalOutcome {
			obj, _, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
			// Configured and running, only the save is not proven.
			a.current = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, Observed: json.RawMessage(`{"configured":true}`)}
			// A refused write leaves its recorded request; its recovery is
			// refused too.
			a.writeErr = switchletRefusalError()
			if _, err := reconcileUntilWrite(t, func() (ctrl.Result, error) {
				return r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			}); err != nil {
				t.Fatal(err)
			}
			a.recoverErr = switchletRefusalError()
			before := len(a.recoveries)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			_ = c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
			_, status, _ := networkFields(obj)
			return refusalOutcome{result, err, len(a.recoveries) - before, status.Conditions, []string{"Ready", "Synced"}, nil}
		}},
		{"SwitchVLAN authority delete", func(t *testing.T) refusalOutcome {
			v, _, a, c, r := authorityFixture(t)
			acquireAuthority(t, r, v, a)
			got := getAuthorityVLAN(t, c, v)
			got.Spec.DeletionPolicy = api.VLANDeletionPolicyDelete
			if err := c.Update(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			a.reconcileErr = switchletRefusalError()
			before := len(a.requests)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
			got = getAuthorityVLAN(t, c, v)
			return refusalOutcome{result, err, len(a.requests) - before, got.Status.Conditions, []string{"Ready", "Synced"}, func(t *testing.T) {
				if len(got.Finalizers) != 1 || len(a.releases) != 0 {
					t.Fatalf("finalizers %v releases %d after a refused delete", got.Finalizers, len(a.releases))
				}
			}}
		}},
		{"SwitchVLAN authority release", func(t *testing.T) refusalOutcome {
			v, _, a, c, r := authorityFixture(t)
			acquireAuthority(t, r, v, a)
			got := getAuthorityVLAN(t, c, v)
			got.Spec.DeletionPolicy = api.VLANDeletionPolicyOrphan
			if err := c.Update(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			a.releaseErr = switchletRefusalError()
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)})
			got = getAuthorityVLAN(t, c, v)
			return refusalOutcome{result, err, len(a.releases), got.Status.Conditions, []string{"Ready", "Synced"}, func(t *testing.T) {
				if len(got.Finalizers) != 1 {
					t.Fatalf("finalizer removed after a refused release: %v", got.Finalizers)
				}
			}}
		}},
		{"SwitchConfig generation", func(t *testing.T) refusalOutcome {
			d, a, c, sources, result, _ := deliveryRefusalFixture(t)
			report, err := deliverRound(t, d, a, c, sources, result)
			sc := getLeafConfig(t, c)
			return switchConfigRefusalOutcome(t, d, report, err, len(a.deliveries), sc, func(t *testing.T) {
				state, _ := report.source(sourceID("VRF", sources[0].Obj.GetName()))
				if state.applied || state.reason != networkReasonSwitchletRefusesPush {
					t.Fatalf("the refused object is reported %+v", state)
				}
			})
		}},
		{"SwitchConfig deletes of dropped objects", func(t *testing.T) refusalOutcome {
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			d.Ownership = true
			report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, compileResult{Outcomes: map[string]compileOutcome{}})
			sc := getLeafConfig(t, c)
			return switchConfigRefusalOutcome(t, d, report, err, len(a.deliveries), sc, func(t *testing.T) {
				if len(a.deliveries[0].Entries) != 0 || a.deliveries[0].Ownership == nil || !d.sendOwnershipOnly(sc) {
					t.Fatalf("not an ownership-only send, or its ownership recorded as accepted: %+v", a.deliveries)
				}
			})
		}},
		{"SwitchConfig ownership confirmation", func(t *testing.T) refusalOutcome {
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			d.Ownership = true
			// The generation was applied by a push agent.
			refusal := a.err
			a.err = nil
			if report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, compileResult{Outcomes: map[string]compileOutcome{}}); err != nil || !report.applied {
				t.Fatalf("setup: %v", err)
			}
			// The operator confirms the generation's ownership; the agent
			// now runs as switchlet.
			sc := getLeafConfig(t, c)
			sc.Annotations = map[string]string{switchConfigConfirmOwnershipAnnotation: "1"}
			if err := c.Update(t.Context(), sc); err != nil {
				t.Fatal(err)
			}
			a.err = refusal
			report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, compileResult{Outcomes: map[string]compileOutcome{}})
			sc = getLeafConfig(t, c)
			return switchConfigRefusalOutcome(t, d, report, err, len(a.deliveries)-1, sc, func(t *testing.T) {
				if !d.sendOwnershipOnly(sc) {
					t.Fatal("the refused confirmation is recorded as accepted")
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := tc.run(t)
			if o.writes != 1 {
				t.Fatalf("%d writes, want exactly the refused one", o.writes)
			}
			if o.err != nil || o.result.RequeueAfter != switchletRefusalRetry {
				t.Fatalf("result %+v err %v, want a definite refusal", o.result, o.err)
			}
			for _, typ := range o.notTrue {
				c := meta.FindStatusCondition(o.conditions, typ)
				if c == nil || c.Status == metav1.ConditionTrue || c.Reason != networkReasonSwitchletRefusesPush {
					t.Fatalf("%s after a refused write: %+v", typ, c)
				}
			}
			if o.check != nil {
				o.check(t)
			}
		})
	}
}

var _ = Describe("SwitchConfig delivery to a switchlet", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("reports a refused generation as refused, not as an unknown outcome, and retries it slowly", func() {
		const name = "delivery-refused-leaf"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.231", Port: "50051"}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrfa"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "VrfA",
		}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		a := &reportTestAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}, err: switchletRefusalError()}
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{Network: NetworkReconciler{
			Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true,
			NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return a, nil
			},
		}}}
		var result ctrl.Result
		for range 2 {
			var err error
			result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(a.deliveries).To(HaveLen(1))
		Expect(result.RequeueAfter).To(BeNumerically(">", switchConfigDeliveryMaxRetry/2), "retried slowly, not with the 15s delivery backoff")
		Expect(result.RequeueAfter).To(BeNumerically("<=", switchletRefusalRetry))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
		c := meta.FindStatusCondition(*compileSourceConditions(vrf), ConditionApplied)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(networkReasonSwitchletRefusesPush))
		Expect(c.Message).To(ContainSubstring("nothing was written"))
		Expect(c.Message).NotTo(ContainSubstring("outcome may be pending"))

		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		Expect(sc.Status.AppliedGeneration).To(BeZero())
		Expect(sc.Status.AttemptedGeneration).To(Equal(sc.Generation), "the manager never lowers attemptedGeneration; the conditions report the refusal")
		configured := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(configured).NotTo(BeNil())
		Expect(configured.Status).To(Equal(metav1.ConditionFalse))
		Expect(configured.Message).To(ContainSubstring(networkReasonSwitchletRefusesPush))
		Expect(configured.Message).NotTo(ContainSubstring(appliedReasonOutcomeUnknown))
	})
})

// switchConfigRefusalOutcome is the outcome of a refused SwitchConfig
// delivery round for TestSwitchletRefusalNeverReady: the reconciler's
// requeue is the delivery's retry, and the refused round is not applied.
func switchConfigRefusalOutcome(t *testing.T, d *SwitchConfigDelivery, report *deliveryReport, err error, sends int, sc *api.SwitchConfig, check func(t *testing.T)) refusalOutcome {
	t.Helper()
	if err != nil {
		return refusalOutcome{err: err}
	}
	result := ctrl.Result{RequeueAfter: d.retryAfter(sc.Name, sc.Generation, report.applied, report.switchletRefused)}
	return refusalOutcome{result, nil, sends, sc.Status.Conditions, []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted}, func(t *testing.T) {
		if report.applied {
			t.Fatalf("report applied %t, status %+v", report.applied, sc.Status)
		}
		if check != nil {
			check(t)
		}
	}}
}
