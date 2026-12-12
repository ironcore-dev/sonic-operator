// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SwitchEVPNSpec owns global L2 advertisement on one switch.
// +kubebuilder:validation:XValidation:rule="self.adminState != 'Up' || (has(self.mappingRefs) && size(self.mappingRefs) > 0) || has(self.mappingSelector)",message="Up requires explicit mappings or a mapping selector"
type SwitchEVPNSpec struct {
	NetworkResourceSpec `json:",inline"`
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tunnel is immutable"
	Tunnel RedundancyName `json:"tunnel"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	MappingRefs []NetworkSwitchReference `json:"mappingRefs,omitempty"`
	// MappingSelector additionally selects, by label, the Manage
	// SwitchVLANVNIs of this switch whose VNIs are advertised, for example
	// those produced by the intent compiler (sonic.k8c.io/intent: Subnet). A
	// selected mapping that is not compiled is left out without affecting the
	// others. Only the SwitchConfig compiler honours it: the per-kind write
	// path refuses an object that sets it.
	// +optional
	MappingSelector *metav1.LabelSelector `json:"mappingSelector,omitempty"`
	// +optional
	// +kubebuilder:default=Down
	// +kubebuilder:validation:Enum=Up;Down
	AdminState AdminState `json:"adminState,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Switch",type=string,JSONPath=`.spec.switchRef.name`
// +kubebuilder:printcolumn:name="Tunnel",type=string,JSONPath=`.spec.tunnel`
// +kubebuilder:printcolumn:name="Admin",type=string,JSONPath=`.spec.adminState`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.managementPolicy`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].status`,priority=1
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SwitchEVPN struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec SwitchEVPNSpec `json:"spec"`
	// +optional
	Status NetworkResourceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SwitchEVPNList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchEVPN `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchEVPN{}, &SwitchEVPNList{})
		return nil
	})
}
