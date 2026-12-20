// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	interfaceManageAdminAnnotation  = "sonic.k8c.io/manage-admin-state"
	interfaceAdminRequestAnnotation = "sonic.k8c.io/admin-state-request"
)

// The ordered JSON tuple is the external admin-intent digest contract. A request
// token supplies freshness for annotation-only changes, which have no new spec
// generation. It must be unique per adoption attempt; it is not a credential.
func interfaceAdminDigest(i *api.SwitchInterface, observeOnly bool) string {
	switchName := ""
	if i.Spec.SwitchRef != nil {
		switchName = i.Spec.SwitchRef.Name
	}
	data, _ := json.Marshal([]any{string(i.UID), i.Generation, switchName, i.Spec.Handle, i.Spec.NativeName, string(i.Spec.AdminState), i.Annotations[interfaceManageAdminAnnotation], i.Annotations[interfaceAdminRequestAnnotation], observeOnly})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// portAdminManaged reports whether obj is a SwitchInterface whose admin state
// the operator manages (annotation sonic.k8c.io/manage-admin-state=true).
func portAdminManaged(obj client.Object) bool {
	_, ok := obj.(*api.SwitchInterface)
	return ok && obj.GetAnnotations()[interfaceManageAdminAnnotation] == "true"
}

// withManagedAdminState adds the managed admin state of a SwitchInterface to
// its Port request: the SwitchConfig delivery writes it inside the generation,
// so it is verified, rolled back and staged with it, and saved only once the
// generation is confirmed. The request then manages the port; speed, MTU and
// FEC stay in it only under managementPolicy Manage. An agent that does not
// know managedAdminState refuses the request instead of ignoring the field.
func withManagedAdminState(desired *agent.NetworkRequest, i *api.SwitchInterface) (*agent.NetworkRequest, error) {
	var state string
	switch i.Spec.AdminState {
	case api.AdminStateUp:
		state = "up"
	case api.AdminStateDown:
		state = "down"
	default:
		return nil, fmt.Errorf("managed admin state must be Up or Down")
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(desired.Spec, &spec); err != nil {
		return nil, err
	}
	if i.Spec.ManagementPolicy != api.NetworkManagementPolicyManage {
		delete(spec, "speed")
		delete(spec, "mtu")
		delete(spec, "fec")
	}
	spec["managementPolicy"], _ = json.Marshal(api.NetworkManagementPolicyManage)
	spec["managedAdminState"], _ = json.Marshal(state)
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	out := *desired
	out.Spec = raw
	return &out, nil
}
