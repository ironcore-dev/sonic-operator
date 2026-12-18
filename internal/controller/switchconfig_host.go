// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reasons of the Applied condition for SwitchManagement and SwitchSystem.
const (
	// hostReasonAddressChange: the generation would move the switch's
	// agent address. The transaction engine is confirmed by reaching the
	// switch again at the address the manager knows; at a new address that
	// cannot happen, so every such generation would be rolled back.
	hostReasonAddressChange = "ManagementAddressChange"
	// hostReasonHostPending: a management change of the host write path
	// awaits its confirmation or recovery on the switch.
	hostReasonHostPending = "HostOperationPending"
)

// hostDelivery returns the host reconciler whose checks the delivery runs
// for kind.
func (d *SwitchConfigDelivery) hostDelivery(kind string) *HostReconciler {
	r := d.Host
	r.Kind = kind
	r.DeliverThroughSwitchConfig = true
	if r.APIReader == nil {
		r.APIReader = d.Network.APIReader
	}
	if r.Client == nil {
		r.Client = d.Network.Client
	}
	if r.NewAgentClient == nil {
		r.NewAgentClient = d.Network.NewAgentClient
	}
	return &r
}

// hostWritesDisabled reports whether the manager write gates close host
// configuration (--observe-only, --allow-host-config).
func (d *SwitchConfigDelivery) hostWritesDisabled() bool {
	return d.Host.ObserveOnly || !d.Host.AllowHostConfig
}

// hostRequestEntry is the entry request of a host request: the kind, the
// owner and the host request's JSON, credentials included.
func hostRequestEntry(q host.Request) (*agent.NetworkRequest, error) {
	spec, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	return &agent.NetworkRequest{Kind: q.Kind, OwnerID: q.Owner, Spec: spec}, nil
}

// stageHost is stage for a SwitchManagement or SwitchSystem. The checks are
// those of the host reconciler: one claim per switch, a live switch, open
// write gates, resolved Secrets and the switch's host record. A management
// change that would move the switch's agent address is refused.
//
// Messages never carry the request: it can hold SNMP credentials.
//
//nolint:gocyclo // A flat sequence of the host write path's checks.
func (d *SwitchConfigDelivery) stageHost(ctx context.Context, sc *api.SwitchConfig, s compileSource, id string) (sourceApply, *stagedEntry) {
	r := d.hostDelivery(s.Kind)
	obj, _, err := hostObjects(s.Kind)
	if err != nil {
		return failedApply(appliedReasonFailed, err.Error()), nil
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s.Obj), obj); err != nil {
		return failedApply(appliedReasonFailed, err.Error()), nil
	}
	if obj.GetUID() != s.Obj.GetUID() || obj.GetGeneration() != s.Obj.GetGeneration() || !obj.GetDeletionTimestamp().IsZero() {
		return pendingApply(networkReasonSwitchConfigPending + ": The object changed after the SwitchConfig generation was compiled"), nil
	}
	common, _ := hostFields(obj)
	if common.ManagementPolicy != api.NetworkManagementPolicyManage || d.hostWritesDisabled() {
		return failedApply("WritesDisabled", "Writes are disabled by the manager write gates (--observe-only, --allow-host-config) or the object's managementPolicy"), nil
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: sc.Name}, sw); err != nil {
		return failedApply(appliedReasonFailed, err.Error()), nil
	}
	port, err := strconv.Atoi(sw.Spec.Management.Port)
	if sw.UID == "" || sw.Spec.MacAddress == "" || !sw.DeletionTimestamp.IsZero() || sw.Spec.Management.Host == "" || err != nil || port < 1 || port > 65535 {
		return failedApply(appliedReasonFailed, "a live Switch UID, MAC address and explicit agent endpoint are required"), nil
	}
	q, inputs, err := r.hostDesired(ctx, obj, string(sw.UID))
	if err != nil {
		return failedApply("InvalidConfiguration", hostStageError(s.Kind, err)), nil
	}
	if err := r.checkHostClaims(ctx, obj, sc.Name); err != nil {
		return failedApply("ConflictingClaim", fmt.Sprintf("another %s object claims switch %s", s.Kind, sc.Name)), nil
	}
	// The object is bound to the switch identity (UID, MAC address, port,
	// credentials) before its first entry is sent, as the network kinds are:
	// a replaced switch (new UID or MAC) under the same name never gets it.
	bound := bindingForHost(sw)
	saved := obj.GetAnnotations()[hostBindingAnnotation]
	if saved != "" {
		var prior hostBinding
		if json.Unmarshal([]byte(saved), &prior) != nil || !sameHostIdentity(prior, bound) {
			return failedApply("TargetChanged", "The object is bound to another switch identity ("+hostBindingAnnotation+"); a replaced switch needs a new object"), nil
		}
	}
	if q.Kind == hostKindManagement && candidateHost(q, sw.Spec.Management.Host) != sw.Spec.Management.Host {
		return failedApply(hostReasonAddressChange, fmt.Sprintf("The management change removes the switch's agent address %s; a SwitchConfig generation is confirmed by reaching the switch again at that address, so it would always be rolled back. Keep the current address in spec.addresses, and change Switch spec.management.host in a later step", sw.Spec.Management.Host)), nil
	}
	a, nc, err := r.hostClient(ctx, inputs, sw, sw.Spec.Management.Host)
	if err != nil {
		return failedApply("ObservationFailed", err.Error()), nil
	}
	// hostClient has checked that the agent at the endpoint reports the
	// bound MAC address: an endpoint moved to the same switch (the second
	// step of a management address move) is bound again; one that points
	// at another device fails there.
	if encoded := encodeHostBinding(bound); saved != encoded {
		_ = closeAgentClient(a)
		patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[hostBindingAnnotation] = encoded
		obj.SetAnnotations(annotations)
		if err := r.Patch(ctx, obj, patch); err != nil {
			return pendingApply("TargetBound: " + err.Error()), nil
		}
		return pendingApply("TargetBound: Target persisted; retry before writing"), nil
	}
	// A switch that cannot read its host settings (no qualified host
	// profile, a missing program) gets the entry all the same: the agent
	// checks the claim and the host write path again inside the transaction,
	// and a refusal there rolls the generation back and reports why.
	observed, err := nc.GetHost(ctx, q)
	_ = closeAgentClient(a)
	if err != nil {
		observed = host.Result{}
	}
	if observed.Owner != "" && observed.Owner != q.Owner {
		return failedApply("ConflictingClaim", fmt.Sprintf("The switch's host record holds its %s for another object", s.Kind)), nil
	}
	if observed.Recovery == "Pending" || observed.Recovery == "RollbackRequired" {
		return pendingApply(hostReasonHostPending + ": A management change of the host write path awaits its confirmation or recovery on the switch"), nil
	}
	if observed.Owner == q.Owner && observed.Ready() {
		return sourceApply{applied: true, configured: true, running: true, persisted: true}, nil
	}
	request, err := hostRequestEntry(q)
	if err != nil {
		return failedApply("InvalidConfiguration", hostStageError(s.Kind, err)), nil
	}
	fresh := func() error {
		latest, _, _ := hostObjects(s.Kind)
		if r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), latest) != nil || latest.GetUID() != obj.GetUID() || latest.GetGeneration() != obj.GetGeneration() || !latest.GetDeletionTimestamp().IsZero() {
			return fmt.Errorf("the %s object changed before the write", s.Kind)
		}
		if q.Management != nil {
			if err := validateHostRetainedSources(ctx, inputs, sc.Name, q); err != nil {
				return fmt.Errorf("the management configuration no longer keeps the sources of the switch's artifacts")
			}
		}
		if inputs.fresh(ctx) != nil {
			return fmt.Errorf("a Secret of the %s object changed before the write", s.Kind)
		}
		return nil
	}
	return pendingApply("Staged for the SwitchConfig generation"), &stagedEntry{id: id, kind: s.Kind, obj: obj, sw: sw, target: q.Kind, request: request, fresh: fresh}
}

// hostStageError returns a message for an error of the host checks. Errors
// of the host protocol are fixed strings; others are reduced to their class.
func hostStageError(kind string, err error) string {
	switch {
	case errors.Is(err, host.ErrInvalid):
		return fmt.Sprintf("invalid %s configuration", kind)
	case errors.Is(err, host.ErrConflict):
		return fmt.Sprintf("the %s configuration conflicts with another claim", kind)
	}
	return err.Error()
}

// recheckHost repeats the claim and target checks of a host entry.
func (d *SwitchConfigDelivery) recheckHost(ctx context.Context, e *stagedEntry) (reason string, err error) {
	r := d.hostDelivery(e.kind)
	if r.checkHostClaims(ctx, e.obj, e.sw.Name) != nil {
		return "ConflictingClaim", fmt.Errorf("another %s object claims switch %s", e.kind, e.sw.Name)
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(e.sw), sw); err != nil {
		return "TargetChanged", err
	}
	if !sw.DeletionTimestamp.IsZero() || !sameSwitchTarget(sw, e.sw) {
		return "TargetChanged", fmt.Errorf("switch identity or endpoint changed; retry without writing")
	}
	latest, _, err := hostObjects(e.kind)
	if err != nil {
		return "TargetChanged", err
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(e.obj), latest); err != nil {
		return "TargetChanged", err
	}
	if latest.GetAnnotations()[hostBindingAnnotation] != encodeHostBinding(bindingForHost(sw)) {
		return "TargetChanged", fmt.Errorf("the object is not bound to this switch; retry without writing")
	}
	return "", nil
}
