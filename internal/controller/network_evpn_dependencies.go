// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *NetworkReconciler) resolveEVPNMappings(ctx context.Context, sw *api.Switch, refs []api.NetworkSwitchReference) ([]agent.EVPNMappingSnapshot, func() error, error) {
	if r.APIReader == nil || len(refs) == 0 || len(refs) > 64 {
		return nil, nil, fmt.Errorf("EVPN requires an API reader and 1..64 mapping references")
	}
	seen := map[string]bool{}
	originals := make([]*api.SwitchVLANVNI, 0, len(refs))
	result := make([]agent.EVPNMappingSnapshot, 0, len(refs))
	for _, ref := range refs {
		if seen[ref.Name] || len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
			return nil, nil, fmt.Errorf("invalid or duplicate EVPN mapping reference")
		}
		seen[ref.Name] = true
		m := &api.SwitchVLANVNI{}
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: ref.Name}, m); err != nil {
			return nil, nil, err
		}
		if m.UID == "" || m.Generation < 1 || !m.DeletionTimestamp.IsZero() || m.Spec.SwitchRef.Name != sw.Name || m.Spec.ManagementPolicy != api.NetworkManagementPolicyManage {
			return nil, nil, fmt.Errorf("EVPN requires live Manage mappings on the same switch")
		}
		if _, _, err := networkDesired("VLANVNI", m); err != nil {
			return nil, nil, err
		}
		stringsOf := func(values []api.RouteIdentifier) []string {
			out := make([]string, len(values))
			for i, v := range values {
				out[i] = string(v)
			}
			return out
		}
		result = append(result, agent.EVPNMappingSnapshot{Name: m.Name, UID: string(m.UID), Generation: m.Generation, Tunnel: string(m.Spec.Tunnel), VLANID: m.Spec.VLANID, VNI: m.Spec.VNI, RouteDistinguisher: string(m.Spec.RouteDistinguisher), ImportRouteTargets: stringsOf(m.Spec.ImportRouteTargets), ExportRouteTargets: stringsOf(m.Spec.ExportRouteTargets)})
		originals = append(originals, m.DeepCopy())
	}
	switchBefore := sw.DeepCopy()
	fresh := func() error {
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(switchBefore), current); err != nil {
			return err
		}
		if current.UID != switchBefore.UID || !current.DeletionTimestamp.IsZero() || !reflect.DeepEqual(current.Spec.Management, switchBefore.Spec.Management) {
			return fmt.Errorf("EVPN switch identity or endpoint changed")
		}
		for _, before := range originals {
			after := &api.SwitchVLANVNI{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(before), after); err != nil {
				return err
			}
			if after.UID != before.UID || after.Generation != before.Generation || !after.DeletionTimestamp.IsZero() || !reflect.DeepEqual(after.Spec, before.Spec) {
				return fmt.Errorf("referenced EVPN mapping changed")
			}
		}
		return nil
	}
	return result, fresh, nil
}

// errSelectorAwaitsCompiler: the mappings of a mappingSelector are resolved
// only by the SwitchConfig compiler, and this reconcile has no selection.
var errSelectorAwaitsCompiler = errors.New("mappingSelector is only supported by the SwitchConfig compiler and its delivery; this write path writes nothing for this object")

func (r *NetworkReconciler) resolveEVPNRequest(ctx context.Context, obj client.Object, sw *api.Switch, request *agent.NetworkRequest) (func() error, error) {
	var refs []api.NetworkSwitchReference
	var selector *metav1.LabelSelector
	switch o := obj.(type) {
	case *api.SwitchEVPNPeer:
		refs, selector = o.Spec.MappingRefs, o.Spec.MappingSelector
	case *api.SwitchEVPN:
		refs, selector = o.Spec.MappingRefs, o.Spec.MappingSelector
	}
	var selected []selectedMapping
	if selector != nil {
		// The selected set can change between the checks and the write, which
		// the per-kind freshness check does not cover. Only the SwitchConfig
		// compiler resolves selectors; its delivery sends the mappings it
		// selected into the generation (#147).
		if !r.DeliverThroughSwitchConfig || r.evpnSelection == nil {
			return nil, errSelectorAwaitsCompiler
		}
		selected = r.evpnSelection
		refs = slices.Clone(refs)
		for _, m := range selected {
			if !slices.ContainsFunc(refs, func(ref api.NetworkSwitchReference) bool { return ref.Name == m.Name }) {
				refs = append(refs, api.NetworkSwitchReference{Name: m.Name})
			}
		}
		if len(refs) == 0 {
			return nil, fmt.Errorf("the mappingSelector selects no mapping of this SwitchConfig generation, and the object has no mappingRefs")
		}
	}
	if len(refs) == 0 {
		return func() error { return nil }, nil
	}
	mappings, fresh, err := r.resolveEVPNMappings(ctx, sw, refs)
	if err != nil {
		return nil, err
	}
	// The mappings are read by name, uncached: each selected one must be
	// the object the compiler selected, not a newer one the compiler has
	// not seen (a cache that lags behind the API).
	for _, want := range selected {
		i := slices.IndexFunc(mappings, func(m agent.EVPNMappingSnapshot) bool { return m.Name == want.Name })
		if i < 0 || mappings[i].UID != string(want.UID) || mappings[i].Generation != want.Generation {
			return nil, fmt.Errorf("mapping %s changed since the SwitchConfig compiler selected it; it is sent with the next generation", want.Name)
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request.Spec, &fields); err != nil {
		return nil, err
	}
	if selector != nil {
		// The switch knows only explicit references: the selection is sent
		// as mappingRefs, one per resolved mapping, in the same order.
		delete(fields, "mappingSelector")
		if fields["mappingRefs"], err = json.Marshal(refs); err != nil {
			return nil, err
		}
		fresh = selectionFresh(ctx, r.APIReader, sw.Name, selector, selected, fresh)
	}
	fields["mappings"], err = json.Marshal(mappings)
	if err != nil {
		return nil, err
	}
	request.Spec, err = json.Marshal(fields)
	return fresh, err
}

// selectedMapping is a mapping that the mappingSelector of an EVPN object
// selected into a SwitchConfig generation, as the compiler saw it.
type selectedMapping struct {
	Name       string
	UID        types.UID
	Generation int64
}

// selectionFresh extends fresh, the check that the resolved mappings are
// unchanged, with the selection itself, repeated directly before the send
// (#147): every mapping the compiler selected must still be the object it
// selected (UID and generation), match the selector, and be a verified
// Subnet product of the switch (verifySubnetMapping). A mapping selected
// since changes the compile inputs, so the compiler writes a new generation
// for it.
func selectionFresh(ctx context.Context, reader client.Reader, switchName string, selector *metav1.LabelSelector, selected []selectedMapping, fresh func() error) func() error {
	return func() error {
		if err := fresh(); err != nil {
			return err
		}
		sel, err := mappingSelector(selector)
		if err != nil {
			return err
		}
		for _, want := range selected {
			m := &api.SwitchVLANVNI{}
			if err := reader.Get(ctx, client.ObjectKey{Name: want.Name}, m); err != nil {
				return err
			}
			if m.UID != want.UID || m.Generation != want.Generation {
				return fmt.Errorf("mapping %s changed since the SwitchConfig compiler selected it", want.Name)
			}
			if !sel.Matches(labels.Set(m.GetLabels())) {
				return fmt.Errorf("mapping %s is no longer selected by the mappingSelector", want.Name)
			}
			verified, err := verifySubnetMapping(ctx, reader, switchName, m)
			if err != nil {
				return err
			}
			if !verified {
				return fmt.Errorf("mapping %s is no longer a verified product of a Subnet on this switch", want.Name)
			}
		}
		return nil
	}
}

// selectsVerifiedMapping reports whether selector selects at least one
// Manage SwitchVLANVNI of the switch that is a verified Subnet product, as
// the compiler decides it (compiler.selectsAnyMapping, markSubnetProducts).
func (r *NetworkReconciler) selectsVerifiedMapping(ctx context.Context, switchName string, selector *metav1.LabelSelector) (bool, error) {
	if selector == nil {
		return false, nil
	}
	sel, err := mappingSelector(selector)
	if err != nil {
		return false, nil
	}
	list := &api.SwitchVLANVNIList{}
	if err := r.APIReader.List(ctx, list); err != nil {
		return false, err
	}
	for i := range list.Items {
		m := &list.Items[i]
		if m.Spec.SwitchRef.Name != switchName || m.Spec.ManagementPolicy != api.NetworkManagementPolicyManage || !m.DeletionTimestamp.IsZero() || !sel.Matches(labels.Set(m.GetLabels())) {
			continue
		}
		verified, err := verifySubnetMapping(ctx, r.APIReader, switchName, m)
		if err != nil {
			return false, err
		}
		if verified {
			return true, nil
		}
	}
	return false, nil
}

// mappingSelector parses the mappingSelector of a SwitchEVPN or
// SwitchEVPNPeer. A nil selector selects nothing.
func mappingSelector(s *metav1.LabelSelector) (labels.Selector, error) {
	if s == nil {
		return labels.Nothing(), nil
	}
	sel, err := metav1.LabelSelectorAsSelector(s)
	if err != nil {
		return nil, fmt.Errorf("invalid mappingSelector: %w", err)
	}
	if sel.Empty() {
		return nil, fmt.Errorf("mappingSelector must not be empty: it would select every mapping of the switch")
	}
	return sel, nil
}
