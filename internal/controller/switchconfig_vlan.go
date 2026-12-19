// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// vlanReasonRequiresDelivery: reconcilePolicy Owned removes members, which
// only the SwitchConfig delivery can do with a rollback.
const vlanReasonRequiresDelivery = "RequiresSwitchConfigDelivery"

// vlanReasonRequiresOwnership: deletionPolicy Delete under Owned is carried
// out by the switch when a generation drops the claim, which needs ownership.
const vlanReasonRequiresOwnership = "RequiresSwitchConfigOwnership"

// vlanDeletesThroughOwnership reports whether the switch removes what the
// operator added to the VLAN once the SwitchVLAN is gone (#138).
func vlanDeletesThroughOwnership(v *api.SwitchVLAN) bool {
	return v.Spec.ReconcilePolicy == api.VLANReconcilePolicyOwned && v.Spec.DeletionPolicy == api.VLANDeletionPolicyDelete
}

// vlanHoldsAuthority reports whether the SwitchVLAN is, or still holds on
// the switch what it got as, an authoritative one. Such a VLAN is written by
// the authoritative reconciler only.
func vlanHoldsAuthority(v *api.SwitchVLAN) bool {
	return v.Spec.ReconcilePolicy == api.VLANReconcilePolicyAuthoritative || controllerutil.ContainsFinalizer(v, vlanAuthorityFinalizer) || v.Status.OwnerID != "" || v.Annotations[vlanAuthorityTargetAnnotation] != ""
}

// vlanNetworkRequest is the agent request for a SwitchVLAN that the
// SwitchConfig delivery writes.
func vlanNetworkRequest(v *api.SwitchVLAN) (*agent.NetworkRequest, error) {
	if v.UID == "" {
		return nil, fmt.Errorf("a CR UID is required")
	}
	policy := v.Spec.ReconcilePolicy
	if policy == "" {
		policy = api.VLANReconcilePolicyAdditive
	}
	members := v.Spec.Members
	if members == nil {
		members = []api.SwitchVLANMember{}
	}
	// deletionPolicy is sent only for Delete under Owned, the only case in
	// which the switch acts on it, so that an agent that predates it still
	// takes every other SwitchVLAN.
	var deletion api.VLANDeletionPolicy
	if policy == api.VLANReconcilePolicyOwned && v.Spec.DeletionPolicy == api.VLANDeletionPolicyDelete {
		deletion = api.VLANDeletionPolicyDelete
	}
	spec, err := json.Marshal(struct {
		VLANID          uint32                  `json:"vlanID"`
		ReconcilePolicy api.VLANReconcilePolicy `json:"reconcilePolicy"`
		DeletionPolicy  api.VLANDeletionPolicy  `json:"deletionPolicy,omitempty"`
		Members         []api.SwitchVLANMember  `json:"members"`
	}{v.Spec.VLANID, policy, deletion, members})
	if err != nil {
		return nil, err
	}
	return &agent.NetworkRequest{Kind: compileKindVLAN, OwnerID: string(v.UID), Spec: spec}, nil
}

// vlanDeliveryState reports how far the SwitchConfig delivery is with the
// current generation of a SwitchVLAN.
func vlanDeliveryState(v *api.SwitchVLAN) (applied bool, reason, message string) {
	c := meta.FindStatusCondition(v.Status.Conditions, ConditionApplied)
	compiled := meta.FindStatusCondition(v.Status.Conditions, ConditionCompiled)
	if c != nil && c.ObservedGeneration == v.Generation && compiled != nil && compiled.Status == metav1.ConditionTrue {
		if c.Status == metav1.ConditionTrue {
			return true, "", ""
		}
		return false, networkReasonAwaitingSwitchConfig, fmt.Sprintf("The write is delivered with the switch's SwitchConfig generation: %s: %s", c.Reason, c.Message)
	}
	reason, message = awaitSwitchConfig.run(v, nil, "", nil, nil)
	return false, reason, message
}

// stageVLAN is stage for a SwitchVLAN. It has no per-kind reconciler with
// the common network status, so its checks stand here: one claim, one live
// switch, open write gates and the observation of the agent.
func (d *SwitchConfigDelivery) stageVLAN(ctx context.Context, sc *api.SwitchConfig, s compileSource, id string) (state sourceApply, entry *stagedEntry) {
	nr := d.network(compileKindVLAN)
	v := &api.SwitchVLAN{}
	if err := nr.APIReader.Get(ctx, client.ObjectKeyFromObject(s.Obj), v); err != nil {
		return failedApply(appliedReasonFailed, err.Error()), nil
	}
	if v.UID != s.Obj.GetUID() || v.Generation != s.Obj.GetGeneration() || !v.DeletionTimestamp.IsZero() {
		return pendingApply(networkReasonSwitchConfigPending + ": The object changed after the SwitchConfig generation was compiled"), nil
	}
	if vlanHoldsAuthority(v) {
		return failedApply("AuthorityHeld", "The SwitchVLAN still holds authoritative ownership of the VLAN; release it before the SwitchConfig delivery can write the VLAN"), nil
	}
	if _, err := vlanDesired(v); err != nil {
		return failedApply("InvalidConfiguration", err.Error()), nil
	}
	request, err := vlanNetworkRequest(v)
	if err != nil {
		return failedApply("InvalidConfiguration", err.Error()), nil
	}
	if vlanDeletesThroughOwnership(v) && !d.Ownership {
		// Without ownership no generation ever drops the claim, and the
		// VLAN would silently stay on the switch.
		return failedApply(vlanReasonRequiresOwnership, "deletionPolicy Delete with reconcilePolicy Owned needs the manager flag --switchconfig-ownership "+
			"(and --switchconfig-ownership-file on the agent): the switch removes the VLAN when a generation drops its claim. Set deletionPolicy Orphan, or enable ownership"), nil
	}
	sw := &api.Switch{}
	if err := nr.APIReader.Get(ctx, client.ObjectKey{Name: sc.Name}, sw); err != nil {
		return failedApply(appliedReasonFailed, err.Error()), nil
	}
	port, err := strconv.Atoi(sw.Spec.Management.Port)
	if sw.UID == "" || !sw.DeletionTimestamp.IsZero() || sw.Spec.Management.Host == "" || err != nil || port < 1 || port > 65535 {
		return failedApply(appliedReasonFailed, "a live Switch UID and explicit agent endpoint are required"), nil
	}
	if err := checkVLANClaim(ctx, nr.APIReader, v); err != nil {
		return failedApply("ConflictingClaim", err.Error()), nil
	}
	current, err := observeNetworkVLAN(ctx, nr, sw, request)
	if err != nil {
		return failedApply("ObservationFailed", fmt.Sprintf("observe VLAN: %v", err)), nil
	}
	if nr.networkWritesDisabled(&api.NetworkResourceSpec{ManagementPolicy: api.NetworkManagementPolicyManage}) {
		return failedApply("WritesDisabled", "Writes are disabled by the manager write gates (--observe-only, --allow-network-config)"), nil
	}
	if current.Exists && current.ConfigurationVerified && current.PersistenceVerified {
		return networkApply(api.NetworkResourceStatus{Exists: true, ConfigurationVerified: true, RuntimeVerified: current.RuntimeVerified, PersistenceVerified: true}, false), nil
	}
	return pendingApply("Staged for the SwitchConfig generation"), &stagedEntry{id: id, kind: compileKindVLAN, obj: v, sw: sw, target: strconv.FormatUint(uint64(v.Spec.VLANID), 10), request: request}
}

func observeNetworkVLAN(ctx context.Context, nr *NetworkReconciler, sw *api.Switch, request *agent.NetworkRequest) (out *agent.NetworkResult, retErr error) {
	factory := nr.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	a, err := factory(ctx, networkBoundReader{Reader: nr.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if err != nil {
		return nil, err
	}
	if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
		return nil, fmt.Errorf("agent client is nil")
	}
	defer func() { retErr = errors.Join(retErr, closeAgentClient(a)) }()
	nc, ok := a.(agentclient.NetworkClient)
	if !ok {
		return nil, fmt.Errorf("agent client does not support network resources")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err = nc.GetNetworkResource(ctx, request)
	if err == nil && out == nil {
		err = fmt.Errorf("the agent returned no result")
	}
	return out, err
}

// recheckVLAN repeats the checks that guard the write of a SwitchVLAN.
func (d *SwitchConfigDelivery) recheckVLAN(ctx context.Context, e *stagedEntry) (reason string, err error) {
	reader := d.Network.APIReader
	if err := checkVLANClaim(ctx, reader, e.obj.(*api.SwitchVLAN)); err != nil {
		return "ConflictingClaim", err
	}
	sw := &api.Switch{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(e.sw), sw); err != nil {
		return "TargetChanged", err
	}
	if !sw.DeletionTimestamp.IsZero() || !sameSwitchTarget(sw, e.sw) {
		return "TargetChanged", fmt.Errorf("switch identity or endpoint changed; retry without writing")
	}
	return "", nil
}
