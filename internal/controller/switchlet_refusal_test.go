// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// An agent that runs as switchlet refuses a per-kind write from a manager
// that still delivers the switch by push. The object reports that with its
// own reason and is retried slowly, without error backoff.
func TestNetworkWriteRefusedBySwitchlet(t *testing.T) {
	obj, _, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	a.writeErr = grpcstatus.Error(codes.FailedPrecondition, agenterrors.SwitchletRefusalMessage+" (--switchlet) and takes its configuration only from kube-apiserver")
	// The first passes bind the object and persist its recorded request.
	var result ctrl.Result
	var err error
	for range 5 {
		result, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
		if err != nil || result.RequeueAfter != time.Second {
			break
		}
	}
	if err != nil || result.RequeueAfter != switchletRefusalRetry || len(a.requests) == 0 {
		t.Fatalf("result %+v err %v requests %d", result, err, len(a.requests))
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	_, status, _ := networkFields(obj)
	ready := meta.FindStatusCondition(status.Conditions, "Ready")
	if ready == nil || ready.Reason != networkReasonSwitchletRefusesPush || ready.Status == "True" {
		t.Fatalf("Ready: %+v", ready)
	}

	// The recovery of the recorded request is refused the same way.
	refusal := a.writeErr
	a.recoverErr = refusal
	result, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	if err != nil || result.RequeueAfter != switchletRefusalRetry || len(a.recoveries) == 0 {
		t.Fatalf("recovery: result %+v err %v recoveries %d", result, err, len(a.recoveries))
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	_, status, _ = networkFields(obj)
	if ready := meta.FindStatusCondition(status.Conditions, "Ready"); ready == nil || ready.Reason != networkReasonSwitchletRefusesPush {
		t.Fatalf("Ready after refused recovery: %+v", ready)
	}

	// Any other error keeps the error path.
	a.recoverErr = nil
	a.writeErr = grpcstatus.Error(codes.FailedPrecondition, "something else")
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err == nil {
		t.Fatal("other write error swallowed")
	}
}

// With --enable-switchlet-delivery a per-kind object of a Switchlet switch
// is not written: the manager does not dial the switch, and every
// reconcile fails with ErrSwitchlet.
func TestNetworkObjectOfASwitchletSwitchIsNotWritten(t *testing.T) {
	enableSwitchletDelivery(t, true)
	obj, sw, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	sw.Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	r.NewAgentClient = nil
	for range 3 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
		if !errors.Is(err, switchUtil.ErrSwitchlet) {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if len(a.requests) != 0 {
		t.Fatalf("written: %v", a.requests)
	}
}
